package p2p

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/tendermint/tendermint/libs/log"
)

func newDiscoveryPool(t *testing.T) *BlockPool {
	t.Helper()

	pool := NewBlockPool(1, make(chan BlockRequest, 10), make(chan PeerError, 10))
	pool.SetLogger(log.TestingLogger())

	return pool
}

func fastStartup(pool *BlockPool, next int64) StartupConfig {
	return StartupConfig{
		Pool:                 pool,
		NextHeight:           next,
		ChainID:              "columbus-5",
		BlockProtocolVersion: 11,
		DiscoveryWindow:      150 * time.Millisecond,
		PollInterval:         5 * time.Millisecond,
	}
}

// Genesis establishes the state *before* the initial height, so the chain's
// first block is a regular block that must be fetched. An archive that starts
// at 4724002 is silently unusable.
func TestStartHeightOnAFreshColumbus5DatabaseIsTheChainsFirstBlock(t *testing.T) {
	// mantlemint reports InitialHeight-1 when it has applied no block.
	assert.Equal(t, int64(4724001), StartHeight(4724000))
}

func TestStartHeightIsOnePastTheLastAppliedBlock(t *testing.T) {
	assert.Equal(t, int64(4724022), StartHeight(4724021))
	assert.Equal(t, int64(1), StartHeight(0))
}

func TestDiscoveryRejectsAnIncompleteConfig(t *testing.T) {
	err := AwaitPeersThatCanServe(context.Background(), StartupConfig{NextHeight: 1})
	assert.Error(t, err, "a missing pool must be rejected")

	err = AwaitPeersThatCanServe(context.Background(), StartupConfig{Pool: newDiscoveryPool(t), NextHeight: 0})
	assert.Error(t, err, "a non-positive next height must be rejected")
}

func TestDiscoverySucceedsAsSoonAsOnePeerCanServeTheHeight(t *testing.T) {
	pool := newDiscoveryPool(t)
	pool.SetPeerRange("archive-1", 4724001, 30483133)

	config := fastStartup(pool, 4724001)
	config.DiscoveryWindow = 10 * time.Second

	started := time.Now()
	assert.NoError(t, AwaitPeersThatCanServe(context.Background(), config))
	assert.Less(t, time.Since(started), 5*time.Second, "discovery waited instead of returning on the first qualifying peer")
}

// A shallow peer set is the expected failure for a genesis sync, because
// ordinary peers prune and only archive nodes do not.
func TestDiscoveryNamesTheLowestPeerBaseWhenEveryPeerHasPrunedPastUs(t *testing.T) {
	pool := newDiscoveryPool(t)
	pool.SetPeerRange("pruned-a", 30000000, 30483133)
	pool.SetPeerRange("pruned-b", 25623625, 30483133)

	err := AwaitPeersThatCanServe(context.Background(), fastStartup(pool, 4724001))

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "2 connected peer(s)")
	// The lowest base, not just any base: that is the number an operator acts on.
	assert.Contains(t, err.Error(), "25623625")
	assert.Contains(t, err.Error(), "archive peer")
	assert.Contains(t, err.Error(), "persistent peer")
}

func TestOneDeepEnoughPeerIsEnoughEvenAmongShallowOnes(t *testing.T) {
	pool := newDiscoveryPool(t)
	pool.SetPeerRange("pruned-a", 30000000, 30483133)
	pool.SetPeerRange("pruned-b", 25623625, 30483133)
	pool.SetPeerRange("archive-1", 4724001, 30483133)

	assert.NoError(t, AwaitPeersThatCanServe(context.Background(), fastStartup(pool, 4724001)))
}

// Verifying H needs H+1, because H's commit travels inside H+1. A peer whose
// tip is exactly the height we want cannot help yet.
func TestAPeerSittingExactlyAtTheHeightWeNeedIsNotEnough(t *testing.T) {
	pool := newDiscoveryPool(t)
	pool.SetPeerRange("peer-a", 1, 4724001)

	err := AwaitPeersThatCanServe(context.Background(), fastStartup(pool, 4724001))

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "requires height 4724002")
}

func TestZeroPeersNamesTheChainIdAndTheBlockProtocolVersion(t *testing.T) {
	err := AwaitPeersThatCanServe(context.Background(), fastStartup(newDiscoveryPool(t), 4724001))

	assert.Error(t, err)
	// These are the two values that silently prevent every handshake.
	assert.Contains(t, err.Error(), "columbus-5")
	assert.Contains(t, err.Error(), "block protocol version 11")
}

// Passing archive nodes as seeds is the mistake that looks exactly like an
// unreachable archive, so the zero-peer diagnosis says so.
func TestZeroPeersWithSeedsOnlyWarnsThatSeedsAreNotPinning(t *testing.T) {
	config := fastStartup(newDiscoveryPool(t), 4724001)
	config.Seeds = []string{"abc@1.2.3.4:26656"}

	err := AwaitPeersThatCanServe(context.Background(), config)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "abc@1.2.3.4:26656")
	assert.Contains(t, err.Error(), "address book is empty")
}

func TestZeroPeersWithPersistentPeersNamesThem(t *testing.T) {
	config := fastStartup(newDiscoveryPool(t), 4724001)
	config.PersistentPeers = []string{"archive@169.155.169.234:26656"}

	err := AwaitPeersThatCanServe(context.Background(), config)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "persistent peer(s) are reachable")
	assert.Contains(t, err.Error(), "archive@169.155.169.234:26656")
}

func TestZeroPeersWithNoConfigurationNamesTheAddressBook(t *testing.T) {
	config := fastStartup(newDiscoveryPool(t), 4724001)
	config.AddrBookPath = "/data/config/addrbook.json"

	err := AwaitPeersThatCanServe(context.Background(), config)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "/data/config/addrbook.json")
}

func TestDiscoveryStopsWhenTheContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	config := fastStartup(newDiscoveryPool(t), 4724001)
	config.DiscoveryWindow = time.Hour

	err := AwaitPeersThatCanServe(ctx, config)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "interrupted")
}

// --- surveyPeers ------------------------------------------------------------

func TestSurveyDistinguishesRetainingFromVerifyingPeers(t *testing.T) {
	pool := newDiscoveryPool(t)
	// Holds the height but sits exactly on it: retains, cannot verify.
	pool.SetPeerRange("at-tip", 1, 100)
	// Holds the height and the one above: can verify.
	pool.SetPeerRange("ahead", 1, 200)
	// Pruned past it: neither.
	pool.SetPeerRange("pruned", 150, 200)

	survey := surveyPeers(pool, 100)

	assert.Equal(t, 3, survey.peers)
	assert.Equal(t, 2, survey.retaining)
	assert.Equal(t, 1, survey.verifying)
	assert.Equal(t, int64(1), survey.lowestBase)
	assert.Equal(t, int64(200), survey.highest)
}

// One peer advertising an implausible height must not be able to decide on its
// own that this node is behind: status responses are never validated.
func TestSurveyConsensusHeightIgnoresALoneClaim(t *testing.T) {
	pool := newDiscoveryPool(t)
	pool.SetPeerRange("honest-a", 1, 30483133)
	pool.SetPeerRange("honest-b", 1, 30483133)
	pool.SetPeerRange("liar", 1, 99999999)

	survey := surveyPeers(pool, 100)

	assert.Equal(t, int64(99999999), survey.highest)
	assert.Equal(t, int64(30483133), survey.consensusHeight)
}

func TestSurveyOfASinglePeerTrustsItForWantOfAnyoneElse(t *testing.T) {
	pool := newDiscoveryPool(t)
	pool.SetPeerRange("only-peer", 1, 500)

	survey := surveyPeers(pool, 100)

	assert.Equal(t, int64(500), survey.consensusHeight)
}

func TestSurveyOfAnEmptyPoolReportsNothing(t *testing.T) {
	survey := surveyPeers(newDiscoveryPool(t), 100)

	assert.Equal(t, 0, survey.peers)
	assert.Equal(t, int64(0), survey.lowestBase)
	assert.Equal(t, int64(0), survey.consensusHeight)
}
