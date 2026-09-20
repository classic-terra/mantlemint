package p2p

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/p2p"
	"github.com/tendermint/tendermint/p2p/pex"
	"github.com/tendermint/tendermint/version"
)

func newTestNode(t *testing.T, mutate func(*NodeConfig)) *Node {
	t.Helper()

	reactor, err := NewReactor(ReactorConfig{StartHeight: 4724001, Logger: log.TestingLogger()})
	assert.NoError(t, err)

	config := NodeConfig{
		ChainID: "columbus-5",
		Home:    t.TempDir(),
		// Port 0 so a test never collides with a real node or another test.
		ListenAddress: "tcp://127.0.0.1:0",
		Logger:        log.TestingLogger(),
	}
	if mutate != nil {
		mutate(&config)
	}

	node, err := NewNode(config, reactor)
	assert.NoError(t, err)

	return node
}

func TestNewNodeRejectsAnIncompleteConfig(t *testing.T) {
	reactor, err := NewReactor(ReactorConfig{StartHeight: 1, Logger: log.TestingLogger()})
	assert.NoError(t, err)

	_, err = NewNode(NodeConfig{Home: t.TempDir()}, reactor)
	assert.Error(t, err, "a missing chain id must be rejected: it is what the handshake matches on")

	_, err = NewNode(NodeConfig{ChainID: "columbus-5"}, reactor)
	assert.Error(t, err)

	_, err = NewNode(NodeConfig{ChainID: "columbus-5", Home: t.TempDir()}, nil)
	assert.Error(t, err)
}

// The two values that silently prevent every handshake are the chain id and
// the block protocol version, so both are asserted rather than assumed.
func TestNodeInfoAdvertisesTheBlocksyncAndPexChannelsOnly(t *testing.T) {
	node := newTestNode(t, nil)

	info := node.NodeInfo()
	assert.Equal(t, "columbus-5", info.Network)
	assert.ElementsMatch(t, []byte{BlocksyncChannel, pex.PexChannel}, info.Channels)
	assert.Equal(t, version.P2PProtocol, info.ProtocolVersion.P2P)

	// 11 on tendermint 0.34 and on cometbft 0.38 alike, which is what lets this
	// binary fetch blocks from today's peers.
	assert.Equal(t, version.BlockProtocol, info.ProtocolVersion.Block)
	assert.Equal(t, uint64(11), info.ProtocolVersion.Block)

	// We serve no RPC and index no transactions for peers.
	assert.Equal(t, "off", info.Other.TxIndex)
	assert.Empty(t, info.Other.RPCAddress)
}

func TestTheBlockProtocolVersionCanBeOverridden(t *testing.T) {
	node := newTestNode(t, func(c *NodeConfig) { c.BlockProtocolVersion = 12 })

	assert.Equal(t, uint64(12), node.NodeInfo().ProtocolVersion.Block)
}

// The node ID is the reputation peers attach to us. Over a multi-week sync,
// regenerating it on every restart means starting from nothing each time.
func TestTheNodeKeyIsGeneratedOnceAndReusedAcrossRestarts(t *testing.T) {
	home := t.TempDir()

	first := newTestNode(t, func(c *NodeConfig) { c.Home = home })
	keyPath := filepath.Join(home, "config", nodeKeyFileName)

	_, err := os.Stat(keyPath)
	assert.NoError(t, err, "the node key was not written under Home/config")

	second := newTestNode(t, func(c *NodeConfig) { c.Home = home })
	assert.Equal(t, first.NodeID(), second.NodeID(), "the node identity changed across a restart")
}

func TestTheAddressBookPathIsUnderTheConfiguredHome(t *testing.T) {
	home := t.TempDir()
	node := newTestNode(t, func(c *NodeConfig) { c.Home = home })

	assert.Equal(t, filepath.Join(home, "config", addrBookFileName), node.AddrBookPath())
}

// Persistent peers are what a genesis sync depends on: seeds are dialled only
// while the address book is empty, so an archive node configured as a seed is
// contacted once at most.
func TestPersistentPeersAreRegisteredWithTheSwitch(t *testing.T) {
	peerID := "0868afe004978e0e8db11a0c2d1d13bc7c9f4644"
	node := newTestNode(t, func(c *NodeConfig) {
		c.PersistentPeers = []string{peerID + "@169.155.169.234:26656"}
	})

	assert.True(t, node.Switch().IsPeerPersistent(mustNetAddress(t, peerID+"@169.155.169.234:26656")))
}

func TestAMalformedPersistentPeerIsRejectedAtConstruction(t *testing.T) {
	reactor, err := NewReactor(ReactorConfig{StartHeight: 1, Logger: log.TestingLogger()})
	assert.NoError(t, err)

	_, err = NewNode(NodeConfig{
		ChainID:         "columbus-5",
		Home:            t.TempDir(),
		ListenAddress:   "tcp://127.0.0.1:0",
		PersistentPeers: []string{"not-an-address"},
		Logger:          log.TestingLogger(),
	}, reactor)

	assert.Error(t, err, "a bad peer address must fail at startup, not silently at dial time")
	assert.Contains(t, err.Error(), "not-an-address")
}

func TestAnInvalidListenAddressIsRejectedAtConstruction(t *testing.T) {
	reactor, err := NewReactor(ReactorConfig{StartHeight: 1, Logger: log.TestingLogger()})
	assert.NoError(t, err)

	_, err = NewNode(NodeConfig{
		ChainID:       "columbus-5",
		Home:          t.TempDir(),
		ListenAddress: "not a listen address",
		Logger:        log.TestingLogger(),
	}, reactor)

	assert.Error(t, err)
}

// Construction opens no socket, so the feed object can exist before anything
// joins the network.
func TestConstructionOpensNoSocket(t *testing.T) {
	node := newTestNode(t, nil)

	assert.False(t, node.Switch().IsRunning())
	assert.NoError(t, node.Close(), "closing a node that never started must be harmless")
}

func TestStartingTwiceIsRefused(t *testing.T) {
	node := newTestNode(t, nil)
	assert.NoError(t, node.Start())
	t.Cleanup(func() { assert.NoError(t, node.Close()) })

	assert.Error(t, node.Start())
}

func TestAStartedNodeStopsCleanly(t *testing.T) {
	node := newTestNode(t, nil)

	assert.NoError(t, node.Start())
	assert.True(t, node.Switch().IsRunning())

	assert.NoError(t, node.Close())
	assert.False(t, node.Switch().IsRunning())
}

// The spike never persisted its address book, so every run rediscovered the
// network from its seeds. A multi-week sync cannot afford that.
func TestTheAddressBookIsWrittenOnClose(t *testing.T) {
	home := t.TempDir()
	node := newTestNode(t, func(c *NodeConfig) { c.Home = home })

	assert.NoError(t, node.Start())
	assert.NoError(t, node.Close())

	_, err := os.Stat(node.AddrBookPath())
	assert.NoError(t, err, "the address book was never written")
}

// A node that never started never loaded the book from disk, so saving it
// would replace an operator's populated file with an empty one.
func TestClosingAnUnstartedNodeDoesNotClobberAnExistingAddressBook(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(home, "config")
	assert.NoError(t, os.MkdirAll(configDir, 0o700))

	existing := []byte(`{"key":"deadbeef","addrs":[]}`)
	bookPath := filepath.Join(configDir, addrBookFileName)
	assert.NoError(t, os.WriteFile(bookPath, existing, 0o600))

	node := newTestNode(t, func(c *NodeConfig) { c.Home = home })
	assert.NoError(t, node.Close())

	after, err := os.ReadFile(bookPath)
	assert.NoError(t, err)
	assert.Equal(t, existing, after, "an unstarted node overwrote the address book")
}

func mustNetAddress(t *testing.T, address string) *p2p.NetAddress {
	t.Helper()

	netAddress, err := p2p.NewNetAddressString(address)
	assert.NoError(t, err)

	return netAddress
}
