package p2p

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/terra-money/mantlemint/lib/compat"

	tmcfg "github.com/tendermint/tendermint/config"
	tmlog "github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/p2p"
	"github.com/tendermint/tendermint/p2p/pex"
	"github.com/tendermint/tendermint/version"
)

const (
	// nodeKeyFileName and addrBookFileName sit under MANTLEMINT_HOME/config,
	// beside app.toml, so node identity and discovered peers survive a restart
	// the same way the rest of the node's configuration does.
	nodeKeyFileName   = "node_key.json"
	addrBookFileName  = "addrbook.json"
	defaultListenAddr = "tcp://0.0.0.0:26656"
	defaultMoniker    = "mantlemint"
)

// NodeConfig describes the p2p node mantlemint joins the network with.
type NodeConfig struct {
	// ChainID must match the peers' network exactly or the handshake fails.
	ChainID string

	// Home is MANTLEMINT_HOME. The node key and the address book are written
	// under Home/config.
	Home string

	// ListenAddress is the p2p listen address; defaults to tcp://0.0.0.0:26656.
	ListenAddress string

	// Seeds are id@host:port addresses used for discovery on a cold address
	// book. They are dialled ONLY while the address book is empty, so a
	// specific node that must be reached does not belong here.
	Seeds []string

	// PersistentPeers are id@host:port addresses dialled unconditionally and
	// redialled after a disconnect. The archive nodes that retain chain-start
	// history belong here and nowhere else: a genesis sync is worthless
	// without them, and as seeds they would be dialled once at most.
	PersistentPeers []string

	// Moniker is the name advertised to peers; defaults to "mantlemint".
	Moniker string

	// BlockProtocolVersion overrides the advertised ProtocolVersion.Block. Zero
	// means the compile-time constant of the linked tendermint, which is the
	// right answer until peers bump it; the override exists because a mismatch
	// yields zero peers with no other symptom.
	BlockProtocolVersion uint64

	// AddrBookStrict, when non-nil, overrides tendermint's default (true),
	// which rejects non-routable peer addresses.
	AddrBookStrict *bool

	// Logger is the tendermint logger handed to the switch, book and PEX
	// reactor.
	Logger tmlog.Logger
}

// Node owns the switch, transport, address book and PEX reactor of a
// consumer-only p2p node.
//
// Construction is inert: NewNode allocates and validates everything but opens
// no socket and starts no goroutine, so the feed object exists before the RPC
// server starts. Start joins the network; Close leaves it and flushes the
// address book.
type Node struct {
	config     NodeConfig
	nodeKey    *p2p.NodeKey
	nodeInfo   p2p.DefaultNodeInfo
	listenAddr *p2p.NetAddress
	transport  *p2p.MultiplexTransport
	sw         *p2p.Switch
	book       pex.AddrBook
	pexReactor *pex.Reactor

	mtx     sync.Mutex
	started bool
}

// NewNode wires a consumer-only p2p node around the given reactor without
// starting anything.
func NewNode(config NodeConfig, reactor *Reactor) (*Node, error) {
	if config.ChainID == "" {
		return nil, errors.New("chain id is required")
	}
	if config.Home == "" {
		return nil, errors.New("home directory is required")
	}
	if reactor == nil {
		return nil, errors.New("reactor is required")
	}

	logger := config.Logger
	if logger == nil {
		logger = tmlog.NewNopLogger()
	}
	if config.ListenAddress == "" {
		config.ListenAddress = defaultListenAddr
	}
	if config.Moniker == "" {
		config.Moniker = defaultMoniker
	}
	if config.BlockProtocolVersion == 0 {
		config.BlockProtocolVersion = version.BlockProtocol
	}

	configDir := filepath.Join(config.Home, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", configDir, err)
	}

	// Generated on first run and reused afterwards, so our node ID -- and the
	// reputation peers attach to it -- survives a restart. Over a multi-week
	// sync that reputation is the difference between being served and being
	// deprioritised.
	nodeKey, err := p2p.LoadOrGenNodeKey(filepath.Join(configDir, nodeKeyFileName))
	if err != nil {
		return nil, fmt.Errorf("cannot load or generate the node key: %w", err)
	}

	p2pConfig := tmcfg.DefaultP2PConfig()
	p2pConfig.ListenAddress = config.ListenAddress
	p2pConfig.Seeds = strings.Join(config.Seeds, ",")
	p2pConfig.PersistentPeers = strings.Join(config.PersistentPeers, ",")
	p2pConfig.PexReactor = true
	if config.AddrBookStrict != nil {
		p2pConfig.AddrBookStrict = *config.AddrBookStrict
	}

	// We advertise exactly what we use: peer discovery and blocksync. No
	// consensus, no mempool, no evidence.
	nodeInfo := p2p.DefaultNodeInfo{
		ProtocolVersion: p2p.NewProtocolVersion(version.P2PProtocol, config.BlockProtocolVersion, 0),
		DefaultNodeID:   nodeKey.ID(),
		Network:         config.ChainID,
		Version:         version.TMCoreSemVer,
		Channels:        []byte{BlocksyncChannel, pex.PexChannel},
		Moniker:         config.Moniker,
		ListenAddr:      config.ListenAddress,
		Other: p2p.DefaultNodeInfoOther{
			TxIndex:    "off",
			RPCAddress: "",
		},
	}
	if err := nodeInfo.Validate(); err != nil {
		return nil, fmt.Errorf("node info is invalid: %w", err)
	}

	listenAddr, err := p2p.NewNetAddressString(p2p.IDAddressString(nodeKey.ID(), p2pConfig.ListenAddress))
	if err != nil {
		return nil, fmt.Errorf("invalid listen address %q: %w", p2pConfig.ListenAddress, err)
	}

	transport := p2p.NewMultiplexTransport(nodeInfo, *nodeKey, p2p.MConnConfig(p2pConfig))
	for _, option := range transportOptions(p2pConfig) {
		option(transport)
	}

	sw := p2p.NewSwitch(p2pConfig, transport)
	sw.SetLogger(logger.With("module", "p2p"))
	sw.SetNodeInfo(nodeInfo)
	sw.SetNodeKey(nodeKey)

	book := pex.NewAddrBook(filepath.Join(configDir, addrBookFileName), p2pConfig.AddrBookStrict)
	book.SetLogger(logger.With("module", "addrbook"))
	sw.SetAddrBook(book)

	sw.AddReactor("BLOCKSYNC", reactor)

	pexReactor := pex.NewReactor(book, &pex.ReactorConfig{Seeds: config.Seeds})
	pexReactor.SetLogger(logger.With("module", "pex"))
	sw.AddReactor("PEX", pexReactor)

	// Registered before Start so the switch redials them after a disconnect.
	// This is the difference that matters for a genesis sync: seeds are dialled
	// only while the address book is empty, so archive nodes configured as
	// seeds are contacted once and then never again.
	if len(config.PersistentPeers) > 0 {
		if err := sw.AddPersistentPeers(config.PersistentPeers); err != nil {
			return nil, fmt.Errorf("invalid persistent peers %s: %w", strings.Join(config.PersistentPeers, ", "), err)
		}
	}

	// The block protocol version is a compile-time constant of the linked
	// tendermint, not something read from genesis. Log it: after an upstream
	// bump a mismatch shows up only as "no peers ever connect".
	log.Printf("[block_feed/p2p] node %s on %s, listening at %s, block protocol version %d, channels blocksync(0x%02x)+pex(0x%02x), %d persistent peer(s), %d seed(s)",
		nodeKey.ID(), config.ChainID, config.ListenAddress, config.BlockProtocolVersion,
		BlocksyncChannel, pex.PexChannel, len(config.PersistentPeers), len(config.Seeds))

	return &Node{
		config:     config,
		nodeKey:    nodeKey,
		nodeInfo:   nodeInfo,
		listenAddr: listenAddr,
		transport:  transport,
		sw:         sw,
		book:       book,
		pexReactor: pexReactor,
	}, nil
}

// Start opens the listener, joins the network, and dials the persistent peers.
// It is separate from construction on purpose; nothing dials before it is
// called.
func (n *Node) Start() error {
	n.mtx.Lock()
	defer n.mtx.Unlock()

	if n.started {
		return errors.New("p2p node is already started")
	}

	if err := n.transport.Listen(*n.listenAddr); err != nil {
		return fmt.Errorf("cannot listen at %s: %w", n.config.ListenAddress, err)
	}
	if err := n.sw.Start(); err != nil {
		_ = n.transport.Close()
		return fmt.Errorf("cannot start the p2p switch: %w", err)
	}

	n.started = true

	// Asynchronous, like tendermint's own node: dialling blocks on unreachable
	// addresses, and a peer that is down at startup is redialled by the switch
	// because it is persistent.
	if len(n.config.PersistentPeers) > 0 {
		peers := append([]string(nil), n.config.PersistentPeers...)
		go func() {
			if err := n.sw.DialPeersAsync(peers); err != nil {
				log.Printf("[block_feed/p2p] dialling persistent peers failed: %v", err)
			}
		}()
	}

	log.Printf("[block_feed/p2p] joined %s with %d persistent peer(s) and %d seed(s)",
		n.config.ChainID, len(n.config.PersistentPeers), len(n.config.Seeds))

	return nil
}

// Close stops the switch, which stops the reactors, and then flushes the
// address book. Without the flush every restart loses the peers discovered
// since the last periodic save and falls back to the seeds -- which the spike
// did, so every one of its runs rediscovered the network from scratch.
func (n *Node) Close() error {
	n.mtx.Lock()
	defer n.mtx.Unlock()

	var errs []error

	// Captured before anything below stops it: by the time we reach the Save
	// call, the book is never running (we stop it ourselves), so this is the
	// only point where "was it ever started" is still observable. A node that
	// never started never ran pex.Reactor.OnStart, which is the only thing that
	// loads and starts the address book. Saving in that case would overwrite an
	// operator's populated addrbook.json with an empty in-memory one.
	bookWasRunning := n.book.IsRunning()

	if n.sw.IsRunning() {
		if err := n.sw.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("stopping the p2p switch: %w", err))
		}
	}
	// The switch stops its reactors, but stop PEX explicitly too: it owns the
	// address book, and a node that failed to start never handed it to a
	// running switch.
	if n.pexReactor.IsRunning() {
		if err := n.pexReactor.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("stopping the pex reactor: %w", err))
		}
	}
	if n.book.IsRunning() {
		if err := n.book.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("stopping the address book: %w", err))
		}
	}
	// The book's save routine writes the file once more on its way out, on its
	// own goroutine. Wait for it -- whoever stopped the book, the switch or us
	// -- so that Close returning means nothing else will touch the file. This
	// is unconditional: a book stopped by the switch above is already not
	// running. pex.AddrBook does not expose Wait, but the book behind it does.
	if waiter, ok := n.book.(interface{ Wait() }); ok {
		waiter.Wait()
	}
	// Save rather than trusting the book's own shutdown save, which races the
	// process exit. Only when the book actually started: an unstarted book was
	// never loaded from disk, so saving it would clobber the file.
	if bookWasRunning {
		n.book.Save()
	}

	if n.started {
		if err := n.transport.Close(); err != nil {
			errs = append(errs, fmt.Errorf("closing the p2p transport: %w", err))
		}
		n.started = false
	}

	return compat.Join(errs...)
}

// NodeID is the persistent identity this node advertises.
func (n *Node) NodeID() p2p.ID {
	return n.nodeKey.ID()
}

// NodeInfo is what peers see of us during the handshake.
func (n *Node) NodeInfo() p2p.DefaultNodeInfo {
	return n.nodeInfo
}

// Switch exposes the running switch, for the reactor wiring and for tests.
func (n *Node) Switch() *p2p.Switch {
	return n.sw
}

// AddrBookPath is the file the discovered peers are persisted to. Startup
// diagnostics name it: with no seeds and no persistent peers, that file is the
// node's only way back into the network.
func (n *Node) AddrBookPath() string {
	return filepath.Join(n.config.Home, "config", addrBookFileName)
}

// AddrBook exposes the address book, whose file is the discovery state that
// must survive a restart.
func (n *Node) AddrBook() pex.AddrBook {
	return n.book
}

// transportOptions mirrors tendermint's own node wiring (node/node.go,
// createTransport). These are the only defenses against a raw TCP accept flood
// or a single IP monopolising inbound connection slots that run BEFORE the
// costly secret handshake. p2p.Switch.acceptRoutine caps peer count too, but
// only after that handshake, so without these a publicly dialable node pays the
// handshake cost once per malicious connection.
//
// The options are chosen here rather than applied inline so the choice itself
// is testable: the transport's own fields are unexported and have no getters,
// and asserting against them would couple this package's tests to tendermint's
// private layout, which a version bump would silently break.
func transportOptions(p2pConfig *tmcfg.P2PConfig) []func(*p2p.MultiplexTransport) {
	options := []func(*p2p.MultiplexTransport){
		p2p.MultiplexTransportMaxIncomingConnections(p2pConfig.MaxNumInboundPeers),
	}
	if !p2pConfig.AllowDuplicateIP {
		options = append(options, p2p.MultiplexTransportConnFilters(p2p.ConnDuplicateIPFilter()))
	}

	return options
}
