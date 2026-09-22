package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tendermint/tendermint/crypto/ed25519"
	"github.com/tendermint/tendermint/state"
	tendermint "github.com/tendermint/tendermint/types"
	tmdb "github.com/tendermint/tm-db"
	blockFeeder "github.com/terra-money/mantlemint/block_feed"
	"github.com/terra-money/mantlemint/config"
	"github.com/terra-money/mantlemint/db/heleveldb"
	"github.com/terra-money/mantlemint/db/hld"
	"github.com/terra-money/mantlemint/db/safe_batch"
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

// validatorChain is the storage stack sync.go builds -- the heleveldb driver,
// the height-limited layer, and the safe batch on top -- with tendermint state
// written through it one block at a time, the way the sync loop writes it.
//
// Validator sets change twice: the updates decided in block 104 take effect at
// 106, and those decided in block 109 at 111. Every other height stores only a
// LastHeightChanged pointer, so LoadValidators takes its fallback path there.
type validatorChain struct {
	t         *testing.T
	driver    *heleveldb.Driver
	hldb      *hld.HeightLimitedDB
	batched   safe_batch.SafeBatchDBCloser
	store     state.Store
	chainData *flushedChainData
	sets      [3]*tendermint.ValidatorSet
}

const validatorChainInitialHeight = 100

func newValidatorChain(t *testing.T) *validatorChain {
	driver, err := heleveldb.NewLevelDBDriver(&heleveldb.DriverConfig{
		Name: "test",
		Dir:  t.TempDir(),
		Mode: heleveldb.DriverModeKeySuffixDesc,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = driver.Close() })

	hldb := hld.ApplyHeightLimitedDB(driver, &hld.HeightLimitedDBConfig{})
	batched := safe_batch.NewSafeBatchDB(hldb).(safe_batch.SafeBatchDBCloser)

	c := &validatorChain{
		t:         t,
		driver:    driver,
		hldb:      hldb,
		batched:   batched,
		store:     state.NewStore(batched),
		chainData: &flushedChainData{hldb: hldb},
	}
	for i := range c.sets {
		var validators []*tendermint.Validator
		for j := 0; j <= i+1; j++ {
			validators = append(validators, tendermint.NewValidator(ed25519.GenPrivKey().PubKey(), int64(10+j)))
		}
		c.sets[i] = tendermint.NewValidatorSet(validators)
	}

	return c
}

// setAt is the validator set that signs height.
func (c *validatorChain) setAt(height int64) *tendermint.ValidatorSet {
	switch {
	case height < 106:
		return c.sets[0]
	case height < 111:
		return c.sets[1]
	default:
		return c.sets[2]
	}
}

func (c *validatorChain) lastChangedAt(height int64) int64 {
	switch {
	case height < 106:
		return validatorChainInitialHeight
	case height < 111:
		return 106
	default:
		return 111
	}
}

// write saves state inside one batch at writeHeight and flushes it, exactly
// as the sync loop brackets Inject. It does not advance the flushed height.
func (c *validatorChain) write(writeHeight int64, st state.State) {
	c.hldb.SetWriteHeight(writeHeight)
	c.batched.Open()
	require.NoError(c.t, c.store.Save(st))
	rollback, err := c.batched.Flush()
	require.NoError(c.t, err)
	if rollback != nil {
		require.NoError(c.t, rollback.Close())
	}
	c.hldb.ClearWriteHeight()
}

// genesis writes the genesis state at the initial height, and leaves the
// flushed height where mantlemint reports it for a database that has applied
// no block: one below the initial height.
func (c *validatorChain) genesis() {
	c.write(validatorChainInitialHeight, state.State{
		InitialHeight:                    validatorChainInitialHeight,
		LastValidators:                   tendermint.NewValidatorSet(nil),
		Validators:                       c.setAt(validatorChainInitialHeight),
		NextValidators:                   c.setAt(validatorChainInitialHeight + 1),
		LastHeightValidatorsChanged:      validatorChainInitialHeight,
		ConsensusParams:                  *tendermint.DefaultConsensusParams(),
		LastHeightConsensusParamsChanged: validatorChainInitialHeight,
	})
	c.chainData.setLatest(validatorChainInitialHeight - 1)
}

// flush writes the state after block height, whose NextValidators sign
// height+2, without advancing the flushed height.
func (c *validatorChain) flush(height int64) {
	c.write(height, state.State{
		InitialHeight:                    validatorChainInitialHeight,
		LastBlockHeight:                  height,
		LastValidators:                   c.setAt(height),
		Validators:                       c.setAt(height + 1),
		NextValidators:                   c.setAt(height + 2),
		LastHeightValidatorsChanged:      c.lastChangedAt(height + 2),
		ConsensusParams:                  *tendermint.DefaultConsensusParams(),
		LastHeightConsensusParamsChanged: validatorChainInitialHeight,
	})
}

func (c *validatorChain) apply(height int64) {
	c.flush(height)
	c.chainData.setLatest(height)
}

// fenced is the read Validators used to make: a view branched at the flushed
// height.
func (c *validatorChain) fenced(height int64) (*tendermint.ValidatorSet, error) {
	view := c.hldb.BranchHeightLimitedDB(c.chainData.LatestHeight())

	return state.NewStore(view).LoadValidators(height)
}

// Reading at the tip is only a substitute for the fenced view if the two agree
// on every height the feed can be asked to verify. They are compared after
// every block, at every height up to the flushed one, across both validator
// set changes -- and the tip read issues no history read while doing it.
func TestValidatorsAtTheTipMatchTheFencedViewAtEveryFlushedHeight(t *testing.T) {
	c := newValidatorChain(t)
	c.genesis()

	for latest := int64(validatorChainInitialHeight); latest <= 115; latest++ {
		c.apply(latest)

		for height := int64(validatorChainInitialHeight); height <= latest; height++ {
			historyBefore, validatorBefore := c.driver.HistoryReads(), c.chainData.ValidatorReads()

			atTip, err := c.chainData.Validators(height)
			require.NoError(t, err, "tip read of height %d at latest %d", height, latest)

			assert.Equal(t, historyBefore, c.driver.HistoryReads(),
				"the tip read of height %d issued a history read", height)
			assert.Greater(t, c.chainData.ValidatorReads(), validatorBefore,
				"the tip read of height %d was not counted as a validator read", height)

			fenced, err := c.fenced(height)
			require.NoError(t, err, "fenced read of height %d at latest %d", height, latest)

			require.Equal(t, fenced, atTip, "height %d at latest %d", height, latest)
			require.Equal(t, c.setAt(height).Hash(), atTip.Hash(), "height %d signed by the wrong set", height)
		}
	}
}

// Between a block's flush and setLatest, the tip already holds the block's
// records and the fenced view does not. Both serve the height the lockstep
// gate allows next; the tip additionally serves the one after, which the gate
// never asks for until setLatest has run.
//
// The first window is the one right after genesis, where it is not merely a
// head start: genesis records are written at the initial height while the
// flushed height sits one below it, so the fenced view cannot serve the
// chain's first block at all.
func TestTheTipServesTheNextBlockBeforeTheFlushedHeightAdvances(t *testing.T) {
	c := newValidatorChain(t)
	c.genesis()

	first := int64(validatorChainInitialHeight)
	require.Equal(t, first-1, c.chainData.LatestHeight())

	atTip, err := c.chainData.Validators(first)
	require.NoError(t, err)
	assert.Equal(t, c.setAt(first).Hash(), atTip.Hash())

	_, err = c.fenced(first)
	assert.ErrorAs(t, err, &state.ErrNoValSetForHeight{},
		"the fenced view hides genesis, which is written above the flushed height")

	for height := first; height < 104; height++ {
		c.apply(height)
	}

	// Block 104 decides the change that takes effect at 106.
	c.flush(104)
	require.Equal(t, int64(103), c.chainData.LatestHeight())

	atTip, err = c.chainData.Validators(105)
	require.NoError(t, err)
	assert.Equal(t, c.setAt(105).Hash(), atTip.Hash())

	fenced, err := c.fenced(105)
	require.NoError(t, err, "105's record was written by block 103, which is flushed")
	assert.Equal(t, fenced, atTip)

	atTip, err = c.chainData.Validators(106)
	require.NoError(t, err)
	assert.Equal(t, c.sets[1].Hash(), atTip.Hash(), "the tip already holds block 104's change")

	_, err = c.fenced(106)
	assert.ErrorAs(t, err, &state.ErrNoValSetForHeight{},
		"the fenced view does not see block 104 until setLatest")

	c.chainData.setLatest(104)

	fenced, err = c.fenced(106)
	require.NoError(t, err)
	assert.Equal(t, fenced, atTip)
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

// The watermark names a block by the hash the archive indexes it under.
func TestTheWatermarkNamesABlockByItsBlockIDHash(t *testing.T) {
	block := &tendermint.Block{Header: tendermint.Header{ChainID: "columbus-5", Height: 4724001, ValidatorsHash: []byte("validators")}, LastCommit: &tendermint.Commit{}}
	own := block.Hash()
	require.NotEmpty(t, own)

	fromFeed := []byte("the hash the feed verified")
	assert.Equal(t, fromFeed, blockHash(&blockFeeder.BlockResult{Block: block, BlockID: &tendermint.BlockID{Hash: fromFeed}}))

	assert.Equal(t, []byte(own), blockHash(&blockFeeder.BlockResult{Block: block}), "no BlockID")
	assert.Equal(t, []byte(own), blockHash(&blockFeeder.BlockResult{Block: block, BlockID: &tendermint.BlockID{}}), "an empty BlockID")
}

// --- tier topology at startup -----------------------------------------------

// startupEnv sets the variables run() reads, for a home whose block feed is
// the RPC feed at feedURL. The genesis file does not exist: a start that got
// past the database would fail reading it, with a different message.
func startupEnv(t *testing.T, home, coldDir, feedURL string) {
	t.Helper()

	t.Setenv("GENESIS_PATH", filepath.Join(home, "genesis.json"))
	t.Setenv("MANTLEMINT_HOME", home)
	t.Setenv("CHAIN_ID", "columbus-5")
	t.Setenv("MANTLEMINT_DB", "mantlemint")
	t.Setenv("INDEXER_DB", "indexer")
	t.Setenv("DISABLE_SYNC", "false")
	t.Setenv("BLOCK_SOURCE", "rpc")
	t.Setenv("RPC_ENDPOINTS", feedURL)
	t.Setenv("WS_ENDPOINTS", strings.Replace(feedURL, "http://", "ws://", 1)+"/websocket")
	t.Setenv("MANTLEMINT_COLD_DIR", coldDir)

	configDir := filepath.Join(home, "config")
	require.NoError(t, os.MkdirAll(configDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "app.toml"), []byte(""), 0o600))
}

// runCapturingLog runs run() and returns its exit code and what it logged.
func runCapturingLog(t *testing.T) (int, string) {
	t.Helper()

	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	code := run()
	return code, buf.String()
}

// countingFeed stands in for every block source endpoint, and counts every
// request made of it, so a test can show that nothing was fetched.
func countingFeed(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	return srv, &hits
}

func createDatabase(t *testing.T, home, coldDir string) heleveldb.Topology {
	t.Helper()

	ldb, err := openDatabase(config.Config{Home: home, MantlemintDB: "mantlemint", ColdDir: coldDir})
	require.NoError(t, err)
	top, ok := ldb.Topology()
	require.True(t, ok)
	require.NoError(t, ldb.Close())

	return top
}

// Every refusal happens before the first block is fetched. run() opens the
// database right after reading its configuration, so it returns before the
// genesis document is read and before the block feed exists.
func TestATieredDatabaseStartedWithoutItsColdStoreIsRefusedBeforeTheBlockFeed(t *testing.T) {
	home, cold := t.TempDir(), t.TempDir()
	top := createDatabase(t, home, cold)
	require.Equal(t, heleveldb.LayoutTiered, top.Layout)

	feed, hits := countingFeed(t)
	startupEnv(t, home, "", feed.URL)

	code, logged := runCapturingLog(t)

	assert.Equal(t, exitError, code)
	assert.Contains(t, logged, heleveldb.ErrTopology.Error())
	assert.Contains(t, logged, "MANTLEMINT_COLD_DIR is not set")
	assert.Contains(t, logged, top.Identity.String())
	assert.NotContains(t, logged, "genesis", "the start got past the database")
	assert.Zero(t, hits.Load(), "the block feed was contacted")
}

func TestASingleStoreStartedWithAColdPathIsRefusedBeforeTheBlockFeed(t *testing.T) {
	home := t.TempDir()
	require.Equal(t, heleveldb.LayoutSingle, createDatabase(t, home, "").Layout)

	cold := filepath.Join(t.TempDir(), "cold")
	feed, hits := countingFeed(t)
	startupEnv(t, home, cold, feed.URL)

	code, logged := runCapturingLog(t)

	assert.Equal(t, exitError, code)
	assert.Contains(t, logged, heleveldb.ErrTopology.Error())
	assert.Contains(t, logged, "Unset MANTLEMINT_COLD_DIR")
	assert.NotContains(t, logged, "cannot read the genesis document", "the start got past the database")
	assert.Zero(t, hits.Load(), "the block feed was contacted")
	_, err := os.Stat(cold)
	assert.True(t, os.IsNotExist(err), "the refused start created the cold path")
}

func TestOpenDatabaseRecordsTheTopologyOfANewDatabase(t *testing.T) {
	home, cold := t.TempDir(), t.TempDir()
	created := createDatabase(t, home, cold)

	ldb, err := openDatabase(config.Config{Home: home, MantlemintDB: "mantlemint", ColdDir: cold})
	require.NoError(t, err)
	defer ldb.Close()
	reopened, ok := ldb.Topology()
	require.True(t, ok)
	assert.Equal(t, created, reopened)
	assert.True(t, ldb.Tiered())
}
