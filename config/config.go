package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/cosmos/cosmos-sdk/x/crisis"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	terra "github.com/terra-money/core/app"
)

const (
	// BlockSourceRPC pulls blocks from an operator-run RPC/websocket node. It
	// is the default, so an existing deployment that sets no BLOCK_SOURCE
	// behaves exactly as before.
	BlockSourceRPC = "rpc"

	// BlockSourceP2P joins the tendermint p2p network as a consumer-only node
	// and fetches blocks over blocksync. This is what a genesis sync uses: no
	// public RPC reaches deep enough to serve the chain's first blocks.
	BlockSourceP2P = "p2p"
)

type Config struct {
	GenesisPath  string
	Home         string
	ChainID      string
	RPCEndpoints []string
	WSEndpoints  []string
	MantlemintDB string
	IndexerDB    string
	DisableSync  bool

	// ColdDir is the directory of the cold store, which holds the state's
	// history: the MANTLEMINT_DB database inside it. Empty keeps the single
	// store under MANTLEMINT_HOME, exactly as before the split.
	ColdDir string

	// ColdInitDict is the path of a zstd dictionary that a new two-store
	// database registers when it is created, so that history is compressed
	// from the first write. It is refused for any other database.
	ColdInitDict string

	// BlockSource selects where blocks come from: BlockSourceRPC or
	// BlockSourceP2P.
	BlockSource string

	// P2PPersistentPeers are id@host:port addresses dialled unconditionally
	// and redialled after a disconnect. The archive nodes that retain
	// chain-start history belong here: seeds are dialled only while the
	// address book is empty, so an archive node configured as a seed is
	// contacted once at most.
	P2PPersistentPeers []string

	// P2PSeeds are id@host:port addresses used to discover peers on a cold
	// address book. Useful for finding the network; not for reaching a
	// particular node.
	P2PSeeds []string

	// P2PListenAddress is the p2p listen address; empty means the p2p node's
	// own default.
	P2PListenAddress string

	// P2PMoniker is the name advertised to peers; empty means the p2p node's
	// own default.
	P2PMoniker string

	// P2PBlockProtocolVersion overrides the advertised ProtocolVersion.Block.
	// Zero means the compile-time constant of the linked tendermint, which is
	// correct until the network bumps it. The override exists because a
	// mismatch produces zero peers and no other symptom.
	P2PBlockProtocolVersion uint64
}

// NewConfig converts envvars into consumable config chunks.
//
// RPC_ENDPOINTS and WS_ENDPOINTS used to be mandatory unconditionally, which a
// pure p2p sync has no use for. They are now required only under
// BLOCK_SOURCE=rpc; getValidEnv still panics for the variables that are
// mandatory whatever the block source.
func NewConfig() (Config, error) {
	cfg := Config{
		// GenesisPath sets the location of genesis
		GenesisPath: getValidEnv("GENESIS_PATH"),

		// Home sets where the default terra home is.
		Home: getValidEnv("MANTLEMINT_HOME"),

		// ChainID sets expected chain id for this mantlemint instance
		ChainID: getValidEnv("CHAIN_ID"),

		// RPCEndpoints is where to pull txs from when fast-syncing.
		// Required under BLOCK_SOURCE=rpc, validated below.
		RPCEndpoints: getEnvList("RPC_ENDPOINTS"),

		// WSEndpoints is where to pull txs from when normal syncing.
		// Required under BLOCK_SOURCE=rpc, validated below.
		WSEndpoints: getEnvList("WS_ENDPOINTS"),

		// MantlemintDB is the db name for mantlemint. Defaults to terra.DefaultHome
		MantlemintDB: func() string {
			mantlemintDB := getValidEnv("MANTLEMINT_DB")
			if mantlemintDB == "" {
				return terra.DefaultNodeHome
			} else {
				return mantlemintDB
			}
		}(),

		// IndexerDB is the db name for indexed data. It also holds the block
		// archive, so it is mandatory under every block source.
		IndexerDB: getValidEnv("INDEXER_DB"),

		// ColdDir moves history onto its own store, and is meant for a
		// different device. Unset keeps one store.
		ColdDir: getOptionalEnv("MANTLEMINT_COLD_DIR"),

		// ColdInitDict is only read when a new two-store database is
		// created; the database refuses it on every other start.
		ColdInitDict: getOptionalEnv("MANTLEMINT_COLD_INIT_DICT"),

		// DisableSync sets a flag where if true mantlemint won't accept any blocks (usually for debugging)
		DisableSync: func() bool {
			disableSync := getValidEnv("DISABLE_SYNC")
			return disableSync == "true"
		}(),

		// BlockSource selects the block transport; rpc unless asked otherwise,
		// so an existing deployment is unaffected.
		BlockSource: func() string {
			if source := getOptionalEnv("BLOCK_SOURCE"); source != "" {
				return source
			}
			return BlockSourceRPC
		}(),

		// The p2p settings are all ignored under BLOCK_SOURCE=rpc.
		P2PPersistentPeers: getEnvList("P2P_PERSISTENT_PEERS"),
		P2PSeeds:           getEnvList("P2P_SEEDS"),
		P2PListenAddress:   getOptionalEnv("P2P_LISTEN_ADDRESS"),
		P2PMoniker:         getOptionalEnv("P2P_MONIKER"),
	}

	if raw := getOptionalEnv("P2P_BLOCK_PROTOCOL_VERSION"); raw != "" {
		version, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return Config{}, fmt.Errorf("P2P_BLOCK_PROTOCOL_VERSION must be a number, got %q: %w", raw, err)
		}
		cfg.P2PBlockProtocolVersion = version
	}

	viper.SetConfigType("toml")
	viper.SetConfigName("app")
	viper.AutomaticEnv()
	viper.AddConfigPath(filepath.Join(cfg.Home, "config"))

	if bindErr := registerFlags(); bindErr != nil {
		return Config{}, bindErr
	}

	// An app.toml under MANTLEMINT_HOME/config is mandatory: viper treats a
	// missing file as an error and always has. An operator provisioning a new
	// home has to create one, even an empty one.
	if err := viper.MergeInConfig(); err != nil {
		return Config{}, fmt.Errorf("failed to merge configuration (an app.toml under %s is required, even an empty one): %w",
			filepath.Join(cfg.Home, "config"), err)
	}

	if err := cfg.validate(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// validate applies the rules that depend on more than one variable. Every
// message names the variable to change, because these failures are read by an
// operator watching a container refuse to start.
func (cfg Config) validate() error {
	switch cfg.BlockSource {
	case BlockSourceRPC:
		if len(cfg.RPCEndpoints) == 0 {
			return fmt.Errorf("RPC_ENDPOINTS is required when BLOCK_SOURCE is %q; set it, or set BLOCK_SOURCE=%s to fetch blocks from the p2p network instead",
				BlockSourceRPC, BlockSourceP2P)
		}
		if len(cfg.WSEndpoints) == 0 {
			return fmt.Errorf("WS_ENDPOINTS is required when BLOCK_SOURCE is %q; set it, or set BLOCK_SOURCE=%s to fetch blocks from the p2p network instead",
				BlockSourceRPC, BlockSourceP2P)
		}
	case BlockSourceP2P:
		if len(cfg.P2PPersistentPeers) == 0 && len(cfg.P2PSeeds) == 0 && !hasKnownPeers(cfg.Home) {
			return fmt.Errorf("BLOCK_SOURCE=%s has no way into the network: set P2P_PERSISTENT_PEERS to a comma-separated list of id@host:port addresses, "+
				"or P2P_SEEDS for open discovery, or restore an address book with known peers at %s",
				BlockSourceP2P, addrBookPath(cfg.Home))
		}
		if len(cfg.P2PPersistentPeers) == 0 {
			// Not an error: a node resuming mid-chain finds ordinary peers
			// through discovery. It is a warning because the one case that
			// silently never resolves -- syncing from the chain's first blocks
			// -- looks identical to an unreachable archive.
			fmt.Printf("[config] warning: no P2P_PERSISTENT_PEERS configured. Seeds are dialled only while the address book is empty, " +
				"so they cannot be relied on to reach a particular archive node. Syncing deep history needs an archive peer set here.\n")
		}
	default:
		return fmt.Errorf("unrecognized BLOCK_SOURCE %q; accepted values are %q and %q", cfg.BlockSource, BlockSourceRPC, BlockSourceP2P)
	}

	if cfg.ColdDir != "" {
		// Opening one goleveldb as both tiers would fail on its lock at best.
		// At worst -- through a path spelled differently -- it would be a
		// store whose watermark and history share a directory with state
		// that says otherwise. Either way the operator meant something else.
		warm := resolveDBPath(cfg.Home, cfg.MantlemintDB)
		cold := resolveDBPath(cfg.ColdDir, cfg.MantlemintDB)
		if warm == cold {
			return fmt.Errorf("MANTLEMINT_COLD_DIR=%s puts the cold store at %s, which is the warm store under MANTLEMINT_HOME=%s. "+
				"Point MANTLEMINT_COLD_DIR at a directory on the history device, or unset it to keep a single store",
				cfg.ColdDir, cold, cfg.Home)
		}
	}

	if cfg.ColdInitDict != "" && cfg.ColdDir == "" {
		// A dictionary compresses the cold store's history; a single store
		// has none, and would otherwise ignore the setting in silence.
		return fmt.Errorf("MANTLEMINT_COLD_INIT_DICT=%s is set, but MANTLEMINT_COLD_DIR is not: a dictionary compresses the cold store, "+
			"and a single store has none. Set MANTLEMINT_COLD_DIR to create a new two-store database, or unset MANTLEMINT_COLD_INIT_DICT",
			cfg.ColdInitDict)
	}

	return nil
}

// resolveDBPath is where the store named name in dir really is: tm-db's
// <dir>/<name>.db, made absolute, with symlinks followed as far as the path
// exists, so two spellings of one directory compare equal.
func resolveDBPath(dir, name string) string {
	path := filepath.Join(dir, name+".db")
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	// The store may not exist yet; resolve the directory it will be made in.
	if resolved, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(resolved, filepath.Base(path))
	}
	return path
}

// registerFlags registers the process-wide flags exactly once. pflag panics on
// a redefined flag, so without this guard NewConfig can only ever be called a
// single time in a process -- which is true of the binary but makes the
// function untestable.
var (
	flagsOnce sync.Once
	flagsErr  error
)

func registerFlags() error {
	flagsOnce.Do(func() {
		pflag.Bool(crisis.FlagSkipGenesisInvariants, false, "Skip x/crisis invariants check on startup")
		pflag.Parse()
		if err := viper.BindPFlags(pflag.CommandLine); err != nil {
			flagsErr = fmt.Errorf("failed to bind flags: %w", err)
		}
	})

	return flagsErr
}

func (cfg Config) Print() {
	fmt.Println(cfg)
}

// addrBookPath is where the p2p node persists the peers it has discovered. It
// is duplicated from block_feed/p2p rather than imported, because config must
// not depend on the block feed.
func addrBookPath(home string) string {
	return filepath.Join(home, "config", "addrbook.json")
}

// hasKnownPeers reports whether the address book holds at least one address. A
// book that exists but lists nothing is as useless as no book at all, and a
// node with neither has no way to find the network.
func hasKnownPeers(home string) bool {
	content, err := os.ReadFile(addrBookPath(home))
	if err != nil {
		return false
	}

	var book struct {
		Addrs []json.RawMessage `json:"addrs"`
	}
	if err := json.Unmarshal(content, &book); err != nil {
		return false
	}

	return len(book.Addrs) > 0
}

// getValidEnv is for variables that are mandatory whatever the block source.
func getValidEnv(tag string) string {
	if e := os.Getenv(tag); e == "" {
		panic(fmt.Errorf("environment variable %s not set; expected string, got %s \"\"", tag, e))
	} else {
		return e
	}
}

func getOptionalEnv(tag string) string {
	return os.Getenv(tag)
}

// getEnvList reads a comma-separated variable. An absent or empty variable is
// the empty list, which is what makes "required only under some block sources"
// expressible; a present one is split exactly as it always has been.
func getEnvList(tag string) []string {
	raw := getOptionalEnv(tag)
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	return strings.Split(raw, ",")
}
