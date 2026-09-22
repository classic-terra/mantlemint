package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

// mandatory names the variables that are required whatever the block source.
// They are set for every test so that each one exercises the rule it is about
// rather than tripping over an unrelated missing variable.
func setMandatory(t *testing.T, home string) {
	t.Helper()

	setenv(t, "GENESIS_PATH", filepath.Join(home, "genesis.json"))
	setenv(t, "MANTLEMINT_HOME", home)
	setenv(t, "CHAIN_ID", "columbus-5")
	setenv(t, "MANTLEMINT_DB", "mantlemint")
	setenv(t, "INDEXER_DB", "indexer")
	setenv(t, "DISABLE_SYNC", "false")

	// viper treats a missing app.toml as an error, so every home needs one.
	// This is production behaviour, not a test fixture: an operator has to
	// create the file too.
	configDir := filepath.Join(home, "config")
	assert.NoError(t, os.MkdirAll(configDir, 0o700))
	if _, err := os.Stat(filepath.Join(configDir, "app.toml")); os.IsNotExist(err) {
		assert.NoError(t, os.WriteFile(filepath.Join(configDir, "app.toml"), []byte(""), 0o600))
	}
}

func TestAMissingAppTomlIsReportedWithThePathToCreateItIn(t *testing.T) {
	home := t.TempDir()
	setenv(t, "GENESIS_PATH", filepath.Join(home, "genesis.json"))
	setenv(t, "MANTLEMINT_HOME", home)
	setenv(t, "CHAIN_ID", "columbus-5")
	setenv(t, "MANTLEMINT_DB", "mantlemint")
	setenv(t, "INDEXER_DB", "indexer")
	setenv(t, "DISABLE_SYNC", "false")
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_PERSISTENT_PEERS", "abc@1.2.3.4:26656")

	_, err := NewConfig()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "app.toml")
	assert.Contains(t, err.Error(), filepath.Join(home, "config"))
}

func TestTheDefaultBlockSourceIsRPCSoExistingDeploymentsAreUnaffected(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "RPC_ENDPOINTS", "http://localhost:26657")
	setenv(t, "WS_ENDPOINTS", "ws://localhost:26657/websocket")

	cfg, err := NewConfig()

	assert.NoError(t, err)
	assert.Equal(t, BlockSourceRPC, cfg.BlockSource)
	assert.Equal(t, []string{"http://localhost:26657"}, cfg.RPCEndpoints)
}

// This is the whole point of relaxing getValidEnv: a genesis sync has no RPC
// node beside it, and used to be unable to start at all.
func TestAP2PSyncStartsWithNoRPCOrWebsocketEndpoints(t *testing.T) {
	home := t.TempDir()
	setMandatory(t, home)
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_PERSISTENT_PEERS", "abc@169.155.169.234:26656")

	cfg, err := NewConfig()

	assert.NoError(t, err)
	assert.Equal(t, BlockSourceP2P, cfg.BlockSource)
	assert.Empty(t, cfg.RPCEndpoints)
	assert.Empty(t, cfg.WSEndpoints)
}

func TestAnRPCSyncStillRequiresItsEndpoints(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "WS_ENDPOINTS", "ws://localhost:26657/websocket")

	_, err := NewConfig()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "RPC_ENDPOINTS is required")
	// The message has to say what to do instead, not only what is missing.
	assert.Contains(t, err.Error(), "BLOCK_SOURCE=p2p")
}

func TestAnRPCSyncStillRequiresItsWebsocketEndpoints(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "RPC_ENDPOINTS", "http://localhost:26657")

	_, err := NewConfig()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "WS_ENDPOINTS is required")
}

func TestPersistentPeersAndSeedsAreSeparateSettings(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_PERSISTENT_PEERS", "abc@169.155.169.234:26656,def@169.155.171.131:26656")
	setenv(t, "P2P_SEEDS", "seed@1.2.3.4:26656")

	cfg, err := NewConfig()

	assert.NoError(t, err)
	assert.Len(t, cfg.P2PPersistentPeers, 2)
	assert.Equal(t, []string{"seed@1.2.3.4:26656"}, cfg.P2PSeeds)
	// Neither may silently populate the other: seeds are dialled only while the
	// address book is empty, so an archive node in the wrong field is reached
	// once at most.
	assert.NotContains(t, cfg.P2PSeeds, "abc@169.155.169.234:26656")
	assert.NotContains(t, cfg.P2PPersistentPeers, "seed@1.2.3.4:26656")
}

func TestSeedsAloneAreAcceptedForOrdinaryDiscovery(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_SEEDS", "seed@1.2.3.4:26656")

	cfg, err := NewConfig()

	assert.NoError(t, err, "a node resuming mid-chain finds ordinary peers through discovery")
	assert.Empty(t, cfg.P2PPersistentPeers)
}

func TestAP2PSyncWithNoWayIntoTheNetworkIsRejected(t *testing.T) {
	home := t.TempDir()
	setMandatory(t, home)
	setenv(t, "BLOCK_SOURCE", "p2p")

	_, err := NewConfig()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "P2P_PERSISTENT_PEERS")
	assert.Contains(t, err.Error(), "P2P_SEEDS")
	// The third way in is an address book, so the path is named.
	assert.Contains(t, err.Error(), filepath.Join(home, "config", "addrbook.json"))
}

// A populated address book is a third way in, so a restarted node needs
// neither peers nor seeds configured.
func TestAPopulatedAddressBookIsAWayIntoTheNetwork(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(home, "config")
	assert.NoError(t, os.MkdirAll(configDir, 0o700))
	assert.NoError(t, os.WriteFile(filepath.Join(configDir, "addrbook.json"),
		[]byte(`{"key":"abc","addrs":[{"addr":{"id":"x","ip":"1.2.3.4","port":26656}}]}`), 0o600))

	setMandatory(t, home)
	setenv(t, "BLOCK_SOURCE", "p2p")

	_, err := NewConfig()

	assert.NoError(t, err)
}

// An empty book is as useless as no book at all, and that must not read as a
// way in.
func TestAnEmptyAddressBookIsNotAWayIntoTheNetwork(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(home, "config")
	assert.NoError(t, os.MkdirAll(configDir, 0o700))
	assert.NoError(t, os.WriteFile(filepath.Join(configDir, "addrbook.json"),
		[]byte(`{"key":"abc","addrs":[]}`), 0o600))

	setMandatory(t, home)
	setenv(t, "BLOCK_SOURCE", "p2p")

	_, err := NewConfig()

	assert.Error(t, err)
}

func TestACorruptAddressBookIsNotAWayIntoTheNetwork(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(home, "config")
	assert.NoError(t, os.MkdirAll(configDir, 0o700))
	assert.NoError(t, os.WriteFile(filepath.Join(configDir, "addrbook.json"), []byte("{not json"), 0o600))

	setMandatory(t, home)
	setenv(t, "BLOCK_SOURCE", "p2p")

	_, err := NewConfig()

	assert.Error(t, err)
}

func TestAnUnrecognisedBlockSourceIsRejectedWithTheAcceptedValues(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "BLOCK_SOURCE", "carrier-pigeon")

	_, err := NewConfig()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "carrier-pigeon")
	assert.Contains(t, err.Error(), `"rpc"`)
	assert.Contains(t, err.Error(), `"p2p"`)
}

// A mismatch produces zero peers and no other symptom, so the override has to
// exist -- and has to fail loudly when it is not a number.
func TestTheBlockProtocolVersionOverrideIsParsed(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_PERSISTENT_PEERS", "abc@1.2.3.4:26656")
	setenv(t, "P2P_BLOCK_PROTOCOL_VERSION", "12")

	cfg, err := NewConfig()

	assert.NoError(t, err)
	assert.Equal(t, uint64(12), cfg.P2PBlockProtocolVersion)
}

func TestANonNumericBlockProtocolVersionIsRejected(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_PERSISTENT_PEERS", "abc@1.2.3.4:26656")
	setenv(t, "P2P_BLOCK_PROTOCOL_VERSION", "eleven")

	_, err := NewConfig()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "eleven")
}

func TestTheBlockProtocolVersionDefaultsToTheLinkedTendermint(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_PERSISTENT_PEERS", "abc@1.2.3.4:26656")

	cfg, err := NewConfig()

	assert.NoError(t, err)
	assert.Equal(t, uint64(0), cfg.P2PBlockProtocolVersion, "zero means 'use the compile-time constant'")
}

// An empty list must be empty, not a slice holding one empty string -- which is
// what strings.Split returns and what made "required only sometimes"
// inexpressible before.
func TestAnAbsentListVariableIsAnEmptyListRatherThanOneEmptyString(t *testing.T) {
	assert.Empty(t, getEnvList("DEFINITELY_NOT_SET_ANYWHERE"))

	setenv(t, "A_BLANK_LIST", "   ")
	assert.Empty(t, getEnvList("A_BLANK_LIST"))
}

func TestNoColdDirectoryKeepsASingleStore(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_PERSISTENT_PEERS", "abc@1.2.3.4:26656")
	setenv(t, "MANTLEMINT_COLD_DIR", "")

	cfg, err := NewConfig()

	assert.NoError(t, err)
	assert.Empty(t, cfg.ColdDir)
}

func TestAColdDirectoryIsRead(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_PERSISTENT_PEERS", "abc@1.2.3.4:26656")
	cold := t.TempDir()
	setenv(t, "MANTLEMINT_COLD_DIR", cold)

	cfg, err := NewConfig()

	assert.NoError(t, err)
	assert.Equal(t, cold, cfg.ColdDir)
}

func TestAColdDirectoryThatIsTheWarmStoreIsRefusedNamingBoth(t *testing.T) {
	home := t.TempDir()
	link := filepath.Join(t.TempDir(), "same-home")
	assert.NoError(t, os.Symlink(home, link))

	for name, cold := range map[string]string{
		"the same path":        home,
		"a trailing separator": home + string(filepath.Separator),
		"a dot segment":        filepath.Join(home, "config", ".."),
		"a symlink":            link,
	} {
		t.Run(name, func(t *testing.T) {
			setMandatory(t, home)
			setenv(t, "BLOCK_SOURCE", "p2p")
			setenv(t, "P2P_PERSISTENT_PEERS", "abc@1.2.3.4:26656")
			setenv(t, "MANTLEMINT_COLD_DIR", cold)

			_, err := NewConfig()

			assert.Error(t, err)
			assert.Contains(t, err.Error(), "MANTLEMINT_COLD_DIR="+cold)
			assert.Contains(t, err.Error(), "MANTLEMINT_HOME="+home)
		})
	}
}

func TestAColdDirectoryWhoseStoreIsNotYetCreatedIsAccepted(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_PERSISTENT_PEERS", "abc@1.2.3.4:26656")
	setenv(t, "MANTLEMINT_COLD_DIR", filepath.Join(t.TempDir(), "not", "yet"))

	_, err := NewConfig()

	assert.NoError(t, err)
}

func TestAnInitialColdDictionaryIsRead(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_PERSISTENT_PEERS", "abc@1.2.3.4:26656")
	setenv(t, "MANTLEMINT_COLD_DIR", t.TempDir())
	setenv(t, "MANTLEMINT_COLD_INIT_DICT", "/lab/era1.dict")

	cfg, err := NewConfig()

	assert.NoError(t, err)
	assert.Equal(t, "/lab/era1.dict", cfg.ColdInitDict)
}

func TestAnInitialColdDictionaryWithoutAColdDirectoryIsRefusedNamingBoth(t *testing.T) {
	setMandatory(t, t.TempDir())
	setenv(t, "BLOCK_SOURCE", "p2p")
	setenv(t, "P2P_PERSISTENT_PEERS", "abc@1.2.3.4:26656")
	setenv(t, "MANTLEMINT_COLD_DIR", "")
	setenv(t, "MANTLEMINT_COLD_INIT_DICT", "/lab/era1.dict")

	_, err := NewConfig()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "MANTLEMINT_COLD_INIT_DICT=/lab/era1.dict")
	assert.Contains(t, err.Error(), "MANTLEMINT_COLD_DIR")
}

// setenv is t.Setenv (Go 1.17): it sets an environment variable for the rest
// of the test and restores the previous value afterwards. This era builds with
// Go 1.16.
func setenv(t *testing.T, key, value string) {
	t.Helper()
	prev, had := os.LookupEnv(key)
	if err := os.Setenv(key, value); err != nil {
		t.Fatalf("setenv %s: %v", key, err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, prev)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}
