package p2p

import (
	"fmt"
	"log"
	"reflect"
	"time"

	"github.com/terra-money/mantlemint/lib/compat"

	"github.com/gogo/protobuf/proto"
	bc "github.com/tendermint/tendermint/blockchain"
	tmlog "github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/p2p"
	"github.com/tendermint/tendermint/p2p/conn"
	bcproto "github.com/tendermint/tendermint/proto/tendermint/blockchain"
	"github.com/tendermint/tendermint/types"
)

const (
	// BlocksyncChannel is the channel blocks and status updates travel on. It
	// is the same channel upstream uses (blockchain/v0.BlockchainChannel, and
	// blocksync.BlocksyncChannel in cometbft), repeated here so this package
	// does not depend on the upstream reactor for it. Its value is identical
	// across tendermint 0.34 and cometbft 0.38, which is part of why a 0.34
	// node can fetch blocks from 0.38 peers at all.
	BlocksyncChannel = byte(0x40)

	// statusUpdateInterval is how often every connected peer is re-asked for
	// its height range. This is upstream's statusUpdateIntervalSeconds and is
	// deliberately not configurable: without it maxPeerHeight is set once per
	// peer at handshake and never advances, so the feed silently freezes at
	// whatever tip existed when each peer connected.
	statusUpdateInterval = 10 * time.Second

	// peerErrorCapacity is upstream's errorsCh capacity. It must stay large
	// (bigger than the peer count): the pool raises peer errors from inside
	// AddBlock and onTimeout *while holding its own mutex*, so a short or
	// unbuffered channel deadlocks the pool with its lock held.
	peerErrorCapacity = 1000
)

// PeerNetwork is the narrow slice of *p2p.Switch the consumer reactor needs:
// resolve a peer by ID, broadcast to everyone, and drop a misbehaving peer.
// Depending on this instead of the concrete switch is what lets the reactor be
// tested without opening a socket.
//
// Tendermint 0.34 has no p2p.Envelope, so unlike the cometbft port this
// interface carries an already-encoded message and the channel to send it on.
type PeerNetwork interface {
	// Peer returns the connected peer with this ID, or nil if it is gone.
	Peer(id p2p.ID) p2p.Peer

	// Broadcast sends the encoded message to every connected peer.
	Broadcast(chID byte, msgBytes []byte)

	// StopPeerForError disconnects the peer and records the reason.
	StopPeerForError(peer p2p.Peer, reason interface{})
}

// switchNetwork adapts *p2p.Switch to PeerNetwork.
type switchNetwork struct {
	sw *p2p.Switch
}

func (n switchNetwork) Peer(id p2p.ID) p2p.Peer {
	peer := n.sw.Peers().Get(id)
	if peer == nil {
		return nil
	}
	return peer
}

func (n switchNetwork) Broadcast(chID byte, msgBytes []byte) {
	// Switch.Broadcast hands back a channel carrying one bool per peer. It is
	// buffered to the peer count, so discarding it leaks nothing and blocks
	// nobody; we have no use for per-peer delivery results because the status
	// ticker asks again regardless.
	n.sw.Broadcast(chID, msgBytes)
}

func (n switchNetwork) StopPeerForError(peer p2p.Peer, reason interface{}) {
	n.sw.StopPeerForError(peer, reason)
}

// ReactorConfig configures the consumer-only blocksync reactor.
type ReactorConfig struct {
	// StartHeight is the first height the pool will fetch. It must be positive.
	StartHeight int64

	// StatusInterval overrides the 10-second status broadcast interval. Tests
	// set it; production leaves it zero and gets upstream's interval.
	StatusInterval time.Duration

	// Network overrides the peer network. When nil the switch handed to
	// SetSwitch is used, which is what the node wiring does.
	Network PeerNetwork

	// Logger is the tendermint logger for the reactor and the pool.
	Logger tmlog.Logger
}

// Reactor is a blocksync reactor that consumes blocks and serves none. It
// answers status requests as an empty node (base 0, height 0) and answers block
// requests with NoBlockResponse, because silence is scored as unresponsive and
// gets us dropped by the very peers we need.
//
// It owns the block pool and the two pumps the pool cannot live without: the
// requestsCh dispatch loop and the errorsCh drain.
//
// Unlike the cometbft port, this reactor also owns message decoding: tendermint
// 0.34 hands Receive raw bytes rather than a decoded envelope, so a malformed
// message from a peer is this reactor's problem to detect.
type Reactor struct {
	p2p.BaseReactor

	pool       *BlockPool
	requestsCh chan BlockRequest
	errorsCh   chan PeerError

	network        PeerNetwork
	statusInterval time.Duration

	// lastStatus is when a peer last told us where its tip is, as Unix nanos.
	// The subscription's IsSynced needs it: peers that have stopped answering
	// status requests cannot vouch for the tip, however recently they connected.
	lastStatus compat.Int64
}

// NewReactor builds an inert consumer reactor. Nothing is started and no
// goroutine runs until Start, which the switch calls.
func NewReactor(config ReactorConfig) (*Reactor, error) {
	if config.StartHeight < 1 {
		return nil, fmt.Errorf("start height must be positive, got %d", config.StartHeight)
	}

	logger := config.Logger
	if logger == nil {
		logger = tmlog.NewNopLogger()
	}

	statusInterval := config.StatusInterval
	if statusInterval <= 0 {
		statusInterval = statusUpdateInterval
	}

	// Unbuffered, like upstream: a requester blocks until the dispatch loop has
	// taken its request, which is the back-pressure that keeps the pool from
	// running ahead of what we can actually send.
	requestsCh := make(chan BlockRequest)
	errorsCh := make(chan PeerError, peerErrorCapacity)

	reactor := &Reactor{
		pool:           NewBlockPool(config.StartHeight, requestsCh, errorsCh),
		requestsCh:     requestsCh,
		errorsCh:       errorsCh,
		network:        config.Network,
		statusInterval: statusInterval,
	}
	reactor.BaseReactor = *p2p.NewBaseReactor("BLOCKSYNC", reactor)
	reactor.SetLogger(logger)
	reactor.pool.SetLogger(logger.With("module", "blockpool"))

	return reactor, nil
}

// LastStatusUpdate is when a peer last answered a status request, or the zero
// time when none ever has.
func (r *Reactor) LastStatusUpdate() time.Time {
	nanos := r.lastStatus.Load()
	if nanos == 0 {
		return time.Time{}
	}

	return time.Unix(0, nanos)
}

// Pool exposes the block pool the reactor fills. The subscription drives it.
func (r *Reactor) Pool() *BlockPool {
	return r.pool
}

// SetSwitch records the switch and uses it as the peer network unless one was
// supplied explicitly.
func (r *Reactor) SetSwitch(sw *p2p.Switch) {
	r.BaseReactor.SetSwitch(sw)
	if sw != nil {
		r.network = switchNetwork{sw: sw}
	}
}

// GetChannels advertises only the blocksync channel, with upstream's sizing.
// Tendermint 0.34's ChannelDescriptor has no MessageType field; the reactor
// encodes and decodes for itself.
func (r *Reactor) GetChannels() []*conn.ChannelDescriptor {
	return []*conn.ChannelDescriptor{
		{
			ID:                  BlocksyncChannel,
			Priority:            5,
			SendQueueCapacity:   1000,
			RecvBufferCapacity:  50 * 4096,
			RecvMessageCapacity: bc.MaxMsgSize,
		},
	}
}

// OnStart starts the pool and the pump goroutine.
func (r *Reactor) OnStart() error {
	if err := r.pool.Start(); err != nil {
		return err
	}
	go r.pumpRoutine()
	return nil
}

// OnStop stops the pool, which also releases the pump.
func (r *Reactor) OnStop() {
	if err := r.pool.Stop(); err != nil {
		r.Logger.Error("failed to stop the block pool", "err", err)
	}
}

// pumpRoutine services everything the pool cannot service itself. It touches no
// emit channel, deliberately: sharing a goroutine with block emission would
// stop all fetching for the duration of every injection, and a peer timeout
// raised while an emit send is blocked would deadlock the pool permanently.
func (r *Reactor) pumpRoutine() {
	ticker := time.NewTicker(r.statusInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Quit():
			return
		case <-r.pool.Quit():
			return
		case request := <-r.requestsCh:
			r.sendBlockRequest(request)
		case peerError := <-r.errorsCh:
			r.DropPeer(peerError.PeerID, peerError)
		case <-ticker.C:
			r.BroadcastStatusRequest()
		}
	}
}

// send encodes pb and hands it to the peer's send queue. A full queue drops the
// message; every caller here tolerates that, because the pool re-requests on
// its own timeout and the status ticker asks again.
func (r *Reactor) send(peer p2p.Peer, pb proto.Message) {
	msgBytes, err := bc.EncodeMsg(pb)
	if err != nil {
		// Encoding our own message cannot fail on a well-formed build; if it
		// does, it is a bug here and not the peer's fault.
		r.Logger.Error("failed to encode outgoing message", "err", err)
		return
	}
	if queued := peer.TrySend(BlocksyncChannel, msgBytes); !queued {
		r.Logger.Debug("send queue is full, dropping message", "peer", peer.ID())
	}
}

// sendBlockRequest resolves the peer the pool picked and asks it for the block.
func (r *Reactor) sendBlockRequest(request BlockRequest) {
	peer := r.peer(request.PeerID)
	if peer == nil {
		return
	}
	r.send(peer, &bcproto.BlockRequest{Height: request.Height})
}

// BroadcastStatusRequest asks every connected peer where its tip is.
func (r *Reactor) BroadcastStatusRequest() {
	if r.network == nil {
		return
	}
	msgBytes, err := bc.EncodeMsg(&bcproto.StatusRequest{})
	if err != nil {
		r.Logger.Error("failed to encode status request", "err", err)
		return
	}
	r.network.Broadcast(BlocksyncChannel, msgBytes)
}

// AddPeer announces us as an empty node and then asks the peer for its range.
func (r *Reactor) AddPeer(peer p2p.Peer) {
	// It is fine if either send fails: the status ticker asks again.
	r.send(peer, &bcproto.StatusResponse{Base: 0, Height: 0})
	r.send(peer, &bcproto.StatusRequest{})
}

// RemovePeer takes the peer out of the pool, which reissues its requests.
func (r *Reactor) RemovePeer(peer p2p.Peer, _ interface{}) {
	r.pool.RemovePeer(peer.ID())
}

// Receive handles the five blocksync messages. We answer three of them as an
// empty node and feed the other two into the pool.
func (r *Reactor) Receive(chID byte, src p2p.Peer, msgBytes []byte) {
	message, err := bc.DecodeMsg(msgBytes)
	if err != nil {
		log.Printf("[block_feed/p2p] peer %s sent an undecodable message on channel %d: %v", src.ID(), chID, err)
		r.stopPeerForError(src, err)
		return
	}

	if err := bc.ValidateMsg(message); err != nil {
		log.Printf("[block_feed/p2p] peer %s sent an invalid message: %v", src.ID(), err)
		r.stopPeerForError(src, err)
		return
	}

	switch msg := message.(type) {
	case *bcproto.BlockRequest:
		// We never serve block data.
		r.send(src, &bcproto.NoBlockResponse{Height: msg.Height})

	case *bcproto.BlockResponse:
		r.receiveBlock(src, msg)

	case *bcproto.StatusRequest:
		// Answering honestly matters: staying silent is scored as unresponsive
		// and gets us dropped, starving the discovery we joined for.
		r.send(src, &bcproto.StatusResponse{Base: 0, Height: 0})

	case *bcproto.StatusResponse:
		r.lastStatus.Store(time.Now().UnixNano())
		r.pool.SetPeerRange(src.ID(), msg.Base, msg.Height)

	case *bcproto.NoBlockResponse:
		r.Logger.Debug("peer does not have the requested block", "peer", src.ID(), "height", msg.Height)
		r.pool.RedoRequestFrom(msg.Height, src.ID())

	default:
		r.Logger.Error(fmt.Sprintf("unknown message type %v", reflect.TypeOf(msg)))
	}
}

// receiveBlock parses a block response and hands it to the pool. Anything the
// peer got wrong costs it the connection; the switch removal path reissues its
// outstanding requests through RemovePeer.
//
// Tendermint 0.34 has no vote extensions, so unlike the cometbft port there is
// no extended commit to validate here. The commit that proves a block is the
// *next* block's LastCommit, which the subscription checks.
func (r *Reactor) receiveBlock(src p2p.Peer, msg *bcproto.BlockResponse) {
	block, err := types.BlockFromProto(msg.Block)
	if err != nil {
		log.Printf("[block_feed/p2p] peer %s sent an unparseable block: %v", src.ID(), err)
		r.stopPeerForError(src, err)
		return
	}

	// AddBlock returns nothing in 0.34: it raises a peer error internally when
	// the block was not the one requested. Note that happens on this goroutine
	// while the pool holds its mutex, which is why errorsCh is buffered.
	r.pool.AddBlock(src.ID(), block, msg.Block.Size())
}

// peer resolves a peer ID against the network, tolerating a reactor that has no
// network yet.
func (r *Reactor) peer(id p2p.ID) p2p.Peer {
	if r.network == nil {
		return nil
	}
	return r.network.Peer(id)
}

// DropPeer stops the peer named by a pool error, if it is still connected. The
// subscription calls it for peers that served a block whose commit did not
// verify; the pump calls it for the pool's own peer errors.
func (r *Reactor) DropPeer(id p2p.ID, reason error) {
	peer := r.peer(id)
	if peer == nil {
		return
	}
	log.Printf("[block_feed/p2p] dropping peer %s: %v", id, reason)
	r.network.StopPeerForError(peer, reason)
}

func (r *Reactor) stopPeerForError(peer p2p.Peer, reason error) {
	if r.network == nil {
		return
	}
	r.network.StopPeerForError(peer, reason)
}
