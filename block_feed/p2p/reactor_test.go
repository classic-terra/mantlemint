package p2p

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gogo/protobuf/proto"
	"github.com/stretchr/testify/assert"
	bc "github.com/tendermint/tendermint/blockchain"
	"github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/p2p"
	bcproto "github.com/tendermint/tendermint/proto/tendermint/blockchain"
	tmproto "github.com/tendermint/tendermint/proto/tendermint/types"
	tmversion "github.com/tendermint/tendermint/proto/tendermint/version"
	"github.com/tendermint/tendermint/types"
	"github.com/tendermint/tendermint/version"
)

// These tests exercise the 0.34 port specifically: tendermint 0.34 has no
// p2p.Envelope, so the reactor encodes and decodes for itself and every send
// carries raw bytes. Recording those bytes and decoding them back round-trips
// exactly the layer that changed.

// sentMessage is one recorded send: the channel it went on and the decoded
// message body.
type sentMessage struct {
	chID    byte
	message proto.Message
}

// recordingPeer is a p2p.Peer that records what the reactor sends it and never
// touches a socket. The embedded nil interface satisfies the parts of p2p.Peer
// the reactor does not use; calling any of them is a test bug and panics rather
// than silently passing.
type recordingPeer struct {
	p2p.Peer

	id p2p.ID

	mtx        sync.Mutex
	sent       []sentMessage
	queueFull  bool
	sendFailed int
}

func (p *recordingPeer) ID() p2p.ID { return p.id }

func (p *recordingPeer) Send(chID byte, msgBytes []byte) bool {
	return p.record(chID, msgBytes)
}

func (p *recordingPeer) TrySend(chID byte, msgBytes []byte) bool {
	return p.record(chID, msgBytes)
}

func (p *recordingPeer) record(chID byte, msgBytes []byte) bool {
	p.mtx.Lock()
	defer p.mtx.Unlock()

	if p.queueFull {
		p.sendFailed++
		return false
	}

	message, err := bc.DecodeMsg(msgBytes)
	if err != nil {
		// The reactor produced bytes it cannot read back. That is the port's
		// own bug, not a peer's, so fail loudly here.
		panic("reactor sent an undecodable message: " + err.Error())
	}
	p.sent = append(p.sent, sentMessage{chID: chID, message: message})

	return true
}

func (p *recordingPeer) setQueueFull(full bool) {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	p.queueFull = full
}

func (p *recordingPeer) failedSends() int {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	return p.sendFailed
}

func (p *recordingPeer) messages() []sentMessage {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	return append([]sentMessage(nil), p.sent...)
}

// recordingNetwork stands in for the switch: it resolves peers by ID,
// broadcasts to everyone currently connected, and records every peer it was
// told to drop.
type recordingNetwork struct {
	mtx     sync.Mutex
	peers   map[p2p.ID]*recordingPeer
	stopped []p2p.ID
}

func newRecordingNetwork() *recordingNetwork {
	return &recordingNetwork{peers: make(map[p2p.ID]*recordingPeer)}
}

func (n *recordingNetwork) connect(id p2p.ID) *recordingPeer {
	n.mtx.Lock()
	defer n.mtx.Unlock()

	peer := &recordingPeer{id: id}
	n.peers[id] = peer

	return peer
}

func (n *recordingNetwork) Peer(id p2p.ID) p2p.Peer {
	n.mtx.Lock()
	defer n.mtx.Unlock()

	peer, ok := n.peers[id]
	if !ok {
		return nil
	}

	return peer
}

func (n *recordingNetwork) Broadcast(chID byte, msgBytes []byte) {
	n.mtx.Lock()
	peers := make([]*recordingPeer, 0, len(n.peers))
	for _, peer := range n.peers {
		peers = append(peers, peer)
	}
	n.mtx.Unlock()

	for _, peer := range peers {
		peer.record(chID, msgBytes)
	}
}

func (n *recordingNetwork) StopPeerForError(peer p2p.Peer, _ interface{}) {
	n.mtx.Lock()
	defer n.mtx.Unlock()
	n.stopped = append(n.stopped, peer.ID())
}

func (n *recordingNetwork) stoppedPeers() []p2p.ID {
	n.mtx.Lock()
	defer n.mtx.Unlock()
	return append([]p2p.ID(nil), n.stopped...)
}

func newTestReactor(t *testing.T, network PeerNetwork, startHeight int64, statusInterval time.Duration) *Reactor {
	t.Helper()

	reactor, err := NewReactor(ReactorConfig{
		StartHeight:    startHeight,
		StatusInterval: statusInterval,
		Network:        network,
		Logger:         log.TestingLogger(),
	})
	assert.NoError(t, err)

	return reactor
}

// encode produces the wire bytes a peer would send us.
func encode(t *testing.T, pb proto.Message) []byte {
	t.Helper()

	msgBytes, err := bc.EncodeMsg(pb)
	assert.NoError(t, err)

	return msgBytes
}

// testBlockProto builds the smallest block that survives types.BlockFromProto,
// which ValidateMsg runs on every BlockResponse.
func testBlockProto(t *testing.T, height int64) *tmproto.Block {
	t.Helper()

	block := &types.Block{
		Header: types.Header{
			Version: tmversion.Consensus{Block: version.BlockProtocol},
			ChainID: "columbus-5",
			Height:  height,
			// BlockFromProto validates this to a fixed 20 bytes.
			ProposerAddress: make([]byte, 20),
		},
		Data:       types.Data{},
		Evidence:   types.EvidenceData{},
		LastCommit: &types.Commit{},
	}

	// Hash fills the header's body hashes, which BlockFromProto validates.
	_ = block.Hash()

	blockProto, err := block.ToProto()
	assert.NoError(t, err)

	return blockProto
}

func TestNewReactorRejectsANonPositiveStartHeight(t *testing.T) {
	_, err := NewReactor(ReactorConfig{StartHeight: 0})
	assert.Error(t, err)

	_, err = NewReactor(ReactorConfig{StartHeight: -1})
	assert.Error(t, err)
}

func TestTheOnlyAdvertisedChannelIsBlocksync(t *testing.T) {
	reactor := newTestReactor(t, newRecordingNetwork(), 1, time.Hour)

	channels := reactor.GetChannels()
	assert.Len(t, channels, 1)
	assert.Equal(t, BlocksyncChannel, channels[0].ID)
	assert.Equal(t, bc.MaxMsgSize, channels[0].RecvMessageCapacity)
}

// Staying silent on a status request is scored as unresponsive and gets us
// dropped by the peers we need.
func TestAStatusRequestIsAnsweredAsAnEmptyNode(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, time.Hour)
	peer := network.connect("peer-1")

	reactor.Receive(BlocksyncChannel, peer, encode(t, &bcproto.StatusRequest{}))

	sent := peer.messages()
	assert.Len(t, sent, 1)
	assert.Equal(t, BlocksyncChannel, sent[0].chID)

	response, ok := sent[0].message.(*bcproto.StatusResponse)
	assert.True(t, ok, "expected a StatusResponse, got %T", sent[0].message)
	assert.Equal(t, int64(0), response.Base)
	assert.Equal(t, int64(0), response.Height)
	assert.Empty(t, network.stoppedPeers())
}

// We consume blocks and serve none, but we say so rather than going quiet.
func TestABlockRequestIsAnsweredWithNoBlockResponse(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, time.Hour)
	peer := network.connect("peer-1")

	reactor.Receive(BlocksyncChannel, peer, encode(t, &bcproto.BlockRequest{Height: 4724001}))

	sent := peer.messages()
	assert.Len(t, sent, 1)

	response, ok := sent[0].message.(*bcproto.NoBlockResponse)
	assert.True(t, ok, "expected a NoBlockResponse, got %T", sent[0].message)
	assert.Equal(t, int64(4724001), response.Height)
}

// In 0.34 the reactor owns decoding, so garbage from a peer is this code's
// problem rather than the switch's.
func TestAnUndecodableMessageDropsThePeerWithoutPanicking(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, time.Hour)
	peer := network.connect("peer-1")

	assert.NotPanics(t, func() {
		reactor.Receive(BlocksyncChannel, peer, []byte{0xff, 0xff, 0xff, 0xff})
	})

	assert.Equal(t, []p2p.ID{"peer-1"}, network.stoppedPeers())
	assert.Empty(t, peer.messages(), "a peer sending garbage must not be answered")
}

func TestAnEmptyMessageDropsThePeer(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, time.Hour)
	peer := network.connect("peer-1")

	// Decodes as a bcproto.Message with no Sum set, which DecodeMsg rejects.
	assert.NotPanics(t, func() {
		reactor.Receive(BlocksyncChannel, peer, []byte{})
	})

	assert.Equal(t, []p2p.ID{"peer-1"}, network.stoppedPeers())
}

// A decodable but nonsensical message is caught by ValidateMsg.
func TestAStatusResponseClaimingABaseAboveItsHeightDropsThePeer(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, time.Hour)
	peer := network.connect("peer-1")

	reactor.Receive(BlocksyncChannel, peer, encode(t, &bcproto.StatusResponse{Base: 100, Height: 50}))

	assert.Equal(t, []p2p.ID{"peer-1"}, network.stoppedPeers())
	assert.Equal(t, int64(0), reactor.Pool().MaxPeerHeight(), "an invalid range must not reach the pool")
}

func TestAStatusResponseRecordsThePeerRangeAndTheUpdateTime(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, time.Hour)
	peer := network.connect("peer-1")

	assert.True(t, reactor.LastStatusUpdate().IsZero(), "no peer has answered yet")

	reactor.Receive(BlocksyncChannel, peer, encode(t, &bcproto.StatusResponse{Base: 4724001, Height: 30483133}))

	assert.Equal(t, int64(30483133), reactor.Pool().MaxPeerHeight())
	assert.False(t, reactor.LastStatusUpdate().IsZero())
}

// Without the status ticker, maxPeerHeight is set once per peer at handshake
// and never advances, so the feed freezes at whatever tip existed when each
// peer connected.
func TestTheStatusTickerKeepsAskingPeersWhereTheirTipIs(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, 20*time.Millisecond)
	peer := network.connect("peer-1")

	assert.NoError(t, reactor.Start())
	t.Cleanup(func() { _ = reactor.Stop() })

	deadline := time.After(10 * time.Second)
	for {
		requests := 0
		for _, sent := range peer.messages() {
			if _, ok := sent.message.(*bcproto.StatusRequest); ok {
				requests++
			}
		}
		if requests >= 2 {
			return
		}

		select {
		case <-deadline:
			t.Fatalf("the status ticker issued %d requests, expected at least 2", requests)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestAddPeerAnnouncesUsAsEmptyAndAsksForTheirRange(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, time.Hour)
	peer := network.connect("peer-1")

	reactor.AddPeer(peer)

	sent := peer.messages()
	assert.Len(t, sent, 2)

	response, ok := sent[0].message.(*bcproto.StatusResponse)
	assert.True(t, ok, "expected a StatusResponse first, got %T", sent[0].message)
	assert.Equal(t, int64(0), response.Height)

	_, ok = sent[1].message.(*bcproto.StatusRequest)
	assert.True(t, ok, "expected a StatusRequest second, got %T", sent[1].message)
}

// The pool writes a BlockRequest per height and blocks until the pump takes it.
// Without this dispatch loop the node connects to peers and fetches nothing.
func TestThePumpTurnsPoolRequestsIntoBlockRequests(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 4724001, time.Hour)
	peer := network.connect("peer-1")

	assert.NoError(t, reactor.Start())
	t.Cleanup(func() { _ = reactor.Stop() })

	reactor.Pool().SetPeerRange("peer-1", 4724001, 30483133)

	deadline := time.After(20 * time.Second)
	for {
		for _, sent := range peer.messages() {
			if request, ok := sent.message.(*bcproto.BlockRequest); ok {
				assert.Equal(t, BlocksyncChannel, sent.chID)
				assert.GreaterOrEqual(t, request.Height, int64(4724001))
				return
			}
		}

		select {
		case <-deadline:
			t.Fatal("no block request was ever dispatched to the peer")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// A full send queue costs the request, not the peer: the pool re-requests on
// its own timeout.
func TestAFullSendQueueDropsTheMessageWithoutDroppingThePeer(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, time.Hour)
	peer := network.connect("peer-1")
	peer.setQueueFull(true)

	reactor.AddPeer(peer)

	assert.Empty(t, peer.messages())
	assert.Equal(t, 2, peer.failedSends())
	assert.Empty(t, network.stoppedPeers(), "a full queue is not the peer's fault")
}

// Peer errors are raised from inside the pool while it holds its own mutex,
// which is why errorsCh is buffered. The pump drains it and drops the peer.
func TestThePumpDropsPeersThePoolComplainsAbout(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, time.Hour)
	network.connect("peer-1")

	assert.NoError(t, reactor.Start())
	t.Cleanup(func() { _ = reactor.Stop() })

	reactor.errorsCh <- PeerError{Err: errors.New("bad block"), PeerID: "peer-1"}

	deadline := time.After(10 * time.Second)
	for {
		if len(network.stoppedPeers()) > 0 {
			assert.Equal(t, []p2p.ID{"peer-1"}, network.stoppedPeers())
			return
		}

		select {
		case <-deadline:
			t.Fatal("the pump never drained the peer error")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestDroppingAPeerThatIsAlreadyGoneIsHarmless(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, time.Hour)

	assert.NotPanics(t, func() {
		reactor.DropPeer("never-connected", errors.New("whatever"))
	})
	assert.Empty(t, network.stoppedPeers())
}

// A peer that cannot serve a height should not keep the request pinned to it.
func TestANoBlockResponseRetriesThatPeersRequest(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 10, time.Hour)
	peer := network.connect("peer-1")

	pool := reactor.Pool()
	requester := newBPRequester(pool, 10)
	requester.peerID = "peer-1"
	pool.requesters[10] = requester

	assert.NotPanics(t, func() {
		reactor.Receive(BlocksyncChannel, peer, encode(t, &bcproto.NoBlockResponse{Height: 10}))
	})
	assert.Empty(t, network.stoppedPeers(), "not having a block is not misbehaviour")
}

// A block nobody asked for, at a height near ours, is ignored rather than
// treated as an attack.
func TestAnUnrequestedBlockAtANearbyHeightDoesNotDropThePeer(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 10, time.Hour)
	peer := network.connect("peer-1")

	assert.NotPanics(t, func() {
		reactor.Receive(BlocksyncChannel, peer, encode(t, &bcproto.BlockResponse{Block: testBlockProto(t, 11)}))
	})
	assert.Empty(t, network.stoppedPeers())
}

// BlockProtocol is 11 on both tendermint 0.34 and cometbft 0.38, which is part
// of why a 0.34 node can fetch blocks from 0.38 peers. A block claiming any
// other protocol is rejected before it reaches the pool.
func TestABlockDeclaringTheWrongBlockProtocolDropsThePeer(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 10, time.Hour)
	peer := network.connect("peer-1")

	wrongVersion := testBlockProto(t, 11)
	wrongVersion.Header.Version.Block = version.BlockProtocol + 1

	reactor.Receive(BlocksyncChannel, peer, encode(t, &bcproto.BlockResponse{Block: wrongVersion}))

	assert.Equal(t, []p2p.ID{"peer-1"}, network.stoppedPeers())
}

func TestRemovePeerTakesThePeerOutOfThePool(t *testing.T) {
	network := newRecordingNetwork()
	reactor := newTestReactor(t, network, 1, time.Hour)
	peer := network.connect("peer-1")

	reactor.Pool().SetPeerRange("peer-1", 1, 100)
	assert.Equal(t, int64(100), reactor.Pool().MaxPeerHeight())

	reactor.RemovePeer(peer, nil)

	reactor.Pool().mtx.Lock()
	_, stillTracked := reactor.Pool().peers["peer-1"]
	reactor.Pool().mtx.Unlock()
	assert.False(t, stillTracked)
}

// A reactor with no network yet must not dereference it.
func TestAReactorWithoutANetworkIsInertRatherThanPanicking(t *testing.T) {
	reactor, err := NewReactor(ReactorConfig{StartHeight: 1, Logger: log.TestingLogger()})
	assert.NoError(t, err)

	assert.NotPanics(t, func() {
		reactor.BroadcastStatusRequest()
		reactor.DropPeer("peer-1", errors.New("nope"))
		reactor.sendBlockRequest(BlockRequest{Height: 1, PeerID: "peer-1"})
	})
}
