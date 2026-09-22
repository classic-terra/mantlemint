package main

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sync/atomic"
	"syscall"

	"github.com/cosmos/cosmos-sdk/baseapp"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/gorilla/mux"
	"github.com/spf13/viper"
	tmjson "github.com/tendermint/tendermint/libs/json"
	tmlog "github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/proxy"
	"github.com/tendermint/tendermint/state"
	tendermint "github.com/tendermint/tendermint/types"
	tmdb "github.com/tendermint/tm-db"
	terra "github.com/terra-money/core/app"
	core "github.com/terra-money/core/types"
	wasmconfig "github.com/terra-money/core/x/wasm/config"
	blockFeeder "github.com/terra-money/mantlemint/block_feed"
	feedp2p "github.com/terra-money/mantlemint/block_feed/p2p"
	"github.com/terra-money/mantlemint/config"
	"github.com/terra-money/mantlemint/db/heleveldb"
	"github.com/terra-money/mantlemint/db/hld"
	"github.com/terra-money/mantlemint/db/safe_batch"
	"github.com/terra-money/mantlemint/indexer"
	"github.com/terra-money/mantlemint/indexer/block"
	indexerheight "github.com/terra-money/mantlemint/indexer/height"
	"github.com/terra-money/mantlemint/indexer/tx"
	"github.com/terra-money/mantlemint/mantlemint"
	"github.com/terra-money/mantlemint/rpc"
	"github.com/terra-money/mantlemint/store/rootmulti"
)

// Exit codes. An operator running this unattended for weeks needs to tell the
// three endings apart without reading the log: a clean stop, a block that would
// not apply (which at an era boundary means "swap in the next binary"), and a
// block source that will never produce another block.
const (
	exitOK           = 0
	exitError        = 1
	exitInjectFailed = 2
	exitFeedDied     = 3
)

var errFeedDied = errors.New("the block feed stopped for good")

func main() {
	os.Exit(run())
}

func run() int {
	log.Printf("[sync] %s", VersionInfo())

	mantlemintConfig, configErr := config.NewConfig()
	if configErr != nil {
		log.Printf("[sync] configuration is invalid: %v", configErr)
		return exitError
	}
	mantlemintConfig.Print()

	// The database opens before anything else is set up, so that a pairing
	// of stores that does not match what the database records is refused
	// before the genesis flush writes to it and before the block feed is
	// created. See openDatabase.
	ldb, ldbErr := openDatabase(mantlemintConfig)
	if ldbErr != nil {
		if errors.Is(ldbErr, heleveldb.ErrTopology) {
			log.Printf("[sync] %v", ldbErr)
		} else {
			log.Printf("[sync] cannot open the mantlemint database: %v", ldbErr)
		}
		return exitError
	}

	// Signals break the loop at the top of an iteration, never inside one. A
	// signal taken mid-block would leave the indexer at H with state at H-1.
	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	sdkConfig := sdk.GetConfig()
	sdkConfig.SetCoinType(core.CoinType)
	sdkConfig.SetFullFundraiserPath(core.FullFundraiserPath)
	sdkConfig.SetBech32PrefixForAccount(core.Bech32PrefixAccAddr, core.Bech32PrefixAccPub)
	sdkConfig.SetBech32PrefixForValidator(core.Bech32PrefixValAddr, core.Bech32PrefixValPub)
	sdkConfig.SetBech32PrefixForConsensusNode(core.Bech32PrefixConsAddr, core.Bech32PrefixConsPub)
	sdkConfig.SetAddressVerifier(core.AddressVerifier)
	sdkConfig.Seal()

	var hldb = hld.ApplyHeightLimitedDB(
		ldb,
		&hld.HeightLimitedDBConfig{
			Debug: true,
		},
	)

	batched := safe_batch.NewSafeBatchDB(hldb)
	batchedOrigin := batched.(safe_batch.SafeBatchDBCloser)
	logger := tmlog.NewTMLogger(os.Stdout)
	codec := terra.MakeEncodingConfig()

	// customize CMS to limit kv store's read height on query
	cms := rootmulti.NewStore(batched, hldb)
	vpr := viper.GetViper()

	var app = terra.NewTerraApp(
		logger,
		batched,
		nil,
		true, // need this so KVStores are set
		make(map[int64]bool),
		mantlemintConfig.Home,
		0,
		codec,
		vpr,
		wasmconfig.GetConfig(vpr),
		fauxMerkleModeOpt,
		func(ba *baseapp.BaseApp) {
			ba.SetCMS(cms)
		},
	)

	// create app...
	var appCreator = mantlemint.NewConcurrentQueryClientCreator(app)
	appConns := proxy.NewAppConns(appCreator)
	appConns.SetLogger(logger)
	if startErr := appConns.OnStart(); startErr != nil {
		log.Printf("[sync] cannot start the app connections: %v", startErr)
		return exitError
	}

	go func() {
		a := <-appConns.Quit()
		fmt.Println(a)
	}()

	var executor = mantlemint.NewMantlemintExecutor(batched, appConns.Consensus())
	var mm = mantlemint.NewMantlemint(
		batched,
		appConns,
		executor,

		// run before
		nil,

		// RunAfter Inject callback
		nil,
	)

	// initialize using provided genesis
	genesisDoc, genesisErr := getGenesisDoc(mantlemintConfig.GenesisPath)
	if genesisErr != nil {
		log.Printf("[sync] cannot read the genesis document: %v", genesisErr)
		return exitError
	}
	initialHeight := genesisDoc.InitialHeight

	// set target initial write height to genesis.initialHeight;
	// this is safe as upon Inject it will be set with block.Height
	hldb.SetWriteHeight(initialHeight)
	// This flush runs on every start. It names itself as the genesis flush so
	// that, on a database where no block has committed yet, re-running
	// mm.Init does not replace a watermark a block has since written.
	ldb.SetFlushIdentity(initialHeight, nil, true)
	batchedOrigin.Open()

	// initialize state machine with genesis
	if initErr := mm.Init(genesisDoc); initErr != nil {
		log.Printf("[sync] cannot initialise from genesis: %v", initErr)
		return exitError
	}

	// flush to db; this cannot be retried, so a failure ends the process
	if rollback, flushErr := batchedOrigin.Flush(); flushErr != nil {
		debug.PrintStack()
		log.Printf("[sync] cannot flush the genesis state: %v", flushErr)
		return exitError
	} else if rollback != nil {
		rollback.Close()
	}

	// load initial state to mantlemint
	if loadErr := mm.LoadInitialState(); loadErr != nil {
		log.Printf("[sync] cannot load the initial state: %v", loadErr)
		return exitError
	}

	// initialization is done; clear write height
	hldb.ClearWriteHeight()

	// The flushed view the p2p feed verifies commits against. It must never be
	// mantlemint's live state: Inject writes that unguarded from another
	// goroutine, and it is one block ahead of what has actually been written.
	chainData := &flushedChainData{hldb: hldb}
	chainData.setLatest(mm.GetCurrentHeight())

	blockFeed, startFeed, closeFeed, feedErr := newBlockFeed(mantlemintConfig, mm, chainData, logger)
	if feedErr != nil {
		log.Printf("[sync] cannot create the block feed: %v", feedErr)
		return exitError
	}
	defer func() {
		if err := closeFeed(); err != nil {
			log.Printf("[sync] closing the block feed: %v", err)
		}
	}()

	// create indexer service
	indexerInstance, indexerInstanceErr := indexer.NewIndexer("indexer", mantlemintConfig.Home)
	if indexerInstanceErr != nil {
		log.Printf("[sync] cannot create the indexer: %v", indexerInstanceErr)
		return exitError
	}

	indexerInstance.RegisterIndexerService("tx", tx.IndexTx)
	indexerInstance.RegisterIndexerService("block", block.IndexBlock)

	// The height marker lands in the same batch as the block record, so the
	// two can never disagree. It is what makes the archive's extent knowable:
	// the indexer database is snappy-wrapped and supports no iterators, so
	// there is no way to scan for the highest key.
	indexerInstance.RegisterIndexerService("height", indexerheight.IndexHeight)

	if err := reconcileArchive(indexerInstance.DB(), mm.GetCurrentHeight()); err != nil {
		log.Printf("[sync] %v", err)
		return exitError
	}

	abcicli, _ := appCreator.NewABCIClient()
	rpccli := rpc.NewRpcClient(abcicli)

	// rest cache invalidate channel
	cacheInvalidateChan := make(chan int64)

	// start RPC server
	rpcErr := rpc.StartRPC(
		app,
		rpccli,
		mantlemintConfig.ChainID,
		codec,
		cacheInvalidateChan,

		// callback for registering custom routers; primarily for indexers
		// default: noop,
		// todo: make this part injectable
		func(router *mux.Router) {
			indexerInstance.RegisterRESTRoute(router, tx.RegisterRESTRoute)
			indexerInstance.RegisterRESTRoute(router, block.RegisterRESTRoute)
		},

		// inject flag checker for synced
		blockFeed.IsSynced,
	)

	if rpcErr != nil {
		log.Printf("[sync] cannot start the RPC server: %v", rpcErr)
		return exitError
	}

	if mantlemintConfig.DisableSync {
		fmt.Println("running without sync...")
		<-ctx.Done()
		log.Printf("[sync] shutting down")
		return exitOK
	}

	// Joins the network and waits for a peer that can serve the next height.
	// Deliberately after the RPC server: a node that cannot find peers still
	// answers health checks, and says what is wrong.
	if err := startFeed(ctx); err != nil {
		log.Printf("[sync] cannot start the block feed: %v", err)
		return exitError
	}

	cBlockFeed, subscribeErr := blockFeed.Subscribe(0)
	if subscribeErr != nil {
		log.Printf("[sync] cannot subscribe to the block feed: %v", subscribeErr)
		return exitError
	}

	syncErr := runSyncLoop(ctx, syncLoop{
		feed:          cBlockFeed,
		dead:          feedDeath(blockFeed),
		hldb:          hldb,
		batchedOrigin: batchedOrigin,
		flushes:       ldb,
		mm:            mm,
		indexer:       indexerInstance,
		chainData:     chainData,
		invalidate:    cacheInvalidateChan,
		report: newSyncReport(reportEvery, func() readCounts {
			return sampleReadCounts(ldb, chainData)
		}),
	})

	switch {
	case syncErr == nil:
		log.Printf("[sync] shut down cleanly")
		return exitOK
	case errors.Is(syncErr, errFeedDied):
		log.Printf("[sync] %v", syncErr)
		return exitFeedDied
	default:
		log.Printf("[sync] %v", syncErr)
		return exitInjectFailed
	}
}

// openDatabase opens the mantlemint database with its topology managed: the
// driver reads which stores the database is made of, and refuses any pairing
// of stores that does not match -- a tiered database without its cold store, a
// single store with a cold path, a cold store from another run -- before it
// returns, so before anything writes to either store. A new database records
// its topology here.
func openDatabase(cfg config.Config) (*heleveldb.Driver, error) {
	driverConfig := &heleveldb.DriverConfig{
		Name:           cfg.MantlemintDB,
		Dir:            cfg.Home,
		Mode:           heleveldb.DriverModeKeySuffixDesc,
		Binary:         heleveldb.BinaryIdentity{Version: Version, Commit: Commit},
		ManageTopology: true,
	}
	if cfg.ColdDir != "" {
		driverConfig.Cold = &heleveldb.TierConfig{
			Name: cfg.MantlemintDB,
			Dir:  cfg.ColdDir,
		}
		log.Printf("[sync] state in %s, history in %s",
			filepath.Join(cfg.Home, cfg.MantlemintDB+".db"),
			filepath.Join(cfg.ColdDir, cfg.MantlemintDB+".db"))
	} else {
		log.Printf("[sync] state and history in one store, %s",
			filepath.Join(cfg.Home, cfg.MantlemintDB+".db"))
	}

	ldb, err := heleveldb.NewLevelDBDriver(driverConfig)
	if err != nil {
		return nil, err
	}
	if t, ok := ldb.Topology(); ok {
		log.Printf("[sync] database layout %s, run %s, cold encoding version %s, %d dictionaries",
			t.Layout, t.Identity, t.Encoding, len(t.Dictionaries))
	}
	return ldb, nil
}

// syncLoop is everything the block loop touches. It is a struct so the loop can
// be exercised without a database, an app, or a network.
type syncLoop struct {
	feed          chan *blockFeeder.BlockResult
	dead          <-chan struct{}
	hldb          *hld.HeightLimitedDB
	batchedOrigin safe_batch.SafeBatchDBCloser
	flushes       flushNamer
	mm            mantlemint.Mantlemint
	indexer       *indexer.Indexer
	chainData     *flushedChainData
	invalidate    chan int64
	report        *syncReport
}

var _ flushNamer = (*heleveldb.Driver)(nil)

// flushNamer is the part of the driver the loop tells which block the next
// batch belongs to. The batch chain from SafeBatchDB down to the driver
// carries only a height, and the cold watermark needs the block's hash too.
type flushNamer interface {
	SetFlushIdentity(height int64, blockHash []byte, genesis bool)
}

// runSyncLoop applies blocks until the context is cancelled, the feed dies, or
// a block will not apply.
//
// Shutdown is checked only at the top of an iteration. A block that has started
// being applied is always finished, because the indexer write and the state
// flush are two separate writes and stopping between them leaves them at
// different heights.
func runSyncLoop(ctx context.Context, loop syncLoop) error {
	var rollbackBatch tmdb.Batch
	defer func() {
		if rollbackBatch != nil {
			rollbackBatch.Close()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-loop.dead:
			return errFeedDied
		default:
		}

		var result *blockFeeder.BlockResult
		select {
		case <-ctx.Done():
			return nil
		case <-loop.dead:
			return errFeedDied
		case result = <-loop.feed:
		}

		// The RPC and websocket feeds push nil as a reconnect sentinel, and a
		// closed channel yields nil too. Dereferencing it is how this loop used
		// to die on a feed that went away.
		if result == nil || result.Block == nil {
			log.Printf("[sync] the block feed delivered no block; waiting for the next one")
			continue
		}

		if err := applyBlock(loop, result, &rollbackBatch); err != nil {
			return err
		}
	}
}

// applyBlock injects one block, indexes it, and flushes the batch. The three
// are not independent: the rollback batch from the previous block is only
// disposed of once this one has applied, because it is the only way back.
func applyBlock(loop syncLoop, result *blockFeeder.BlockResult, rollbackBatch *tmdb.Batch) error {
	height := result.Block.Height

	loop.hldb.SetWriteHeight(height)
	if loop.flushes != nil {
		loop.flushes.SetFlushIdentity(height, blockHash(result), false)
	}
	loop.batchedOrigin.Open()

	if injectErr := loop.mm.Inject(result.Block); injectErr != nil {
		// Roll the previous block back, so the database is left at a height
		// that actually completed.
		if *rollbackBatch != nil {
			log.Printf("[sync] rolling the previous block back")
			if err := (*rollbackBatch).WriteSync(); err != nil {
				log.Printf("[sync] the rollback itself failed: %v", err)
			}
			(*rollbackBatch).Close()
			*rollbackBatch = nil
		}

		debug.PrintStack()
		return fmt.Errorf("block %d would not apply, which at an era boundary means this binary does not know the next upgrade: %w", height, injectErr)
	}

	// The previous block is now permanent; its rollback batch is spent.
	if *rollbackBatch != nil {
		(*rollbackBatch).Close()
		*rollbackBatch = nil
	}

	// The indexer holds the block archive, and it writes before the state
	// flush below. A crash in between leaves the archive one height ahead,
	// which is what the startup reconciliation exists to notice.
	if indexerErr := loop.indexer.Run(result.Block, result.BlockID, loop.mm.GetCurrentEventCollector()); indexerErr != nil {
		debug.PrintStack()
		return fmt.Errorf("block %d could not be indexed: %w", height, indexerErr)
	}

	rollback, flushErr := loop.batchedOrigin.Flush()
	if flushErr != nil {
		debug.PrintStack()
		return fmt.Errorf("block %d could not be flushed: %w", height, flushErr)
	}
	*rollbackBatch = rollback

	loop.hldb.ClearWriteHeight()

	// Only now is the height readable through the flushed view, which is what
	// the feed verifies the next block against.
	loop.chainData.setLatest(height)

	if loop.invalidate != nil {
		loop.invalidate <- height
	}

	loop.report.blockApplied(height)

	return nil
}

// blockHash is the hash the cold watermark records for a block: the one its
// BlockID carries, which is what the archive indexes it under, or the block's
// own when a feed delivered no BlockID.
func blockHash(result *blockFeeder.BlockResult) []byte {
	if result.BlockID != nil && len(result.BlockID.Hash) > 0 {
		return result.BlockID.Hash
	}
	return result.Block.Hash()
}

// reconcileArchive compares how far the block archive goes against how far the
// state goes, and refuses to continue when they cannot both be true.
//
// They are written at two separate points of the same loop -- the indexer
// batch, then the state flush -- with no transaction spanning them. A crash, an
// OOM or a kill between the two leaves the archive exactly one height ahead.
// That window is expected and recoverable: the block is re-applied and the
// record overwritten with an identical one.
//
// Anything else is not. An archive further ahead than that, or behind the
// state at all, means it is no longer a contiguous record of the run that
// produced it -- which is the one property a later replay depends on. Guessing
// which of the two is right would silently produce an archive with a hole in
// it, and the hole would only be found at the end of a multi-week run.
func reconcileArchive(indexerDB tmdb.DB, stateHeight int64) error {
	archiveHeight, indexed, err := indexerheight.LoadLastKnownHeight(indexerDB)
	if err != nil {
		return fmt.Errorf("cannot read how far the block archive goes: %w", err)
	}

	if !indexed {
		// Either a fresh database, or one written before the height marker was
		// registered. Neither can be reconciled, and neither is a fault.
		log.Printf("[sync] block archive: empty (state is at height %d)", stateHeight)
		return nil
	}

	log.Printf("[sync] block archive is at height %d, state is at height %d", archiveHeight, stateHeight)

	switch {
	case archiveHeight == stateHeight:
		return nil
	case archiveHeight == stateHeight+1:
		log.Printf("[sync] the archive is one height ahead of the state, which is the expected crash window; height %d will be applied again", archiveHeight)
		return nil
	case archiveHeight > stateHeight:
		return fmt.Errorf(
			"the block archive is at height %d but the state is only at %d, a gap of %d blocks. The archive is written just before the state, "+
				"so one height of difference is an interrupted block; more than that means the two databases are not from the same run. "+
				"Continuing would leave a hole in the archive that only surfaces at the end of the sync",
			archiveHeight, stateHeight, archiveHeight-stateHeight)
	default:
		return fmt.Errorf(
			"the block archive is at height %d but the state is already at %d, so %d block(s) were applied without being archived. "+
				"The archive is no longer a contiguous record and a later replay would stop at the hole",
			archiveHeight, stateHeight, stateHeight-archiveHeight)
	}
}

// feedDeath exposes a feed's terminal channel when it has one. Only the p2p
// feed can die; the others stall or reconnect forever, so a feed that cannot
// die is not made to pretend it can.
func feedDeath(feed blockFeeder.BlockFeed) <-chan struct{} {
	if dying, ok := feed.(interface{ Dead() <-chan struct{} }); ok {
		return dying.Dead()
	}

	return nil
}

// flushedChainData is the validator source the p2p feed verifies commits
// against. It reads validators at the tip, and it tracks the last fully
// written height separately, for the feed's lockstep gate.
type flushedChainData struct {
	hldb   *hld.HeightLimitedDB
	latest atomic.Int64

	// validatorReads counts the point reads verification makes, so they can be
	// told apart from every other history read the driver counts.
	validatorReads atomic.Uint64
}

func (c *flushedChainData) LatestHeight() int64 {
	return c.latest.Load()
}

func (c *flushedChainData) setLatest(height int64) {
	c.latest.Store(height)
}

// ValidatorReads is the number of Get and Has calls Validators has made.
func (c *flushedChainData) ValidatorReads() uint64 {
	return c.validatorReads.Load()
}

// Validators reads at height 0, the current-value records, rather than through
// a view branched at LatestHeight. The unbranched read goes straight from
// HeightLimitedDB to Driver.Get, which serves it from the [0] prefix of the
// goleveldb session. It does not pass through SafeBatchDB, and it never sees
// the batch a concurrent Inject is filling: [0] is written only when a block's
// batch is flushed, in one WriteSync, so it moves one whole block at a time and
// a block being applied is not visible until its flush has landed.
//
// That is the same isolation the branched view gave, without its cost. A read
// at a non-zero height is a history read, one per key per block; once history
// moves to a cold tier, that tier commits before the warm one, and a branched
// read could see a block's cold records before its warm ones -- the fence would
// itself become the torn read.
//
// Tendermint 0.34 keeps one validators record per height and mantlemint never
// prunes them, so every height up to LatestHeight reads the same record either
// way. The tip may be one flushed block ahead of LatestHeight, which only means
// the next block's records are readable a little early. What bounds the heights
// the feed verifies is its lockstep gate on LatestHeight, not this read.
//
// The view is branched at hld.LatestHeight, which is 0, rather than using the
// shared HeightLimitedDB directly, so the read stays at the tip even if
// something ever sets the shared instance's read height.
func (c *flushedChainData) Validators(height int64) (*tendermint.ValidatorSet, error) {
	tip := c.hldb.BranchHeightLimitedDB(hld.LatestHeight)

	return state.NewStore(countingDB{DB: tip, reads: &c.validatorReads}).LoadValidators(height)
}

// newBlockFeed builds the configured block source. It returns the feed, a
// function that joins the network, and a closer.
//
// Construction and starting are separate because the RPC server needs the feed
// object (for IsSynced) before anything dials: a node that cannot find peers
// should still answer health checks and say why.
func newBlockFeed(
	cfg config.Config,
	mm mantlemint.Mantlemint,
	chainData *flushedChainData,
	logger tmlog.Logger,
) (blockFeeder.BlockFeed, func(context.Context) error, func() error, error) {
	noop := func(context.Context) error { return nil }

	if cfg.BlockSource == config.BlockSourceP2P {
		return newP2PFeed(cfg, mm, chainData, logger)
	}

	feed := blockFeeder.NewAggregateBlockFeed(
		mm.GetCurrentHeight(),
		cfg.RPCEndpoints,
		cfg.WSEndpoints,
	)

	return feed, noop, feed.Close, nil
}

// newP2PFeed wires the consumer-only p2p node, its reactor and the verifying
// subscription.
func newP2PFeed(
	cfg config.Config,
	mm mantlemint.Mantlemint,
	chainData *flushedChainData,
	logger tmlog.Logger,
) (blockFeeder.BlockFeed, func(context.Context) error, func() error, error) {
	// On a database initialised from genesis and nothing else this is the
	// chain's own first block: mantlemint reports InitialHeight-1 when it has
	// applied nothing. Starting one height later would silently produce an
	// unusable archive.
	startHeight := feedp2p.StartHeight(mm.GetCurrentHeight())
	log.Printf("[sync] p2p block source, first height to fetch is %d", startHeight)

	reactor, reactorErr := feedp2p.NewReactor(feedp2p.ReactorConfig{
		StartHeight: startHeight,
		Logger:      logger.With("module", "blocksync"),
	})
	if reactorErr != nil {
		return nil, nil, nil, reactorErr
	}

	node, nodeErr := feedp2p.NewNode(feedp2p.NodeConfig{
		ChainID:              cfg.ChainID,
		Home:                 cfg.Home,
		ListenAddress:        cfg.P2PListenAddress,
		PersistentPeers:      cfg.P2PPersistentPeers,
		Seeds:                cfg.P2PSeeds,
		Moniker:              cfg.P2PMoniker,
		BlockProtocolVersion: cfg.P2PBlockProtocolVersion,
		Logger:               logger,
	}, reactor)
	if nodeErr != nil {
		return nil, nil, nil, nodeErr
	}

	subscription, subscriptionErr := feedp2p.NewSubscription(feedp2p.SubscriptionConfig{
		ChainID:    cfg.ChainID,
		Source:     reactor,
		Validators: chainData,
	})
	if subscriptionErr != nil {
		return nil, nil, nil, subscriptionErr
	}

	start := func(ctx context.Context) error {
		if err := node.Start(); err != nil {
			return err
		}

		// Asking the peers is the whole of the chain-start check: rather than
		// refusing to fetch deep history in advance, find out whether anyone
		// actually retains it, and name each peer's base when nobody does.
		return feedp2p.AwaitPeersThatCanServe(ctx, feedp2p.StartupConfig{
			Pool:                 reactor.Pool(),
			NextHeight:           startHeight,
			ChainID:              cfg.ChainID,
			BlockProtocolVersion: node.NodeInfo().ProtocolVersion.Block,
			Seeds:                cfg.P2PSeeds,
			PersistentPeers:      cfg.P2PPersistentPeers,
			AddrBookPath:         node.AddrBookPath(),
		})
	}

	closer := func() error {
		return errors.Join(subscription.Close(), node.Close())
	}

	return subscription, start, closer, nil
}

// Pass this in as an option to use a dbStoreAdapter instead of an IAVLStore for simulation speed.
func fauxMerkleModeOpt(app *baseapp.BaseApp) {
	app.SetFauxMerkleMode()
}

// getGenesisDoc reads the genesis document once. It used to be read twice --
// once to checksum, once to parse -- which on columbus-5's 1.31 GB genesis
// meant two full reads and two 1.31 GB slices alive at the same time, at the
// exact moment the process is about to materialise the whole export in memory.
func getGenesisDoc(genesisPath string) (*tendermint.GenesisDoc, error) {
	jsonBlob, readErr := os.ReadFile(genesisPath)
	if readErr != nil {
		return nil, fmt.Errorf("cannot read %s: %w", genesisPath, readErr)
	}

	shasum := sha1.New()
	shasum.Write(jsonBlob)
	log.Printf("[v0.34.x/sync] genesis shasum=%s", hex.EncodeToString(shasum.Sum(nil)))

	genesis := &tendermint.GenesisDoc{}
	if err := tmjson.Unmarshal(jsonBlob, genesis); err != nil {
		return nil, fmt.Errorf("cannot parse %s: %w", genesisPath, err)
	}
	if err := genesis.ValidateAndComplete(); err != nil {
		return nil, fmt.Errorf("%s is not a valid genesis document: %w", genesisPath, err)
	}

	return genesis, nil
}
