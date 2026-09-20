package p2p

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	tmjson "github.com/tendermint/tendermint/libs/json"
	"github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/types"
	block_feed "github.com/terra-money/mantlemint/block_feed"
)

// TestAgainstLivePeers is the only test here that touches the network. It
// exercises the whole feed -- node, transport, reactor pumps, pool, discovery
// and commit verification -- against the real Terra Classic archive nodes,
// fetching the chain's own first blocks.
//
// Everything else in this package runs against fakes, which proves the logic
// and nothing about whether a tendermint 0.34 binary can still peer with a
// network that now runs cometbft 0.38.
//
//	LIVE_PEERS=id@host:port,id@host:port \
//	LIVE_GENESIS=/path/to/columbus-5-genesis.json \
//	go test -run TestAgainstLivePeers -timeout 10m ./block_feed/p2p/
func TestAgainstLivePeers(t *testing.T) {
	peers := os.Getenv("LIVE_PEERS")
	if peers == "" {
		t.Skip("set LIVE_PEERS to run against the real network")
	}
	genesisPath := os.Getenv("LIVE_GENESIS")
	if genesisPath == "" {
		t.Skip("set LIVE_GENESIS to the columbus-5 genesis document")
	}

	genesis := loadGenesis(t, genesisPath)
	assert.Equal(t, "columbus-5", genesis.ChainID)

	// The validator set that signed the commit for the chain's first block is
	// the genesis set: MakeGenesisState installs it at InitialHeight, and
	// builds it from the genesis validators exactly like this.
	genesisValidators := make([]*types.Validator, len(genesis.Validators))
	for i, v := range genesis.Validators {
		genesisValidators[i] = types.NewValidator(v.PubKey, v.Power)
	}
	validators := types.NewValidatorSet(genesisValidators)
	startHeight := genesis.InitialHeight

	logger := log.NewFilter(log.NewTMLogger(log.NewSyncWriter(os.Stdout)), log.AllowError())

	reactor, err := NewReactor(ReactorConfig{StartHeight: startHeight, Logger: logger})
	assert.NoError(t, err)

	persistentPeers := strings.Split(peers, ",")
	node, err := NewNode(NodeConfig{
		ChainID:         genesis.ChainID,
		Home:            t.TempDir(),
		ListenAddress:   "tcp://0.0.0.0:26658",
		PersistentPeers: persistentPeers,
		Moniker:         "mantlemint-era-test",
		Logger:          logger,
	}, reactor)
	assert.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, node.Close()) })

	assert.NoError(t, node.Start())

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// The real chain-start check: do these peers actually retain height
	// 4,724,001, or have they pruned past it?
	assert.NoError(t, AwaitPeersThatCanServe(ctx, StartupConfig{
		Pool:                 reactor.Pool(),
		NextHeight:           startHeight,
		ChainID:              genesis.ChainID,
		BlockProtocolVersion: node.NodeInfo().ProtocolVersion.Block,
		PersistentPeers:      persistentPeers,
		AddrBookPath:         node.AddrBookPath(),
		DiscoveryWindow:      2 * time.Minute,
	}))

	survey := surveyPeers(reactor.Pool(), startHeight)
	fmt.Printf("\n=== live peers ===\n")
	fmt.Printf("connected:        %d\n", survey.peers)
	fmt.Printf("lowest base:      %d\n", survey.lowestBase)
	fmt.Printf("highest height:   %d\n", survey.highest)
	fmt.Printf("can serve %d: %d\n", startHeight, survey.verifying)

	// The feed verifies against a view that only ever holds the genesis set
	// here, which is correct for the first block and no further.
	source := &liveValidators{set: validators, latest: startHeight - 1}
	subscription, err := NewSubscription(SubscriptionConfig{
		ChainID:    genesis.ChainID,
		Source:     reactor,
		Validators: source,
	})
	assert.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, subscription.Close()) })

	blocks, err := subscription.Subscribe(0)
	assert.NoError(t, err)

	select {
	case result := <-blocks:
		assert.NotNil(t, result)
		assert.Equal(t, startHeight, result.Block.Height)
		assert.Equal(t, genesis.ChainID, result.Block.ChainID)

		// Fetched from a peer, its commit verified against the genesis
		// validator set, and the commit that proved it travelling with it.
		assert.NotNil(t, result.SeenCommit)
		assert.Equal(t, startHeight, result.SeenCommit.Height)

		fmt.Printf("\n=== verified block ===\n")
		fmt.Printf("height:           %d\n", result.Block.Height)
		fmt.Printf("txs:              %d\n", len(result.Block.Txs))
		fmt.Printf("seen commit:      height %d, %d signatures\n", result.SeenCommit.Height, len(result.SeenCommit.Signatures))
		fmt.Printf("verified against: %d genesis validators\n", validators.Size())

	case <-ctx.Done():
		t.Fatalf("no block was emitted within the window; stall reason: %v", subscription.StallReason())
	}
}

func loadGenesis(t *testing.T, path string) *types.GenesisDoc {
	t.Helper()

	blob, err := os.ReadFile(path)
	assert.NoError(t, err)

	genesis := &types.GenesisDoc{}
	assert.NoError(t, tmjson.Unmarshal(blob, genesis))
	assert.NoError(t, genesis.ValidateAndComplete())

	return genesis
}

// liveValidators is the flushed view, frozen at the genesis set. Real syncs
// read this out of the state store; here there is no state store, and only the
// first block is verified.
type liveValidators struct {
	set    *types.ValidatorSet
	latest int64
}

func (v *liveValidators) Validators(int64) (*types.ValidatorSet, error) { return v.set, nil }
func (v *liveValidators) LatestHeight() int64                           { return v.latest }

var _ ValidatorSource = (*liveValidators)(nil)
var _ block_feed.BlockFeed = (*Subscription)(nil)
