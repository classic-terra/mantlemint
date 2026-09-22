package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/terra-money/mantlemint/lib/compat"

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
	"github.com/terra-money/mantlemint/indexer"
	indexerheight "github.com/terra-money/mantlemint/indexer/height"
	"github.com/terra-money/mantlemint/mantlemint"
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
		exitStorageFault: "storage",
		goRuntimeCrash:   "crash",
	}

	assert.Len(t, codes, 6, "two exit codes collide, or one collides with the status Go's runtime crashes with")
}

// goRuntimeCrash is the status Go's runtime exits with on an unrecovered
// panic or a fatal runtime error. exitInjectFailed used to be this value, so a
// panic in the storage code told the operator to swap binaries.
const goRuntimeCrash = 2

func TestNeitherFailureCodeIsTheStatusGoCrashesWith(t *testing.T) {
	assert.NotEqual(t, goRuntimeCrash, exitInjectFailed)
	assert.NotEqual(t, goRuntimeCrash, exitStorageFault)
}

// The exit code follows the step that failed. Only Inject means the block
// would not apply; every write to a store, and every error that does not say
// where it came from, is a storage fault.
func TestTheExitCodeFollowsTheFailingStep(t *testing.T) {
	cause := errors.New("cause")
	for step, want := range map[syncStep]int{
		stepVerify:   exitStorageFault,
		stepInject:   exitInjectFailed,
		stepRollback: exitStorageFault,
		stepIndex:    exitStorageFault,
		stepFlush:    exitStorageFault,
	} {
		assert.Equal(t, want, syncExitCode(&blockError{step: step, height: 7, err: cause}), step.String())
	}

	assert.Equal(t, exitOK, syncExitCode(nil))
	assert.Equal(t, exitFeedDied, syncExitCode(errFeedDied))
	assert.Equal(t, exitStorageFault, syncExitCode(heleveldb.ErrHistoryRead), "a typed storage error outside a step")
	assert.Equal(t, exitStorageFault, syncExitCode(cause), "an error that names no step")
	assert.Equal(t, exitInjectFailed, syncExitCode(fmt.Errorf("wrapped: %w", &blockError{step: stepInject, err: cause})))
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

	assert.ErrorIs(t, err, errReconcile)
	// Both numbers have to be in the message: they are what an operator acts on.
	assert.Contains(t, err.Error(), "4724030")
	assert.Contains(t, err.Error(), "4724021")
	assert.Contains(t, err.Error(), "9 blocks")
}

// Blocks applied without being archived leave a hole a later replay stops at.
func TestAnArchiveBehindTheStateIsRefused(t *testing.T) {
	err := reconcileArchive(archiveAt(t, 4724010), 4724021)

	assert.ErrorIs(t, err, errReconcile)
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

	setenv(t, "GENESIS_PATH", filepath.Join(home, "genesis.json"))
	setenv(t, "MANTLEMINT_HOME", home)
	setenv(t, "CHAIN_ID", "columbus-5")
	setenv(t, "MANTLEMINT_DB", "mantlemint")
	setenv(t, "INDEXER_DB", "indexer")
	setenv(t, "DISABLE_SYNC", "false")
	setenv(t, "BLOCK_SOURCE", "rpc")
	setenv(t, "RPC_ENDPOINTS", feedURL)
	setenv(t, "WS_ENDPOINTS", strings.Replace(feedURL, "http://", "ws://", 1)+"/websocket")
	setenv(t, "MANTLEMINT_COLD_DIR", coldDir)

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
func countingFeed(t *testing.T) (*httptest.Server, *compat.Int64) {
	t.Helper()

	var hits compat.Int64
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

// --- three-height reconciliation --------------------------------------------

const (
	testInitialHeight = int64(4_724_001)
	testState         = int64(5_000_000)
)

var otherBinary = heleveldb.BinaryIdentity{Version: "v-other", Commit: "0ther"}

func testHash(height int64) []byte {
	return []byte(fmt.Sprintf("hash-of-block-%d", height))
}

func blockMark(height int64, binary heleveldb.BinaryIdentity) heleveldb.Watermark {
	return heleveldb.Watermark{Kind: heleveldb.WatermarkBlock, Height: height, BlockHash: testHash(height), Binary: binary}
}

func genesisMark(binary heleveldb.BinaryIdentity) heleveldb.Watermark {
	return heleveldb.Watermark{Kind: heleveldb.WatermarkGenesis, Height: testInitialHeight, Binary: binary}
}

func rolledBackMark(height int64, binary heleveldb.BinaryIdentity) heleveldb.Watermark {
	return heleveldb.Watermark{Kind: heleveldb.WatermarkRolledBack, Height: height, Binary: binary}
}

func heightsOf(archive *int64, w *heleveldb.Watermark, state int64) storeHeights {
	h := storeHeights{state: state}
	if archive != nil {
		h.archive, h.archived = *archive, true
	}
	if w != nil {
		h.watermark, h.found = *w, true
	}
	return h
}

func at(h int64) *int64 { return &h }

func mark(w heleveldb.Watermark) *heleveldb.Watermark { return &w }

// Every row of the table, and a few ways of landing in each refusal. Every
// refusal names all three heights.
func TestReconciliationFollowsTheTable(t *testing.T) {
	S := testState
	me := thisBinary()
	genesisState := testInitialHeight - 1

	for _, row := range []struct {
		name    string
		heights storeHeights
		expect  *expectedBlock // nil: resume with nothing to check
		refuse  string         // non-empty: refused, with this in the message
	}{
		{name: "empty archive, cold at the state", heights: heightsOf(nil, mark(blockMark(S, me)), S)},
		{name: "empty archive, cold after a rollback at the state", heights: heightsOf(nil, mark(rolledBackMark(S, me)), S)},
		{name: "empty archive, genesis marker, no block committed", heights: heightsOf(nil, mark(genesisMark(me)), genesisState)},
		{name: "empty archive, cold one block ahead", heights: heightsOf(nil, mark(blockMark(S+1, me)), S), expect: &expectedBlock{height: S + 1, hash: testHash(S + 1)}},
		{name: "empty archive, cold behind", heights: heightsOf(nil, mark(blockMark(S-1, me)), S), refuse: "have state and no history"},
		{name: "empty archive, cold two ahead", heights: heightsOf(nil, mark(blockMark(S+2, me)), S), refuse: "2 heights ahead of the state"},

		{name: "all three level", heights: heightsOf(at(S), mark(blockMark(S, me)), S)},
		{name: "all three level after a rollback", heights: heightsOf(at(S), mark(rolledBackMark(S, me)), S)},
		{name: "archive one ahead", heights: heightsOf(at(S+1), mark(blockMark(S, me)), S)},
		{name: "archive one ahead after an era boundary's rollback", heights: heightsOf(at(S+1), mark(rolledBackMark(S, me)), S)},

		{name: "archive and cold one ahead, same binary", heights: heightsOf(at(S+1), mark(blockMark(S+1, me)), S), expect: &expectedBlock{height: S + 1, hash: testHash(S + 1)}},
		{name: "archive and cold one ahead, another binary", heights: heightsOf(at(S+1), mark(blockMark(S+1, otherBinary)), S), refuse: "Restart with version \"v-other\" commit \"0ther\""},
		{name: "archive and cold one ahead, rolled-back watermark", heights: heightsOf(at(S+1), mark(rolledBackMark(S+1, me)), S), refuse: "written by a rollback"},
		{name: "first block interrupted, genesis marker", heights: heightsOf(at(testInitialHeight), mark(genesisMark(me)), genesisState)},
		{name: "genesis marker from another binary", heights: heightsOf(nil, mark(genesisMark(otherBinary)), genesisState), refuse: "genesis state written by version \"v-other\""},
		{name: "genesis marker at another initial height", heights: heightsOf(nil, mark(heleveldb.Watermark{Kind: heleveldb.WatermarkGenesis, Height: S + 1, Binary: me}), S), refuse: "initial height is 4724001"},

		{name: "cold behind the state", heights: heightsOf(at(S), mark(blockMark(S-1, me)), S), refuse: "heights 5000000 to 5000000 have state and no history"},
		{name: "cold far behind the state", heights: heightsOf(at(S+1), mark(blockMark(S-10, me)), S), refuse: "heights 4999991 to 5000000"},
		{name: "cold ahead of the archive", heights: heightsOf(at(S), mark(blockMark(S+1, me)), S), refuse: "write order was inverted"},
		{name: "cold two ahead of the archive", heights: heightsOf(at(S+1), mark(blockMark(S+2, me)), S), refuse: "write order was inverted"},
		{name: "archive two ahead", heights: heightsOf(at(S+2), mark(blockMark(S, me)), S), refuse: "2 heights ahead of the state"},
		{name: "archive behind", heights: heightsOf(at(S-3), mark(blockMark(S, me)), S), refuse: "3 block(s) were applied to the state without being archived"},
		{name: "no watermark", heights: heightsOf(at(S), nil, S), refuse: "MANTLEMINT_COLD_DIR"},
		{name: "no watermark, empty archive", heights: heightsOf(nil, nil, S), refuse: "has lost its watermark"},
	} {
		t.Run(row.name, func(t *testing.T) {
			expect, err := reconcileHeights(row.heights, testInitialHeight, me)

			if row.refuse != "" {
				require.Error(t, err)
				assert.ErrorIs(t, err, errReconcile)
				assert.Nil(t, expect)
				assert.Contains(t, err.Error(), row.refuse)
				assert.Contains(t, err.Error(), row.heights.String(), "the refusal does not name all three heights")
				return
			}

			require.NoError(t, err)
			if row.expect == nil {
				assert.Nil(t, expect)
				return
			}
			require.NotNil(t, expect)
			assert.Equal(t, row.expect.height, expect.height)
			assert.Equal(t, row.expect.hash, expect.hash)
		})
	}
}

// The heights the refusals quote are the three an operator acts on, with the
// kind of watermark, and an empty archive or a missing watermark said in words.
func TestTheHeightsAreNamedInWords(t *testing.T) {
	assert.Equal(t, "block archive at height 11, cold store at height 11 (block watermark), state at height 10",
		heightsOf(at(11), mark(blockMark(11, thisBinary())), 10).String())
	assert.Equal(t, "block archive empty, cold store has no watermark, state at height 10",
		heightsOf(nil, nil, 10).String())
}

// A database in one store is reconciled exactly as before, by the archive and
// the state alone, whatever else is passed.
func TestOneStoreIsReconciledByTheArchiveAndTheStateAlone(t *testing.T) {
	single := fakeWatermarks{tiered: false, found: true, w: blockMark(10, otherBinary)}

	expect, err := reconcileStorage(archiveAt(t, 4724022), 4724021, single, testInitialHeight, thisBinary())
	assert.NoError(t, err)
	assert.Nil(t, expect)

	_, err = reconcileStorage(archiveAt(t, 4724030), 4724021, single, testInitialHeight, thisBinary())
	assert.ErrorIs(t, err, errReconcile)
	assert.Contains(t, err.Error(), "9 blocks")

	_, err = reconcileStorage(tmdb.NewMemDB(), 4724021, nil, testInitialHeight, thisBinary())
	assert.NoError(t, err)
}

func TestAWatermarkThatCannotBeReadIsARefusal(t *testing.T) {
	broken := fakeWatermarks{tiered: true, err: heleveldb.ErrUnknownWatermark}

	_, err := reconcileStorage(archiveAt(t, 11), 10, broken, testInitialHeight, thisBinary())

	assert.ErrorIs(t, err, errReconcile)
	assert.Contains(t, err.Error(), heleveldb.ErrUnknownWatermark.Error())
	assert.Contains(t, err.Error(), "block archive at height 11")
	assert.Contains(t, err.Error(), "state at height 10")
}

type fakeWatermarks struct {
	tiered bool
	w      heleveldb.Watermark
	found  bool
	err    error
}

func (f fakeWatermarks) Tiered() bool { return f.tiered }
func (f fakeWatermarks) Watermark() (heleveldb.Watermark, bool, error) {
	return f.w, f.found, f.err
}

// --- the block loop over real stores ----------------------------------------

// stubMantlemint executes a block by writing a few keys through the safe
// batch, the way mantlemint's Inject fills the batch the loop flushes.
type stubMantlemint struct {
	mantlemint.Mantlemint
	batched tmdb.DB
	injects int

	// inject replaces the default execution when set.
	inject func(block *tendermint.Block) error
}

func (m *stubMantlemint) Inject(block *tendermint.Block) error {
	m.injects++
	if m.inject != nil {
		return m.inject(block)
	}
	return m.write(block.Height)
}

func (m *stubMantlemint) write(height int64) error {
	if err := m.batched.Set([]byte("counter"), []byte(fmt.Sprint(height))); err != nil {
		return err
	}
	return m.batched.Set([]byte(fmt.Sprintf("key-%d", height)), []byte("v"))
}

func (m *stubMantlemint) GetCurrentEventCollector() *mantlemint.EventCollector { return nil }

// loopHarness is the storage stack run() builds -- the database opened by
// openDatabase, the height-limited layer, the safe batch -- with an indexer
// holding the height marker and a stub in place of mantlemint.
type loopHarness struct {
	t       *testing.T
	home    string
	cold    string
	driver  *heleveldb.Driver
	hldb    *hld.HeightLimitedDB
	batched safe_batch.SafeBatchDBCloser
	indexer *indexer.Indexer
	mm      *stubMantlemint
	loop    syncLoop
	st      *loopState
}

func newLoopHarness(t *testing.T, tiered bool) *loopHarness {
	t.Helper()

	h := &loopHarness{t: t, home: t.TempDir()}
	if tiered {
		h.cold = t.TempDir()
	}
	driver, err := openDatabase(config.Config{Home: h.home, MantlemintDB: "mantlemint", ColdDir: h.cold})
	require.NoError(t, err)
	require.Equal(t, tiered, driver.Tiered())
	t.Cleanup(func() { _ = driver.Close() })
	h.driver = driver

	h.hldb = hld.ApplyHeightLimitedDB(driver, &hld.HeightLimitedDBConfig{})
	h.batched = safe_batch.NewSafeBatchDB(h.hldb).(safe_batch.SafeBatchDBCloser)

	h.indexer, err = indexer.NewIndexer("indexer", t.TempDir())
	require.NoError(t, err)
	h.indexer.RegisterIndexerService("height", indexerheight.IndexHeight)

	h.mm = &stubMantlemint{batched: h.batched}
	h.loop = syncLoop{
		hldb:          h.hldb,
		batchedOrigin: h.batched,
		flushes:       driver,
		mm:            h.mm,
		indexer:       h.indexer,
		chainData:     &flushedChainData{hldb: h.hldb},
	}
	h.st = &loopState{}

	return h
}

// genesis is the startup genesis flush, as run() brackets it.
func (h *loopHarness) genesis() {
	h.t.Helper()
	h.hldb.SetWriteHeight(testInitialHeight)
	h.driver.SetFlushIdentity(testInitialHeight, nil, true)
	h.batched.Open()
	require.NoError(h.t, h.batched.Set([]byte("counter"), []byte("genesis")))
	require.NoError(h.t, h.batched.Set([]byte("params"), []byte("genesis")))
	rollback, err := h.batched.Flush()
	require.NoError(h.t, err)
	if rollback != nil {
		require.NoError(h.t, rollback.Close())
	}
	h.hldb.ClearWriteHeight()
}

func blockAt(height int64, hash []byte) *blockFeeder.BlockResult {
	return &blockFeeder.BlockResult{
		Block:   &tendermint.Block{Header: tendermint.Header{ChainID: "columbus-5", Height: height}},
		BlockID: &tendermint.BlockID{Hash: hash},
	}
}

func (h *loopHarness) apply(height int64) error {
	return applyBlock(h.loop, blockAt(height, testHash(height)), h.st)
}

func (h *loopHarness) applyAll(from, to int64) {
	h.t.Helper()
	for height := from; height <= to; height++ {
		require.NoError(h.t, h.apply(height), "block %d", height)
	}
}

func (h *loopHarness) watermark() heleveldb.Watermark {
	h.t.Helper()
	w, found, err := h.driver.Watermark()
	require.NoError(h.t, err)
	require.True(h.t, found, "no watermark")
	return w
}

func (h *loopHarness) archive() int64 {
	h.t.Helper()
	height, indexed, err := indexerheight.LoadLastKnownHeight(h.indexer.DB())
	require.NoError(h.t, err)
	require.True(h.t, indexed, "nothing archived")
	return height
}

func (h *loopHarness) counter() string {
	h.t.Helper()
	v, err := h.driver.Get(0, []byte("counter"))
	require.NoError(h.t, err)
	return string(v)
}

// closeStoresDuringInject makes the next Inject fill the batch and then lose
// both stores, the way a store that fails mid-block does, so the write that
// follows fails for real.
func (h *loopHarness) closeStoresDuringInject(fail error) {
	h.mm.inject = func(block *tendermint.Block) error {
		if err := h.mm.write(block.Height); err != nil {
			return err
		}
		require.NoError(h.t, h.driver.Close())
		return fail
	}
}

// Row five's second half. Startup found the cold store one block ahead with
// history for a block whose state never committed; the block the feed then
// delivers at that height is a different one. It is refused before anything
// is written for it, and the loop exits as a storage fault.
func TestADifferentBlockAtTheHeightTheColdStoreHoldsIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()
	h.applyAll(testInitialHeight, testInitialHeight+2)
	next := testInitialHeight + 3

	expect, err := reconcileHeights(
		heightsOf(at(next), mark(blockMark(next, thisBinary())), next-1), testInitialHeight, thisBinary())
	require.NoError(t, err)
	require.NotNil(t, expect)

	injectsBefore, watermarkBefore := h.mm.injects, h.watermark()
	forged := []byte("a different block at the same height")

	feed := make(chan *blockFeeder.BlockResult, 1)
	feed <- blockAt(next, forged)
	h.loop.feed = feed
	h.loop.expect = expect
	syncErr := awaitLoop(t, runLoopAsync(context.Background(), h.loop))

	require.Error(t, syncErr)
	assert.Equal(t, exitStorageFault, syncExitCode(syncErr))
	assert.ErrorIs(t, syncErr, errReconcile)
	for _, want := range []string{
		fmt.Sprintf("block %d has hash %X", next, forged),
		fmt.Sprintf("with hash %X", testHash(next)),
		fmt.Sprintf("Nothing was written for block %d", next),
		expect.heights.String(),
	} {
		assert.Contains(t, syncErr.Error(), want)
	}

	assert.Equal(t, injectsBefore, h.mm.injects, "the refused block was executed")
	assert.Equal(t, watermarkBefore, h.watermark(), "the refused block moved the cold store")
	assert.Equal(t, next-1, h.archive(), "the refused block was archived")
	assert.Equal(t, fmt.Sprint(next-1), h.counter(), "the refused block moved the state")
}

// The block the cold store holds applies, and clears the check: later blocks
// are not compared with it.
func TestTheBlockTheColdStoreHoldsAppliesAndClearsTheCheck(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()
	h.applyAll(testInitialHeight, testInitialHeight+2)
	next := testInitialHeight + 3

	h.st.expect = &expectedBlock{height: next, hash: testHash(next)}
	require.NoError(t, h.apply(next))
	assert.Nil(t, h.st.expect)
	assert.Equal(t, blockMark(next, thisBinary()), h.watermark())

	require.NoError(t, h.apply(next+1))
}

func TestABlockAtAnotherHeightThanTheOneTheColdStoreHoldsIsRefused(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()
	h.applyAll(testInitialHeight, testInitialHeight+2)

	h.st.expect = &expectedBlock{height: testInitialHeight + 3, hash: testHash(testInitialHeight + 3)}
	err := h.apply(testInitialHeight + 4)

	require.Error(t, err)
	assert.Equal(t, exitStorageFault, syncExitCode(err))
	assert.Contains(t, err.Error(), "the block source delivered 4724005")
	assert.Equal(t, 3, h.mm.injects, "the refused block was executed")
}

// A database where no block has committed restarts: mm.Init writes genesis
// again, the genesis marker stays, and reconciliation takes the first row with
// the block check waived.
func TestADatabaseWhereNoBlockCommittedResumesWithItsGenesisMarkerIntact(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()
	marker := genesisMark(thisBinary())
	require.Equal(t, marker, h.watermark())
	require.NoError(t, h.driver.Close())

	// The restart, as run() makes it.
	reopened, err := openDatabase(config.Config{Home: h.home, MantlemintDB: "mantlemint", ColdDir: h.cold})
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	h.driver = reopened
	h.hldb = hld.ApplyHeightLimitedDB(reopened, &hld.HeightLimitedDBConfig{})
	h.batched = safe_batch.NewSafeBatchDB(h.hldb).(safe_batch.SafeBatchDBCloser)

	stateHeight := testInitialHeight - 1
	require.NoError(t, refuseGenesisFromAnotherBinary(h.indexer.DB(), stateHeight, testInitialHeight, reopened, thisBinary()))
	h.genesis()
	assert.Equal(t, marker, h.watermark(), "re-running genesis replaced the marker")

	expect, err := reconcileStorage(h.indexer.DB(), stateHeight, reopened, testInitialHeight, thisBinary())
	require.NoError(t, err)
	assert.Nil(t, expect, "the block check is waived for the genesis marker")
}

// Genesis written by another binary is refused before the genesis flush
// rewrites it, because by then both genesis sets would be mixed into the state.
func TestGenesisWrittenByAnotherBinaryIsRefusedBeforeTheGenesisFlush(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()

	err := refuseGenesisFromAnotherBinary(h.indexer.DB(), testInitialHeight-1, testInitialHeight, h.driver, otherBinary)

	require.Error(t, err)
	assert.ErrorIs(t, err, errReconcile)
	assert.Contains(t, err.Error(), "block archive empty, cold store at height 4724001 (genesis watermark), state at height 4724000")
	assert.Contains(t, err.Error(), describeBinary(thisBinary()))
	assert.Contains(t, err.Error(), describeBinary(otherBinary))

	// Once a block has committed the check has nothing to say: the genesis
	// flush writes nothing on such a database.
	h.applyAll(testInitialHeight, testInitialHeight)
	assert.NoError(t, refuseGenesisFromAnotherBinary(h.indexer.DB(), testInitialHeight, testInitialHeight, h.driver, otherBinary))
}

// reopen closes the stores and opens them again the way a restarted process
// does. between, if set, runs while they are closed.
func (h *loopHarness) reopen(between func()) {
	h.t.Helper()
	require.NoError(h.t, h.driver.Close())
	if between != nil {
		between()
	}
	driver, err := openDatabase(config.Config{Home: h.home, MantlemintDB: "mantlemint", ColdDir: h.cold})
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = driver.Close() })
	h.driver = driver
	h.hldb = hld.ApplyHeightLimitedDB(driver, &hld.HeightLimitedDBConfig{})
	h.batched = safe_batch.NewSafeBatchDB(h.hldb).(safe_batch.SafeBatchDBCloser)
	h.mm.batched = h.batched
	h.loop.hldb, h.loop.batchedOrigin, h.loop.flushes = h.hldb, h.batched, driver
	h.loop.chainData = &flushedChainData{hldb: h.hldb}
}

// startWith is run()'s startup on a database where no block has committed, up
// to reconciliation: the pre-flush binary check, then the genesis flush. The
// driver writes as this binary whatever binary is named, so another binary's
// genesis is told apart by a record only it writes.
func (h *loopHarness) startWith(binary heleveldb.BinaryIdentity) error {
	h.t.Helper()
	if err := refuseGenesisFromAnotherBinary(h.indexer.DB(), testInitialHeight-1, testInitialHeight, h.driver, binary); err != nil {
		return err
	}
	h.genesis()
	if binary != thisBinary() {
		h.hldb.SetWriteHeight(testInitialHeight)
		h.driver.SetFlushIdentity(testInitialHeight, nil, true)
		h.batched.Open()
		require.NoError(h.t, h.batched.Set([]byte("only-in-"+binary.Version+"-genesis"), []byte("x")))
		rollback, err := h.batched.Flush()
		require.NoError(h.t, err)
		if rollback != nil {
			require.NoError(h.t, rollback.Close())
		}
		h.hldb.ClearWriteHeight()
	}
	return nil
}

// stores is every record in the cold store, raw -- the watermark and every
// history record, [2]@initial_height among them -- and the current values the
// genesis flush writes to the warm store.
func (h *loopHarness) stores() map[string]string {
	h.t.Helper()
	all := map[string]string{}
	it, err := h.driver.HistoryStore().Iterator(nil, nil)
	require.NoError(h.t, err)
	defer it.Close()
	for ; it.Valid(); it.Next() {
		all[fmt.Sprintf("cold %X", it.Key())] = fmt.Sprintf("%X", it.Value())
	}
	require.NoError(h.t, it.Error())
	for _, key := range []string{"counter", "params", "only-in-" + otherBinary.Version + "-genesis"} {
		v, err := h.driver.Get(0, []byte(key))
		require.NoError(h.t, err)
		all["warm "+key] = string(v)
	}
	return all
}

func copyDir(t *testing.T, from, to string) {
	t.Helper()
	require.NoError(t, os.RemoveAll(to))
	require.NoError(t, filepath.WalkDir(from, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), data, 0o644)
	}))
}

// firstBlockColdHalfOnly leaves the database the chain's first block leaves
// when the process dies between its cold and its warm half: the archive and
// the cold store at initial_height, the state still at genesis.
func firstBlockColdHalfOnly(t *testing.T) *loopHarness {
	h := newLoopHarness(t, true)
	h.genesis()
	warm := filepath.Join(h.home, "mantlemint.db")
	saved := filepath.Join(t.TempDir(), "warm-at-genesis")
	h.reopen(func() { copyDir(t, warm, saved) })
	h.applyAll(testInitialHeight, testInitialHeight)
	h.reopen(func() { copyDir(t, saved, warm) })

	require.Equal(t, blockMark(testInitialHeight, thisBinary()), h.watermark())
	require.Equal(t, "genesis", h.counter())
	require.Equal(t, testInitialHeight, h.archive())
	return h
}

// Review finding #2, first state. The chain's first block's cold half
// committed and its warm half did not, so no block has committed and genesis
// is written again on the next start. Another binary is refused before it
// writes its genesis, not afterwards by reconcileHeights.
func TestAnotherBinaryAfterTheFirstBlocksColdHalfIsRefusedBeforeTheGenesisFlush(t *testing.T) {
	h := firstBlockColdHalfOnly(t)
	before := h.stores()

	err := h.startWith(otherBinary)

	require.Error(t, err)
	assert.ErrorIs(t, err, errReconcile)
	assert.Equal(t, exitStorageFault, syncExitCode(err))
	for _, want := range []string{
		"block archive at height 4724001, cold store at height 4724001 (block watermark), state at height 4724000",
		"genesis state written by " + describeBinary(thisBinary()),
		"This binary is " + describeBinary(otherBinary),
		"Restart with " + describeBinary(thisBinary()),
		"only genesis is lost",
	} {
		assert.Contains(t, err.Error(), want)
	}
	assert.Equal(t, before, h.stores(), "the refused binary wrote to the stores")
}

func TestTheSameBinaryAfterTheFirstBlocksColdHalfResumes(t *testing.T) {
	h := firstBlockColdHalfOnly(t)

	require.NoError(t, h.startWith(thisBinary()))
	expect, err := reconcileStorage(h.indexer.DB(), testInitialHeight-1, h.driver, testInitialHeight, thisBinary())
	require.NoError(t, err)
	require.NotNil(t, expect)
	assert.Equal(t, testInitialHeight, expect.height)
	assert.Equal(t, blockMark(testInitialHeight, thisBinary()), h.watermark())
}

// firstBlockRolledBack leaves the database an era boundary right after
// genesis leaves: the second block rejected, and the first rolled back.
func firstBlockRolledBack(t *testing.T) *loopHarness {
	h := newLoopHarness(t, true)
	h.genesis()
	h.applyAll(testInitialHeight, testInitialHeight)
	h.mm.inject = func(*tendermint.Block) error { return errors.New("unknown upgrade") }
	err := h.apply(testInitialHeight + 1)
	require.Equal(t, exitInjectFailed, syncExitCode(err))
	h.mm.inject = nil

	require.Equal(t, rolledBackMark(testInitialHeight-1, thisBinary()), h.watermark())
	require.Equal(t, "genesis", h.counter())
	return h
}

// Review finding #2, second state. The chain's first block was rolled back, so
// no block has committed; the rollback records which binary had applied it,
// and that binary wrote the genesis the rollback leaves behind.
func TestAnotherBinaryAfterTheFirstBlockWasRolledBackIsRefusedBeforeTheGenesisFlush(t *testing.T) {
	h := firstBlockRolledBack(t)
	before := h.stores()

	err := h.startWith(otherBinary)

	require.Error(t, err)
	assert.ErrorIs(t, err, errReconcile)
	assert.Equal(t, exitStorageFault, syncExitCode(err))
	for _, want := range []string{
		"cold store at height 4724000 (rolled back watermark), state at height 4724000",
		"genesis state written by " + describeBinary(thisBinary()),
		"Restart with " + describeBinary(thisBinary()),
		"only genesis is lost",
	} {
		assert.Contains(t, err.Error(), want)
	}
	assert.Equal(t, before, h.stores(), "the refused binary wrote to the stores")
}

func TestTheSameBinaryAfterTheFirstBlockWasRolledBackResumes(t *testing.T) {
	h := firstBlockRolledBack(t)

	require.NoError(t, h.startWith(thisBinary()))
	expect, err := reconcileStorage(h.indexer.DB(), testInitialHeight-1, h.driver, testInitialHeight, thisBinary())
	require.NoError(t, err)
	assert.Nil(t, expect)
	require.NoError(t, h.apply(testInitialHeight))
}

// A rolled-back watermark from a build that did not record the binary cannot
// say who wrote the genesis it leaves behind, so any binary is refused.
func TestAFirstBlockRollbackThatNamesNoBinaryIsRefusedBeforeTheGenesisFlush(t *testing.T) {
	h := firstBlockRolledBack(t)
	h.reopen(func() {
		cold, err := tmdb.NewGoLevelDB("mantlemint", h.cold)
		require.NoError(t, err)
		height := testInitialHeight - 1
		old := []byte{1, byte(heleveldb.WatermarkRolledBack), 0, 0, 0, 0, byte(height >> 24), byte(height >> 16), byte(height >> 8), byte(height), 0, 0, 0}
		require.NoError(t, cold.SetSync(append([]byte{5}, "watermark"...), old))
		require.NoError(t, cold.Close())
	})
	require.Equal(t, rolledBackMark(testInitialHeight-1, heleveldb.BinaryIdentity{}), h.watermark())
	before := h.stores()

	for _, binary := range []heleveldb.BinaryIdentity{thisBinary(), otherBinary} {
		err := h.startWith(binary)

		require.Error(t, err)
		assert.ErrorIs(t, err, errReconcile)
		assert.Equal(t, exitStorageFault, syncExitCode(err))
		assert.Contains(t, err.Error(), "did not note which binary wrote that genesis")
		assert.Contains(t, err.Error(), "only genesis is lost")
		assert.Equal(t, before, h.stores(), "the refused binary wrote to the stores")
	}
}

// Both stores fail under the flush. The cold half commits first, so it is the
// one that fails, and the error names the cold store's path.
func TestAColdWriteFailureDuringFlushIsAStorageFaultNamingTheColdPath(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()
	h.applyAll(testInitialHeight, testInitialHeight+1)

	h.closeStoresDuringInject(nil)
	err := h.apply(testInitialHeight + 2)

	require.Error(t, err)
	assert.Equal(t, exitStorageFault, syncExitCode(err))
	var failed *blockError
	require.ErrorAs(t, err, &failed)
	assert.Equal(t, stepFlush, failed.step)
	assert.Contains(t, err.Error(), "block 4724003 could not be flushed")
	assert.Contains(t, err.Error(), filepath.Join(h.cold, "mantlemint.db"))
	assert.Contains(t, err.Error(), "the cold half failed, so the warm half was not written")
}

// In one store the state is the only store, so this is the warm write
// failing: a storage fault, not a block that would not apply.
func TestAWarmWriteFailureDuringFlushIsAStorageFault(t *testing.T) {
	h := newLoopHarness(t, false)
	h.genesis()
	h.applyAll(testInitialHeight, testInitialHeight+1)

	h.closeStoresDuringInject(nil)
	err := h.apply(testInitialHeight + 2)

	require.Error(t, err)
	assert.Equal(t, exitStorageFault, syncExitCode(err))
	var failed *blockError
	require.ErrorAs(t, err, &failed)
	assert.Equal(t, stepFlush, failed.step)
}

// The warm half failing after the cold half landed takes the same exit: the
// code follows the step, and the flush step is a storage fault whichever half
// failed.
func TestAWarmHalfFailureInATieredFlushIsAStorageFault(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()
	h.loop.batchedOrigin = failingFlush{
		SafeBatchDBCloser: h.batched,
		err:               errors.New("block at height 4724001 (cold store /x): the cold half was written but the warm half failed: disk full"),
	}

	err := h.apply(testInitialHeight)

	assert.Equal(t, exitStorageFault, syncExitCode(err))
	assert.Contains(t, err.Error(), "the warm half failed")
}

type failingFlush struct {
	safe_batch.SafeBatchDBCloser
	err error
}

func (f failingFlush) Flush() (tmdb.Batch, error) { return nil, f.err }

// A failed rollback used to be logged and the process then exited as a block
// that would not apply, with the advice to swap binaries. It is a storage
// fault, naming the block that failed and the heights the rollback was moving
// between.
func TestAFailedRollbackIsAStorageFaultNamingBothHeights(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()
	h.applyAll(testInitialHeight, testInitialHeight+1)

	h.closeStoresDuringInject(errors.New("the block would not execute"))
	err := h.apply(testInitialHeight + 2)

	require.Error(t, err)
	assert.Equal(t, exitStorageFault, syncExitCode(err))
	var failed *blockError
	require.ErrorAs(t, err, &failed)
	assert.Equal(t, stepRollback, failed.step)
	for _, want := range []string{
		"block 4724003 would not apply (the block would not execute)",
		"rolling block 4724002 back, to return the state to height 4724001, failed",
		"the warm half failed, so the cold half was not written",
		"Do not switch binaries",
	} {
		assert.Contains(t, err.Error(), want)
	}
	assert.Nil(t, h.st.rollback, "the spent rollback is still held")
}

// On this branch an era boundary is a block Inject rejects, followed by the
// rollback of the block before it. With two stores that rollback leaves a
// state reconciliation accepts, and the process exits as a block that would
// not apply, which is the signal to swap binaries.
func TestARejectedBlockWhoseRollbackSucceedsIsAnInjectFailureThatResumes(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()
	h.applyAll(testInitialHeight, testInitialHeight+2)

	h.mm.inject = func(*tendermint.Block) error { return errors.New("unknown upgrade") }
	err := h.apply(testInitialHeight + 3)

	require.Error(t, err)
	assert.Equal(t, exitInjectFailed, syncExitCode(err))
	assert.Contains(t, err.Error(), "block 4724004 would not apply")
	assert.Contains(t, err.Error(), "block 4724003 was rolled back, so the state is at height 4724002")

	stateHeight := testInitialHeight + 1
	assert.Equal(t, fmt.Sprint(stateHeight), h.counter())
	assert.Equal(t, rolledBackMark(stateHeight, thisBinary()), h.watermark())
	assert.Equal(t, stateHeight+1, h.archive())

	// The next binary starts here: the archive one ahead, the cold store and
	// the state level, and the rolled-back block applied again.
	expect, err := reconcileStorage(h.indexer.DB(), stateHeight, h.driver, testInitialHeight, otherBinary)
	require.NoError(t, err)
	assert.Nil(t, expect)
}

func TestAFailedArchiveWriteIsAStorageFault(t *testing.T) {
	h := newLoopHarness(t, true)
	h.genesis()
	h.indexer.RegisterIndexerService("broken", func(tmdb.Batch, *tendermint.Block, *tendermint.BlockID, *mantlemint.EventCollector) error {
		return errors.New("archive disk full")
	})

	err := h.apply(testInitialHeight)

	require.Error(t, err)
	assert.Equal(t, exitStorageFault, syncExitCode(err))
	assert.Contains(t, err.Error(), "block 4724001 could not be written to the block archive: archive disk full")
}

// A panic in the storage code is not caught, and Go's runtime exits with
// status 2 -- the value exitInjectFailed used to have. The test runs itself
// again in a child process that panics inside Flush, and checks the status the
// child exits with is neither failure code.
func TestAPanicDuringFlushDoesNotExitAsAnInjectFailure(t *testing.T) {
	if os.Getenv("MANTLEMINT_TEST_PANIC_IN_FLUSH") == "1" {
		h := newLoopHarness(t, true)
		h.genesis()
		h.loop.batchedOrigin = panickingFlush{h.batched}
		_ = h.apply(testInitialHeight)
		t.Fatal("the flush did not panic")
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestAPanicDuringFlushDoesNotExitAsAnInjectFailure$", "-test.count=1")
	cmd.Env = append(os.Environ(), "MANTLEMINT_TEST_PANIC_IN_FLUSH=1")
	out, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the child did not fail: %s", out)
	assert.Contains(t, string(out), "panic: the store went away in the middle of a flush")
	assert.Equal(t, goRuntimeCrash, exitErr.ExitCode())
	assert.NotEqual(t, exitInjectFailed, exitErr.ExitCode())
	assert.NotEqual(t, exitStorageFault, exitErr.ExitCode())
}

type panickingFlush struct {
	safe_batch.SafeBatchDBCloser
}

func (panickingFlush) Flush() (tmdb.Batch, error) {
	panic("the store went away in the middle of a flush")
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
