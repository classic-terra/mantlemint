package main

import (
	"bytes"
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
	"strings"
	"syscall"

	"github.com/terra-money/mantlemint/lib/compat"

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
// endings apart without reading the log: a clean stop, a block that would not
// apply (which at an era boundary means "swap in the next binary"), a block
// source that will never produce another block, and a store that could not be
// written or does not agree with the others (which means "do not swap
// anything; find out what happened to the disks first").
//
// The two failure codes that matter most are kept off every value Go and its
// libraries exit with on their own. The runtime exits with status 2 on an
// unrecovered panic and on a fatal runtime error such as running out of
// memory; pflag exits with 2 on a command line it cannot parse, before
// anything is opened; log.Fatal exits with 1. exitInjectFailed used to be 2,
// so every panic in the storage code reached the operator as "swap binaries"
// -- and a different binary re-applying a block the storage layer failed on
// is one of the ways orphaned history survives. Status 2 from a run that got
// as far as applying blocks now only ever means the process crashed, and is
// handled like exitStorageFault.
const (
	exitOK           = 0
	exitError        = 1
	exitFeedDied     = 3
	exitInjectFailed = 4
	exitStorageFault = 5
	exitDivergence   = 6
)

// divergenceChecks are the header fields that commit to what executing the
// blocks before computed: the results of the previous block's transactions,
// the validator sets and the consensus parameters. The app hash would be
// another, but mantlemint runs without a merkle tree and takes it from the
// header. A block that fails one of these checks means this binary computed
// something the chain did not.
var divergenceChecks = []string{
	"wrong Block.Header.LastResultsHash",
	"wrong Block.Header.ValidatorsHash",
	"wrong Block.Header.NextValidatorsHash",
	"wrong Block.Header.ConsensusHash",
}

// isDivergence reports whether a failed Inject is a header check against
// state this binary computed. Tendermint 0.34 returns these as plain
// formatted errors, so the message is all there is to match.
func isDivergence(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, check := range divergenceChecks {
		if strings.Contains(msg, check) {
			return true
		}
	}
	return false
}

var errFeedDied = errors.New("the block feed stopped for good")

// errReconcile marks every refusal of startup reconciliation: the block
// archive, the cold store and the state do not describe one run that stopped
// at a point it can resume from. It exits with exitStorageFault.
var errReconcile = errors.New("the stores do not agree on how far the sync got")

// syncStep is the step of applying a block that failed. The exit code follows
// the step, not the error's type: a warm flush failure carries no typed error
// at all, and it is a storage fault as much as a failed history read is.
type syncStep int

const (
	// stepVerify is the check, before anything is written, that the block
	// is the one the cold store already holds history for.
	stepVerify syncStep = iota
	stepInject
	stepRollback
	stepIndex
	stepFlush
)

func (s syncStep) String() string {
	switch s {
	case stepVerify:
		return "verify"
	case stepInject:
		return "inject"
	case stepRollback:
		return "rollback"
	case stepIndex:
		return "index"
	case stepFlush:
		return "flush"
	default:
		return fmt.Sprintf("step %d", int(s))
	}
}

// blockError is a block that could not be applied, and the step it failed at.
type blockError struct {
	step   syncStep
	height int64
	err    error
}

func (e *blockError) Error() string { return e.err.Error() }
func (e *blockError) Unwrap() error { return e.err }

// syncExitCode maps what ended the block loop to an exit code. Only a failed
// Inject, with the database rolled back to a height that completed, means
// the block itself would not apply. Everything else the loop can fail at is a
// write to a store; an error that says nothing about its step is treated the
// same way, because "swap binaries" is the one piece of advice that can make
// a storage fault worse.
func syncExitCode(err error) int {
	var failed *blockError
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, errFeedDied):
		return exitFeedDied
	case errors.As(err, &failed) && failed.step == stepInject && isDivergence(failed.err):
		return exitDivergence
	case errors.As(err, &failed) && failed.step == stepInject:
		return exitInjectFailed
	default:
		return exitStorageFault
	}
}

// thisBinary is what the cold watermark records about the process writing it.
func thisBinary() heleveldb.BinaryIdentity {
	return heleveldb.BinaryIdentity{Version: Version, Commit: Commit}
}

func main() {
	// Subcommands run before the node's configuration is read: NewConfig
	// panics on node variables a subcommand has no use for, and parses the
	// command line as the node's.
	if len(os.Args) > 1 && os.Args[1] == "train-dictionary" {
		// This era is built with the toolchain its core release was built
		// with (Go 1.16), and the dictionary trainer needs a newer
		// klauspost/compress than that toolchain can build. The era stores
		// history without a zstd dictionary instead; see encodingForNewStores.
		fmt.Fprintln(os.Stderr, "mantlemint train-dictionary: not part of this era binary: era "+Era+
			" is built with Go 1.16 and stores history without a zstd dictionary")
		os.Exit(2)
	}
	if len(os.Args) > 1 && os.Args[1] == eraLedgerCommand {
		os.Exit(eraLedgerMain(os.Args[2:], os.Stdout, os.Stderr))
	}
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

	// The indexer holds the block archive, which startup reconciliation
	// reads, so it opens before anything is written -- including the genesis
	// flush below.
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

	// Genesis written by another binary is refused before the genesis flush
	// below rewrites genesis state with this binary's. Afterwards the damage
	// would already be done. See refuseGenesisFromAnotherBinary.
	if err := refuseGenesisFromAnotherBinary(indexerInstance.DB(), mm.GetCurrentHeight(), initialHeight, ldb, thisBinary()); err != nil {
		log.Printf("[sync] %v", err)
		return exitStorageFault
	}

	// set target initial write height to genesis.initialHeight;
	// this is safe as upon Inject it will be set with block.Height
	hldb.SetWriteHeight(initialHeight)
	// This flush runs on every start. It names itself as the genesis flush so
	// that, on a database where no block has committed yet, re-running
	// mm.Init does not replace a watermark a block has since written.
	ldb.SetFlushIdentity(initialHeight, nil, true)
	batchedOrigin.Open()

	// Whether any block has committed, read before mm.Init: only a database
	// with none can have had its genesis written by this binary.
	noBlockCommitted := mm.GetCurrentHeight() < initialHeight

	// initialize state machine with genesis
	if initErr := mm.Init(genesisDoc); initErr != nil {
		log.Printf("[sync] cannot initialise from genesis: %v", initErr)
		return exitError
	}

	// The era ledger names the binary that wrote genesis, in the genesis
	// batch. A database whose blocks predate the ledger gets no genesis
	// record: who wrote its genesis is not known here.
	ledger := newEraLedger(batched)
	if noBlockCommitted {
		if err := ledger.recordGenesis(initialHeight); err != nil {
			log.Printf("[sync] storage fault, cannot record genesis in the era ledger: %v", err)
			return exitStorageFault
		}
	}

	// flush to db; this cannot be retried, so a failure ends the process
	if rollback, flushErr := batchedOrigin.Flush(); flushErr != nil {
		debug.PrintStack()
		log.Printf("[sync] storage fault, cannot flush the genesis state: %v", flushErr)
		return exitStorageFault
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

	// Reconciliation runs after the genesis flush. On a fresh tiered
	// database that flush is what writes the first watermark; on any other
	// it writes none, because the watermark already exists or the flush holds
	// no history, so it cannot change what is compared here.
	expectNext, reconcileErr := reconcileStorage(indexerInstance.DB(), mm.GetCurrentHeight(), ldb, initialHeight, thisBinary())
	if reconcileErr != nil {
		log.Printf("[sync] %v", reconcileErr)
		return exitStorageFault
	}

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
		ledger:        ledger,
		feed:          cBlockFeed,
		dead:          feedDeath(blockFeed),
		hldb:          hldb,
		batchedOrigin: batchedOrigin,
		flushes:       ldb,
		mm:            mm,
		indexer:       indexerInstance,
		chainData:     chainData,
		expect:        expectNext,
		invalidate:    cacheInvalidateChan,
		report: newSyncReport(reportEvery, func() readCounts {
			return sampleReadCounts(ldb, chainData)
		}),
	})

	code := syncExitCode(syncErr)
	switch code {
	case exitOK:
		log.Printf("[sync] shut down cleanly")
	case exitStorageFault:
		log.Printf("[sync] storage fault, exiting with status %d: %v", code, syncErr)
	default:
		log.Printf("[sync] %v", syncErr)
	}
	return code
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
		Binary:         thisBinary(),
		ManageTopology: true,
		// The driver registers it only when it creates a new two-store
		// database, and refuses it on every other open.
		ColdInitDictionary: cfg.ColdInitDict,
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
	// ledger records which binary applied which heights; see era_ledger.go.
	ledger        *eraLedger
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

	// expect is the block startup reconciliation found the cold store
	// already holding history for, or nil. See expectedBlock.
	expect *expectedBlock
}

// loopState is what one block leaves for the next.
type loopState struct {
	// rollback undoes the last block applied, at rollbackHeight. It is the
	// only way back if the next block will not apply, so it is kept until
	// the next block has.
	rollback       tmdb.Batch
	rollbackHeight int64

	// expect is cleared by the first block that applies.
	expect *expectedBlock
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
	st := &loopState{expect: loop.expect}
	defer func() {
		if st.rollback != nil {
			st.rollback.Close()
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

		if err := applyBlock(loop, result, st); err != nil {
			return err
		}
	}
}

// applyBlock injects one block, indexes it, and flushes the batch. The three
// are not independent: the rollback batch from the previous block is only
// disposed of once this one has applied, because it is the only way back.
//
// Every failure comes back as a blockError naming the step, which is what the
// exit code follows.
func applyBlock(loop syncLoop, result *blockFeeder.BlockResult, st *loopState) error {
	height := result.Block.Height
	hash := blockHash(result)

	// The second half of the check startup reconciliation began: the cold
	// store holds history for this height from a run whose state never
	// committed, and only now is it known which block the resumed run is
	// about to write there. It runs before the write height is set and the
	// batch is opened, so a refused block writes nothing.
	if err := st.expect.verify(height, hash); err != nil {
		return &blockError{step: stepVerify, height: height, err: err}
	}

	loop.hldb.SetWriteHeight(height)
	if loop.flushes != nil {
		loop.flushes.SetFlushIdentity(height, hash, false)
	}
	loop.batchedOrigin.Open()

	if injectErr := loop.mm.Inject(result.Block); injectErr != nil {
		debug.PrintStack()

		if st.rollback == nil {
			return &blockError{step: stepInject, height: height, err: fmt.Errorf(
				"block %d would not apply, which at an era boundary means this binary does not know the next upgrade: %w",
				height, injectErr)}
		}

		// Roll the previous block back, so the database is left at a height
		// that actually completed. On this branch that is also how an era
		// boundary ends: the next binary resumes by applying the rolled-back
		// block again.
		rolledBack := st.rollbackHeight
		log.Printf("[sync] rolling block %d back", rolledBack)
		rollbackErr := st.rollback.WriteSync()
		st.rollback.Close()
		st.rollback = nil
		if loop.ledger != nil {
			loop.ledger.forget()
		}

		// A failed rollback is a storage fault, whatever made the block fail.
		// The state may be at the rolled-back height or below it, and the two
		// stores may disagree; swapping binaries on top of that is exactly
		// the wrong thing to do.
		if rollbackErr != nil {
			return &blockError{step: stepRollback, height: height, err: fmt.Errorf(
				"block %d would not apply (%v), and rolling block %d back, to return the state to height %d, failed: %w. "+
					"The stores may now be at different heights. Do not switch binaries: find and fix the storage fault, then restart "+
					"this binary, whose startup reconciliation compares the block archive, the cold store and the state and says whether they can resume",
				height, injectErr, rolledBack, rolledBack-1, rollbackErr)}
		}

		if isDivergence(injectErr) {
			return &blockError{step: stepInject, height: height, err: fmt.Errorf(
				"block %d's header disagrees with what this binary (era %s) computed for block %d. At a known upgrade height that is the era boundary, "+
					"and the next era's binary resumes by applying block %d again; at any other height this binary executes an earlier block "+
					"differently from the chain, and a later binary will not fix that. Block %d was rolled back, so the state is at height %d: %w",
				height, Era, rolledBack, rolledBack, rolledBack, rolledBack-1, injectErr)}
		}
		return &blockError{step: stepInject, height: height, err: fmt.Errorf(
			"block %d would not apply, which at an era boundary means this binary does not know the next upgrade; "+
				"block %d was rolled back, so the state is at height %d and the next binary starts by applying block %d again: %w",
			height, rolledBack, rolledBack-1, rolledBack, injectErr)}
	}

	// The previous block is now permanent; its rollback batch is spent.
	if st.rollback != nil {
		st.rollback.Close()
		st.rollback = nil
	}

	// Opens an era ledger segment when this binary did not apply the block
	// before. The batch is still open, so the record commits with this
	// block and a rollback of it takes the record with it.
	if loop.ledger != nil {
		opened, ledgerErr := loop.ledger.recordBlock(height)
		if ledgerErr != nil {
			return &blockError{step: stepFlush, height: height, err: ledgerErr}
		}
		if opened {
			log.Printf("[sync] era ledger: era %s (version %s, commit %s) applies blocks from height %d",
				Era, Version, Commit, height)
		}
	}

	// The indexer holds the block archive, and it writes before the state
	// flush below. A crash in between leaves the archive one height ahead,
	// which is what the startup reconciliation exists to notice.
	if indexerErr := loop.indexer.Run(result.Block, result.BlockID, loop.mm.GetCurrentEventCollector()); indexerErr != nil {
		debug.PrintStack()
		return &blockError{step: stepIndex, height: height, err: fmt.Errorf(
			"block %d could not be written to the block archive: %w", height, indexerErr)}
	}

	rollback, flushErr := loop.batchedOrigin.Flush()
	if flushErr != nil {
		debug.PrintStack()
		if rollback != nil {
			rollback.Close()
		}
		// With two stores the cold half may have landed and the warm half
		// not. That leaves the cold store one block ahead, which the next
		// start recognises and resumes from, checking the block it re-applies.
		return &blockError{step: stepFlush, height: height, err: fmt.Errorf(
			"block %d could not be flushed: %w", height, flushErr)}
	}
	st.rollback = rollback
	st.rollbackHeight = height
	st.expect = nil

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
// state goes, and refuses to continue when they cannot both be true. It is the
// whole of startup reconciliation for a database in one store; a tiered
// database is reconciled by reconcileHeights, which adds the cold store.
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
		return fmt.Errorf("%w: cannot read how far the block archive goes: %v", errReconcile, err)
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
			"%w: the block archive is at height %d but the state is only at %d, a gap of %d blocks. The archive is written just before the state, "+
				"so one height of difference is an interrupted block; more than that means the two databases are not from the same run. "+
				"Continuing would leave a hole in the archive that only surfaces at the end of the sync",
			errReconcile, archiveHeight, stateHeight, archiveHeight-stateHeight)
	default:
		return fmt.Errorf(
			"%w: the block archive is at height %d but the state is already at %d, so %d block(s) were applied without being archived. "+
				"The archive is no longer a contiguous record and a later replay would stop at the hole",
			errReconcile, archiveHeight, stateHeight, stateHeight-archiveHeight)
	}
}

// watermarkSource is the part of the driver reconciliation reads.
type watermarkSource interface {
	Tiered() bool
	Watermark() (heleveldb.Watermark, bool, error)
}

var _ watermarkSource = (*heleveldb.Driver)(nil)

// storeHeights is how far each store goes, as startup finds them.
type storeHeights struct {
	// archive is the block archive's height; archived is false when it has
	// none, which is a fresh archive or one written before the height marker.
	archive  int64
	archived bool

	// watermark is the cold store's; found is false when it has none.
	watermark heleveldb.Watermark
	found     bool

	// state is the warm state's height: the last block that committed, or
	// initial_height-1 when none has.
	state int64
}

// String names all three heights, which every refusal quotes: they are what
// an operator acts on.
func (h storeHeights) String() string {
	archive := "empty"
	if h.archived {
		archive = fmt.Sprintf("at height %d", h.archive)
	}
	cold := "has no watermark"
	if h.found {
		cold = fmt.Sprintf("at height %d (%s watermark)", h.watermark.Height, h.watermark.Kind)
	}
	return fmt.Sprintf("block archive %s, cold store %s, state at height %d", archive, cold, h.state)
}

func describeBinary(b heleveldb.BinaryIdentity) string {
	return fmt.Sprintf("version %q commit %q", b.Version, b.Commit)
}

// expectedBlock is the block the cold store already holds history for, one
// height above the state, because a run committed the block's cold half and
// then stopped before its warm half. The resumed run applies that height
// again, and it must write exactly the same records there: history the
// crashed run wrote and the resumed run does not would never be overwritten,
// and would answer historical queries with no error. The same binary applying
// the same block writes the same records; anything else might not.
//
// The check has two halves because the two facts are known at different
// times. Which binary is running is known at startup, and reconcileHeights
// refuses a different one before anything is fetched. Which block the resumed
// run applies is only known when the feed delivers it, so applyBlock calls
// verify with it, before it opens a batch.
type expectedBlock struct {
	height int64
	hash   []byte

	// heights is what startup found, for the refusal message.
	heights storeHeights
}

// verify refuses a block that is not the one expected. A nil expectation
// accepts every block.
func (e *expectedBlock) verify(height int64, hash []byte) error {
	if e == nil {
		return nil
	}
	if height != e.height {
		return fmt.Errorf(
			"%w: at startup (%v) the cold store held history for block %d with hash %X from a run whose state never committed, "+
				"so the first block applied has to be %d, but the block source delivered %d. Nothing was written for it. "+
				"This is a fault in the block source or in how it was started; restart this binary",
			errReconcile, e.heights, e.height, e.hash, e.height, height)
	}
	if !bytes.Equal(hash, e.hash) {
		return fmt.Errorf(
			"%w: block %d has hash %X, but the cold store already holds history for block %d with hash %X, written by a run whose state "+
				"never committed (at startup: %v). Applying a different block at that height would leave the records only the first block "+
				"wrote, and they would answer historical queries wrongly with no error. Nothing was written for block %d. "+
				"Find out which block is canonical: if the block source is serving the wrong one, point it at a source that serves hash %X "+
				"and restart; if the history at %d is from the wrong block, it cannot be repaired in place -- restore all three stores "+
				"from one backup taken below height %d, or sync again",
			errReconcile, height, hash, e.height, e.hash, e.heights, height, e.hash, e.height, e.height)
	}
	return nil
}

// reconcileStorage reconciles the stores run() opened. A database in one
// store has no cold watermark and is reconciled as it always was, by the
// archive and the state alone. A tiered database is reconciled on all three
// heights, and may come back with the block the first applied block must be.
func reconcileStorage(
	indexerDB tmdb.DB,
	stateHeight int64,
	cold watermarkSource,
	initialHeight int64,
	binary heleveldb.BinaryIdentity,
) (*expectedBlock, error) {
	if cold == nil || !cold.Tiered() {
		return nil, reconcileArchive(indexerDB, stateHeight)
	}

	heights, err := readStoreHeights(indexerDB, stateHeight, cold)
	if err != nil {
		return nil, err
	}
	log.Printf("[sync] %v", heights)

	return reconcileHeights(heights, initialHeight, binary)
}

func readStoreHeights(indexerDB tmdb.DB, stateHeight int64, cold watermarkSource) (storeHeights, error) {
	archive, archived, err := indexerheight.LoadLastKnownHeight(indexerDB)
	if err != nil {
		return storeHeights{}, fmt.Errorf("%w: cannot read how far the block archive goes (state at height %d): %v", errReconcile, stateHeight, err)
	}
	w, found, err := cold.Watermark()
	if err != nil {
		return storeHeights{}, fmt.Errorf("%w: cannot read the cold store's watermark (block archive at height %d, state at height %d): %v",
			errReconcile, archive, stateHeight, err)
	}
	return storeHeights{archive: archive, archived: archived, watermark: w, found: found, state: stateHeight}, nil
}

// reconcileHeights decides whether a tiered database can resume, from the
// block archive's height A, the cold watermark's height C and the state's
// height S. Each block is written in that order -- archive, cold, state --
// and a rollback undoes the state before the cold store, so every point a run
// can stop at satisfies A >= C >= S and A - S <= 1:
//
//	A      C       S    verdict
//	empty  S, S+1  any  resume: a fresh archive, or one from before the marker
//	empty  other   any  refuse: the tiers disagree
//	S      S       S    resume
//	S+1    S       S    resume, applying S+1 again
//	S+1    S+1     S    resume only if the block applied at S+1 is the one the
//	                    cold store holds and this is the binary that wrote it
//	any    < S     any  refuse: history hole at (C, S]
//	any    > S+1   any  refuse: different runs, or a lost rollback half
//	< C    any     any  refuse: the write order was inverted
//	> S+1 or < S        refuse: the archive rule, as for one store
//
// The cold store one height ahead is checked whatever the archive says: an
// empty archive does not make the history at S+1 any less likely to be left
// behind by a different block.
//
// A database where no block has committed has an empty archive, the genesis
// marker at initial_height and the state at initial_height-1, which is the
// first row. The block check is waived for the genesis marker. The records
// at initial_height are genesis state, which every restart writes again, and
// the chain's first block shares their height -- but no block's history is
// among them: a block's flush replaces the marker in the same atomic write as
// its history, so while the marker is there, no block's cold half has
// landed, and there is nothing a different first block could leave behind.
// The same holds when the archive already has the first block, which is a
// crash during that block's flush. The binary check is not waived, because
// another binary's genesis can differ.
func reconcileHeights(h storeHeights, initialHeight int64, binary heleveldb.BinaryIdentity) (*expectedBlock, error) {
	A, C, S := h.archive, h.watermark.Height, h.state

	// The archive rule, unchanged from one store.
	if h.archived && A > S+1 {
		return nil, fmt.Errorf(
			"%w: %v. The block archive is %d heights ahead of the state. Each block is archived just before its history and its state, "+
				"so one height of difference is an interrupted block; more means the stores are not from the same run, and continuing "+
				"would leave a hole in the archive that only surfaces at the end of the sync. Restore all three stores from one backup, or sync again",
			errReconcile, h, A-S)
	}
	if h.archived && A < S {
		return nil, fmt.Errorf(
			"%w: %v. %d block(s) were applied to the state without being archived, so the archive is no longer a contiguous record "+
				"and a later replay would stop at the hole. Restore all three stores from one backup, or sync again",
			errReconcile, h, S-A)
	}

	if !h.found {
		return nil, fmt.Errorf(
			"%w: %v. Every tiered database writes a watermark to its cold store with its genesis state, so this cold store is not the one "+
				"this state was written with, or it has lost its watermark. Check that MANTLEMINT_COLD_DIR names this database's cold store; "+
				"if it does, restore both stores from one backup, or sync again",
			errReconcile, h)
	}

	if h.archived && A < C {
		return nil, fmt.Errorf(
			"%w: %v. The cold store holds history beyond the block archive, but each block is archived before its history is written, "+
				"so the write order was inverted: one of the stores was replaced or restored from a different point than the other. "+
				"Restore all three stores from one backup, or sync again",
			errReconcile, h)
	}
	if C < S {
		return nil, fmt.Errorf(
			"%w: %v. History ends at height %d but the state is at %d, so heights %d to %d have state and no history, and historical "+
				"queries there would be answered wrongly with no error. History is written before state, so no crash leaves this; the cold "+
				"store is older than the state, or from another run. Restore both stores from one backup, or sync again",
			errReconcile, h, C, S, C+1, S)
	}
	if C > S+1 {
		return nil, fmt.Errorf(
			"%w: %v. The cold store is %d heights ahead of the state. History is written at most one block ahead of the state, and a "+
				"rollback undoes the state before the history, so the stores are from different runs, or a rollback's cold half was lost. "+
				"Restore both stores from one backup, or sync again",
			errReconcile, h, C-S)
	}

	if C == S {
		if h.archived && A == S+1 {
			log.Printf("[sync] the archive is one height ahead of the cold store and the state, which is the expected crash window; height %d will be applied again", A)
		}
		return nil, nil
	}

	// C == S+1: the cold store holds history for a block whose state never
	// committed.
	w := h.watermark
	switch w.Kind {
	case heleveldb.WatermarkGenesis:
		if w.Height != initialHeight {
			return nil, fmt.Errorf(
				"%w: %v. The cold store's genesis marker is at height %d, but this genesis document's initial height is %d, "+
					"so the cold store holds genesis state for another chain or another genesis. Check GENESIS_PATH and MANTLEMINT_COLD_DIR",
				errReconcile, h, w.Height, initialHeight)
		}
		if err := sameBinaryWroteGenesis(h, binary); err != nil {
			return nil, err
		}
		log.Printf("[sync] no block has committed yet; the cold store holds genesis state at height %d, written by this binary", w.Height)
		return nil, nil

	case heleveldb.WatermarkBlock:
		if w.Binary != binary {
			return nil, fmt.Errorf(
				"%w: %v. The cold store holds history for block %d (hash %X), written by %s, whose state never committed. "+
					"This binary is %s. A different binary can write a different set of records at that height, and the ones only the first "+
					"binary wrote would survive the resume and answer historical queries wrongly with no error. Restart with %s to finish "+
					"block %d, and switch binaries only after it has committed",
				errReconcile, h, w.Height, w.BlockHash, describeBinary(w.Binary), describeBinary(binary), describeBinary(w.Binary), w.Height)
		}
		log.Printf("[sync] the cold store is one block ahead of the state, at height %d (hash %X); the block applied there has to be the same one", w.Height, w.BlockHash)
		return &expectedBlock{height: w.Height, hash: append([]byte(nil), w.BlockHash...), heights: h}, nil

	default:
		return nil, fmt.Errorf(
			"%w: %v. The cold store is one height ahead of the state, but its watermark was written by a rollback and does not say which "+
				"block or which binary wrote the history at height %d, so a resumed run cannot check that it would write the same records there. "+
				"Restore both stores from one backup taken below height %d, or sync again",
			errReconcile, h, C, C)
	}
}

// sameBinaryWroteGenesis refuses a cold store holding only genesis state that
// another binary wrote.
func sameBinaryWroteGenesis(h storeHeights, binary heleveldb.BinaryIdentity) error {
	if h.watermark.Binary == binary {
		return nil
	}
	return fmt.Errorf(
		"%w: %v. No block has committed, and the cold store holds genesis state written by %s. This binary is %s. "+
			"Genesis is written again on every start until a block commits, and another binary's genesis can differ: the records only one "+
			"of them wrote would survive, in the state and in its history. Restart with %s, or delete the state, the cold store and the "+
			"block archive and start again from genesis; only genesis is lost",
		errReconcile, h, describeBinary(h.watermark.Binary), describeBinary(binary), describeBinary(h.watermark.Binary))
}

// refuseGenesisFromAnotherBinary is the binary check for a database where no
// block has committed, made before the startup genesis flush rather than
// after it. The rest of reconciliation can wait until after that flush,
// because on a database with a committed block it writes nothing. Here it
// writes genesis state again -- current values as well as history -- and a
// different binary's genesis would already have mixed into both by the time
// reconcileHeights refused it.
//
// No block has committed when the state is below the chain's initial height.
// mm.Init re-runs genesis on exactly that condition (its last block height is
// 0), and mantlemint then reports InitialHeight-1 -- or -1, on a database whose
// state store has never been written. Both are below initialHeight, and the
// state is reported as initialHeight-1 either way, which is where it will be
// once genesis has run.
//
// Three cold watermarks can stand beside such a state, and each names the
// binary that wrote the genesis records in the cold store:
//
//   - genesis, at initial_height: written by the genesis flush itself.
//   - block, at initial_height: the first block's cold half committed and its
//     warm half did not. Startup lets only the binary that wrote genesis apply
//     the first block, so the block's binary wrote genesis too.
//   - rolled back, at initial_height-1: the first block was rolled back, by
//     the binary that applied it. The rollback removed that block's history,
//     and with it the genesis history of the keys the block wrote; the rest
//     of genesis is still there. A rolled-back watermark from a build that did
//     not record the binary is refused: nobody can say who wrote genesis.
//
// Anything else is left to reconcileHeights, which refuses it.
func refuseGenesisFromAnotherBinary(indexerDB tmdb.DB, stateHeight, initialHeight int64, cold watermarkSource, binary heleveldb.BinaryIdentity) error {
	if cold == nil || !cold.Tiered() || stateHeight >= initialHeight {
		return nil
	}
	heights, err := readStoreHeights(indexerDB, initialHeight-1, cold)
	if err != nil {
		return err
	}
	if !heights.found {
		return nil
	}
	w := heights.watermark
	switch {
	case w.Kind == heleveldb.WatermarkGenesis:
	case w.Kind == heleveldb.WatermarkBlock && w.Height == initialHeight:
	case w.Kind == heleveldb.WatermarkRolledBack && w.Height == initialHeight-1:
		if w.Binary == (heleveldb.BinaryIdentity{}) {
			return fmt.Errorf(
				"%w: %v. No block has committed: the chain's first block, %d, was rolled back, and the cold store still holds the genesis "+
					"state written before it. The rollback was recorded by a build that did not note which binary wrote that genesis, so "+
					"it cannot be checked against this binary (%s). Genesis is written again on every start until a block commits, and "+
					"another binary's genesis can differ: the records only one of them wrote would survive, in the state and in its history. "+
					"Delete the state, the cold store and the block archive and start again from genesis; only genesis is lost",
				errReconcile, heights, initialHeight, describeBinary(binary))
		}
	default:
		return nil
	}
	return sameBinaryWroteGenesis(heights, binary)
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
	latest compat.Int64

	// validatorReads counts the point reads verification makes, so they can be
	// told apart from every other history read the driver counts.
	validatorReads compat.Uint64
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
		return compat.Join(subscription.Close(), node.Close())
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
