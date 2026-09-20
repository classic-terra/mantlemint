package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	tendermint "github.com/tendermint/tendermint/types"
	tmdb "github.com/tendermint/tm-db"
	blockFeeder "github.com/terra-money/mantlemint/block_feed"
	indexerheight "github.com/terra-money/mantlemint/indexer/height"
)

// The loop is exercised without a database, an app or a network: everything it
// touches beyond the feed is nil-guarded or supplied as a stub, which is the
// point of having lifted it out of main.

func newTestLoop(feed chan *blockFeeder.BlockResult, dead <-chan struct{}) syncLoop {
	return syncLoop{feed: feed, dead: dead}
}

func runLoopAsync(ctx context.Context, loop syncLoop) chan error {
	done := make(chan error, 1)
	go func() { done <- runSyncLoop(ctx, loop) }()

	return done
}

func awaitLoop(t *testing.T, done chan error) error {
	t.Helper()

	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the sync loop did not return")
		return nil
	}
}

func TestTheLoopStopsWhenTheContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := runLoopAsync(ctx, newTestLoop(make(chan *blockFeeder.BlockResult), nil))

	cancel()

	assert.NoError(t, awaitLoop(t, done), "a cancelled context is a clean shutdown, not a failure")
}

func TestTheLoopStopsImmediatelyOnAnAlreadyCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	assert.NoError(t, awaitLoop(t, runLoopAsync(ctx, newTestLoop(make(chan *blockFeeder.BlockResult), nil))))
}

// A feed that will never produce another block must end the process, not leave
// it idling while health checks report nothing worse than a catch-up.
func TestTheLoopReportsADeadFeedDistinguishably(t *testing.T) {
	dead := make(chan struct{})
	close(dead)

	err := awaitLoop(t, runLoopAsync(context.Background(), newTestLoop(make(chan *blockFeeder.BlockResult), dead)))

	assert.ErrorIs(t, err, errFeedDied)
}

func TestADeadFeedIsNoticedWhileWaitingForABlock(t *testing.T) {
	dead := make(chan struct{})
	done := runLoopAsync(context.Background(), newTestLoop(make(chan *blockFeeder.BlockResult), dead))

	// The loop is parked in the receive when the feed dies under it.
	time.Sleep(50 * time.Millisecond)
	close(dead)

	assert.ErrorIs(t, awaitLoop(t, done), errFeedDied)
}

// Both the RPC and websocket feeds push nil as a reconnect sentinel, and a
// closed channel yields nil as well. The loop used to dereference it.
func TestANilBlockDoesNotCrashTheLoop(t *testing.T) {
	feed := make(chan *blockFeeder.BlockResult)
	ctx, cancel := context.WithCancel(context.Background())
	done := runLoopAsync(ctx, newTestLoop(feed, nil))

	assert.NotPanics(t, func() {
		feed <- nil
		feed <- &blockFeeder.BlockResult{Block: nil}
	})

	cancel()
	assert.NoError(t, awaitLoop(t, done))
}

func TestAClosedFeedChannelDoesNotCrashTheLoop(t *testing.T) {
	feed := make(chan *blockFeeder.BlockResult)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	done := runLoopAsync(ctx, newTestLoop(feed, nil))

	assert.NotPanics(t, func() { close(feed) })

	// A closed channel yields nil forever; the loop must survive it and still
	// stop on the context rather than spinning on a nil dereference.
	time.Sleep(50 * time.Millisecond)
	cancel()
	assert.NoError(t, awaitLoop(t, done))
}

// --- feedDeath --------------------------------------------------------------

type undyingFeed struct{ blockFeeder.BlockFeed }

type dyingFeed struct {
	blockFeeder.BlockFeed
	dead chan struct{}
}

func (f dyingFeed) Dead() <-chan struct{} { return f.dead }

// A feed that cannot die is not made to pretend it can: the RPC and websocket
// feeds reconnect forever.
func TestFeedDeathIsNilForAFeedThatCannotDie(t *testing.T) {
	assert.Nil(t, feedDeath(undyingFeed{}))
}

func TestFeedDeathExposesTheChannelOfAFeedThatCan(t *testing.T) {
	dead := make(chan struct{})

	assert.NotNil(t, feedDeath(dyingFeed{dead: dead}))
}

// A nil death channel blocks forever in a select, which is exactly the
// behaviour a feed that cannot die should have.
func TestANilDeathChannelNeverFiresTheDeadBranch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := runLoopAsync(ctx, newTestLoop(make(chan *blockFeeder.BlockResult), feedDeath(undyingFeed{})))

	time.Sleep(50 * time.Millisecond)
	cancel()

	assert.NoError(t, awaitLoop(t, done))
}

// --- genesis ----------------------------------------------------------------

func TestGenesisIsReadOnceAndValidated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "genesis.json")
	assert.NoError(t, os.WriteFile(path, []byte(`{
		"genesis_time": "2021-09-30T12:00:00Z",
		"chain_id": "columbus-5",
		"initial_height": "4724001",
		"consensus_params": {
			"block": {"max_bytes": "1000000", "max_gas": "-1", "time_iota_ms": "1000"},
			"evidence": {"max_age_num_blocks": "100000", "max_age_duration": "172800000000000", "max_bytes": "50000"},
			"validator": {"pub_key_types": ["ed25519"]},
			"version": {}
		},
		"app_hash": ""
	}`), 0o600))

	genesis, err := getGenesisDoc(path)

	assert.NoError(t, err)
	if genesis == nil {
		t.Fatal("no genesis document was returned")
	}
	assert.Equal(t, "columbus-5", genesis.ChainID)
	// Genesis establishes the state *before* this height, so the first block to
	// fetch is 4724001 itself.
	assert.Equal(t, int64(4724001), genesis.InitialHeight)
}

func TestAMissingGenesisIsReportedRatherThanPanicking(t *testing.T) {
	_, err := getGenesisDoc(filepath.Join(t.TempDir(), "absent.json"))

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "absent.json")
}

func TestAMalformedGenesisIsReportedRatherThanPanicking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "genesis.json")
	assert.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))

	_, err := getGenesisDoc(path)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot parse")
}

// A genesis that parses but is not a valid document must fail here rather than
// at some later point inside InitChain.
func TestAnInvalidGenesisIsRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "genesis.json")
	assert.NoError(t, os.WriteFile(path, []byte(`{"chain_id": "", "app_hash": ""}`), 0o600))

	_, err := getGenesisDoc(path)

	assert.Error(t, err)
}

// --- flushedChainData -------------------------------------------------------

// The feed must never verify against a height that has not been written: the
// state store cannot serve validator sets beyond what has been flushed.
func TestTheFlushedViewOnlyAdvancesWhenToldTo(t *testing.T) {
	chainData := &flushedChainData{}

	assert.Equal(t, int64(0), chainData.LatestHeight())

	chainData.setLatest(4724001)
	assert.Equal(t, int64(4724001), chainData.LatestHeight())

	chainData.setLatest(4724002)
	assert.Equal(t, int64(4724002), chainData.LatestHeight())
}

// --- exit codes -------------------------------------------------------------

// An operator watching an unattended multi-week run has to tell the endings
// apart without reading the log.
func TestTheExitCodesAreDistinct(t *testing.T) {
	codes := map[int]string{
		exitOK:           "clean",
		exitError:        "error",
		exitInjectFailed: "inject",
		exitFeedDied:     "feed",
	}

	assert.Len(t, codes, 4, "two exit codes collide")
}

var _ = tendermint.GenesisDoc{}
var _ = errors.Is

// --- archive reconciliation -------------------------------------------------

func archiveAt(t *testing.T, height int64) tmdb.DB {
	t.Helper()

	db := tmdb.NewMemDB()
	batch := db.NewBatch()
	assert.NoError(t, indexerheight.IndexHeight(batch, &tendermint.Block{Header: tendermint.Header{Height: height}}, nil, nil))
	assert.NoError(t, batch.WriteSync())
	assert.NoError(t, batch.Close())

	return db
}

func TestAFreshDatabaseReconcilesWithNothingToCompare(t *testing.T) {
	assert.NoError(t, reconcileArchive(tmdb.NewMemDB(), 4724000))
}

func TestAnArchiveLevelWithTheStateReconciles(t *testing.T) {
	assert.NoError(t, reconcileArchive(archiveAt(t, 4724021), 4724021))
}

// The archive is written just before the state flush, so one height of
// difference is an interrupted block, not corruption.
func TestAnArchiveOneHeightAheadIsTheExpectedCrashWindow(t *testing.T) {
	assert.NoError(t, reconcileArchive(archiveAt(t, 4724022), 4724021))
}

func TestAnArchiveFurtherAheadThanOneBlockIsRefused(t *testing.T) {
	err := reconcileArchive(archiveAt(t, 4724030), 4724021)

	assert.Error(t, err)
	// Both numbers have to be in the message: they are what an operator acts on.
	assert.Contains(t, err.Error(), "4724030")
	assert.Contains(t, err.Error(), "4724021")
	assert.Contains(t, err.Error(), "9 blocks")
}

// Blocks applied without being archived leave a hole a later replay stops at.
func TestAnArchiveBehindTheStateIsRefused(t *testing.T) {
	err := reconcileArchive(archiveAt(t, 4724010), 4724021)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "4724010")
	assert.Contains(t, err.Error(), "4724021")
	assert.Contains(t, err.Error(), "11 block(s)")
}

func TestACorruptArchiveMarkerIsRefusedRatherThanIgnored(t *testing.T) {
	db := tmdb.NewMemDB()
	assert.NoError(t, db.Set([]byte("lastKnownHeight"), []byte("{not json")))

	err := reconcileArchive(db, 4724021)

	assert.Error(t, err)
}
