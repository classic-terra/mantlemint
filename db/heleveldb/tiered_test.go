package heleveldb

import (
	"bytes"
	"fmt"
	"sync"
	"testing"

	"github.com/terra-money/mantlemint/lib/compat"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/hld"
	"github.com/terra-money/mantlemint/db/rollbackable"
	"github.com/terra-money/mantlemint/db/safe_batch"
)

var testBinary = BinaryIdentity{Version: "v-test", Commit: "c0ffee"}

// tierDirs is where one tiered store lives, so a test can close it and open
// it again the way a restarted process would.
type tierDirs struct {
	warm, cold string
}

func newTierDirs(t *testing.T) tierDirs {
	return tierDirs{warm: t.TempDir(), cold: t.TempDir()}
}

func openTiered(t *testing.T, dirs tierDirs) *Driver {
	t.Helper()
	d, err := NewLevelDBDriver(&DriverConfig{
		Name:   "test",
		Dir:    dirs.warm,
		Mode:   DriverModeKeySuffixDesc,
		Cold:   &TierConfig{Name: "test", Dir: dirs.cold},
		Binary: testBinary,
	})
	require.NoError(t, err)
	require.True(t, d.Tiered())
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// stack is the storage stack sync.go builds over a driver: the height-limited
// layer and the safe batch on top. Blocks go through it the way the sync loop
// writes them.
type stack struct {
	t       *testing.T
	driver  *Driver
	hldb    *hld.HeightLimitedDB
	batched safe_batch.SafeBatchDBCloser
}

func newStack(t *testing.T, d *Driver) *stack {
	hldb := hld.ApplyHeightLimitedDB(d, &hld.HeightLimitedDBConfig{})
	return &stack{t: t, driver: d, hldb: hldb, batched: safe_batch.NewSafeBatchDB(hldb).(safe_batch.SafeBatchDBCloser)}
}

// flush brackets writes exactly as applyBlock and the startup genesis flush
// do: name the flush, set the write height, open, write, flush.
func (s *stack) flush(height int64, hash []byte, genesis bool, writes func(db tmdb.DB)) (tmdb.Batch, error) {
	s.driver.SetFlushIdentity(height, hash, genesis)
	s.hldb.SetWriteHeight(height)
	s.batched.Open()
	writes(s.batched)
	rollback, err := s.batched.Flush()
	s.hldb.ClearWriteHeight()
	return rollback, err
}

// block applies block height and returns its rollback batch.
func (s *stack) block(height int64) tmdb.Batch {
	s.t.Helper()
	rollback, err := s.flush(height, hashOf(height), false, blockWrites(height))
	require.NoError(s.t, err)
	return rollback
}

func (s *stack) blocks(from, to int64) {
	s.t.Helper()
	for h := from; h <= to; h++ {
		require.NoError(s.t, s.block(h).Close())
	}
}

func hashOf(height int64) []byte {
	return []byte(fmt.Sprintf("hash-of-block-%d", height))
}

// blockWrites is what block height writes: an overwrite of a rotating key, a
// counter every block touches, one key created and the previous block's
// deleted.
func blockWrites(height int64) func(db tmdb.DB) {
	return func(db tmdb.DB) {
		must(db.Set([]byte(fmt.Sprintf("acct-%d", height%3)), []byte(fmt.Sprintf("balance-%d", height))))
		must(db.Set([]byte("counter"), []byte(fmt.Sprintf("%d", height))))
		must(db.Set([]byte(fmt.Sprintf("tmp-%d", height)), []byte("t")))
		must(db.Delete([]byte(fmt.Sprintf("tmp-%d", height-1))))
	}
}

func genesisWrites(db tmdb.DB) {
	must(db.Set([]byte("acct-0"), []byte("genesis")))
	must(db.Set([]byte("params"), []byte("genesis")))
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// tierDump reads every entry of one tier through the handle the driver reads
// it through. Once a decoding layer sits over the cold goleveldb, that handle
// is the layer, so two dumps compare values rather than encodings.
func tierDump(t *testing.T, db tmdb.DB) map[string]string {
	t.Helper()
	it, err := db.Iterator(nil, nil)
	require.NoError(t, err)
	defer it.Close()
	out := map[string]string{}
	for ; it.Valid(); it.Next() {
		out[string(it.Key())] = string(it.Value())
	}
	require.NoError(t, it.Error())
	return out
}

// withoutWatermark drops the watermark from a cold dump, for comparing the
// history itself.
func withoutWatermark(dump map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range dump {
		if k != string(watermarkKey) {
			out[k] = v
		}
	}
	return out
}

func watermarkOf(t *testing.T, d *Driver) Watermark {
	t.Helper()
	w, found, err := d.Watermark()
	require.NoError(t, err)
	require.True(t, found, "no watermark")
	return w
}

func blockWatermark(height int64) Watermark {
	return Watermark{Kind: WatermarkBlock, Height: height, BlockHash: hashOf(height), Binary: testBinary}
}

// --- routing -----------------------------------------------------------------

func TestTwoPathsPutHistoryOnlyInTheColdStore(t *testing.T) {
	d := openTiered(t, newTierDirs(t))
	s := newStack(t, d)
	s.blocks(1, 6)

	warm := tierDump(t, d.session)
	cold := tierDump(t, d.cold)
	require.NotEmpty(t, warm)
	require.NotEmpty(t, cold)
	for k := range warm {
		assert.NotEqual(t, byte(2), k[0], "history key %x in the warm store", k)
	}
	for k := range cold {
		assert.True(t, k[0] == 2 || k == string(watermarkKey), "non-history key %x in the cold store", k)
	}

	// And the store still answers every read as one store would.
	assert.Equal(t, []byte("6"), get(t, d, 0, "counter"))
	assert.Equal(t, []byte("3"), get(t, d, 3, "counter"))
	assert.Equal(t, []byte("balance-4"), get(t, d, 5, "acct-1"))
	assert.True(t, has(t, d, 4, "tmp-4"))
	assert.False(t, has(t, d, 5, "tmp-4"))
	assert.Nil(t, get(t, d, 0, "tmp-5"))

	it, err := d.Iterator(4, []byte("acct-"), []byte("acct.."))
	require.NoError(t, err)
	var got []string
	for ; it.Valid(); it.Next() {
		got = append(got, string(it.Key())+"="+string(it.Value()))
	}
	require.NoError(t, it.Close())
	assert.Equal(t, []string{"acct-0=balance-3", "acct-1=balance-4", "acct-2=balance-2"}, got)
}

func TestTwoPathsServeTipReadsWithTheColdStoreClosed(t *testing.T) {
	d := openTiered(t, newTierDirs(t))
	newStack(t, d).blocks(1, 3)
	require.NoError(t, d.cold.Close())

	assert.Equal(t, []byte("3"), get(t, d, 0, "counter"))
	assert.True(t, has(t, d, 0, "counter"))
	it, err := d.Iterator(0, nil, nil)
	require.NoError(t, err)
	assert.True(t, it.Valid())
	require.NoError(t, it.Close())

	_, err = d.Get(2, []byte("counter"))
	assert.ErrorIs(t, err, ErrHistoryRead)
	assert.ErrorIs(t, err, leveldb.ErrClosed)
}

// With one path the cold store is the warm store, and a block is one
// rollbackable batch over it: one forward batch written in one WriteSync, and
// one rollback batch, as before the split. No watermark is written, because
// there is no second store for it to reconcile.
func TestOnePathCommitsABlockInOneBatch(t *testing.T) {
	for _, options := range []*opt.Options{nil, {}} {
		d, err := NewLevelDBDriver(&DriverConfig{Name: "test", Dir: t.TempDir(), Options: options, Binary: testBinary})
		require.NoError(t, err)
		t.Cleanup(func() { _ = d.Close() })
		require.False(t, d.Tiered())

		d.SetFlushIdentity(100, hashOf(100), false)
		b := NewLevelDBBatch(100, d)
		require.NoError(t, b.Set([]byte("k"), []byte("v")))
		assert.Nil(t, b.cold, "a single store has no second batch")
		rollback := b.RollbackBatch()
		assert.Same(t, b.batch.RollbackBatch, rollback, "the rollback is the one batch's own, not a composite")
		require.NoError(t, b.WriteSync())
		require.NoError(t, b.Close())

		raw := rawEntries(t, d)
		assert.Contains(t, raw, historyKey(d, "k", 100))
		assert.NotContains(t, raw, string(watermarkKey))
		_, found, err := d.Watermark()
		require.NoError(t, err)
		assert.False(t, found)
	}
}

// --- rollback ----------------------------------------------------------------

func TestTheRollbackBatchStillAppliesAfterTheForwardBatchIsClosed(t *testing.T) {
	want := openTiered(t, newTierDirs(t))
	newStack(t, want).blocks(1, 4)

	d := openTiered(t, newTierDirs(t))
	s := newStack(t, d)
	s.blocks(1, 4)
	// SafeBatchDB.Flush has closed block 5's forward batch by now.
	rollback := s.block(5)
	require.NoError(t, rollback.WriteSync())
	require.NoError(t, rollback.Close())

	assert.Equal(t, tierDump(t, want.session), tierDump(t, d.session))
	assert.Equal(t, withoutWatermark(tierDump(t, want.cold)), withoutWatermark(tierDump(t, d.cold)))
	assert.Equal(t, Watermark{Kind: WatermarkRolledBack, Height: 4, Binary: testBinary}, watermarkOf(t, d))
}

func TestAWarmRollbackFailureLeavesColdUntouchedAndIsReported(t *testing.T) {
	dirs := newTierDirs(t)
	d := openTiered(t, dirs)
	s := newStack(t, d)
	s.blocks(1, 4)
	rollback := s.block(5)
	coldBefore := tierDump(t, d.cold)

	require.NoError(t, d.session.Close())
	err := rollback.WriteSync()
	assert.ErrorIs(t, err, leveldb.ErrClosed)
	_ = rollback.Close()

	assert.Equal(t, coldBefore, tierDump(t, d.cold))
	require.NoError(t, d.cold.Close())

	reopened := openTiered(t, dirs)
	assert.Equal(t, []byte("5"), get(t, reopened, 0, "counter"), "warm was not rolled back")
	assert.Equal(t, blockWatermark(5), watermarkOf(t, reopened))
}

// Warm rolled back and cold not is the other state a crash in the middle of a
// rollback leaves: cold one block ahead of warm, which a restart re-applies.
func TestACrashBetweenTheRollbackHalvesLeavesColdOneBlockAhead(t *testing.T) {
	dirs := newTierDirs(t)
	d := openTiered(t, dirs)
	s := newStack(t, d)
	s.blocks(1, 4)
	rollback := s.block(5)

	require.NoError(t, d.cold.Close())
	err := rollback.WriteSync()
	assert.ErrorIs(t, err, leveldb.ErrClosed)
	assert.Contains(t, err.Error(), "warm half was written")
	_ = rollback.Close()
	require.NoError(t, d.session.Close())

	reopened := openTiered(t, dirs)
	assert.Equal(t, []byte("4"), get(t, reopened, 0, "counter"), "warm is at 4")
	assert.Equal(t, blockWatermark(5), watermarkOf(t, reopened), "cold is at 5")
}

// --- crash between the forward halves ----------------------------------------

// crashAtBlock applies blocks 1..height-1 through the running stack, then
// block height, with the warm store failing after the batch has been filled:
// cold commits, warm does not, which is what a crash between the two leaves.
func crashAtBlock(t *testing.T, dirs tierDirs, height int64, hash []byte, writes func(db tmdb.DB)) {
	t.Helper()
	d := openTiered(t, dirs)
	s := newStack(t, d)
	s.blocks(1, height-1)

	d.SetFlushIdentity(height, hash, false)
	s.hldb.SetWriteHeight(height)
	s.batched.Open()
	writes(s.batched)
	require.NoError(t, d.session.Close())
	_, err := s.batched.Flush()
	require.Error(t, err)
	assert.ErrorIs(t, err, leveldb.ErrClosed)
	assert.Contains(t, err.Error(), "cold half was written but the warm half failed")
	require.NoError(t, d.cold.Close())
}

func TestAWarmCommitFailureAfterColdResumesToTheUninterruptedStore(t *testing.T) {
	want := openTiered(t, newTierDirs(t))
	newStack(t, want).blocks(1, 6)

	dirs := newTierDirs(t)
	crashAtBlock(t, dirs, 5, hashOf(5), blockWrites(5))

	d := openTiered(t, dirs)
	assert.Equal(t, blockWatermark(5), watermarkOf(t, d), "cold names the block that did not finish")
	assert.Equal(t, []byte("4"), get(t, d, 0, "counter"), "warm is at the block before")
	assert.Equal(t, []byte("5"), get(t, d, 5, "counter"), "cold already holds block 5's history")

	s := newStack(t, d)
	s.blocks(5, 6)
	assert.Equal(t, tierDump(t, want.session), tierDump(t, d.session))
	assert.Equal(t, tierDump(t, want.cold), tierDump(t, d.cold))
	assert.Equal(t, blockWatermark(6), watermarkOf(t, d))
}

// A resume that applies a different block at the crashed height is the case
// startup has to refuse, because the records only the crashed block wrote
// would survive. This layer's part is to keep the evidence: the watermark
// still names the crashed block, and re-application replaces it with the new
// block's hash.
func TestAResumeWithADifferentBlockAtTheCrashedHeightIsVisibleInTheWatermark(t *testing.T) {
	dirs := newTierDirs(t)
	crashAtBlock(t, dirs, 5, hashOf(5), func(db tmdb.DB) {
		blockWrites(5)(db)
		must(db.Set([]byte("only-in-the-crashed-block"), []byte("x")))
	})

	d := openTiered(t, dirs)
	assert.Equal(t, hashOf(5), watermarkOf(t, d).BlockHash)

	other := []byte("hash-of-a-different-block-5")
	rollback, err := newStack(t, d).flush(5, other, false, blockWrites(5))
	require.NoError(t, err)
	require.NoError(t, rollback.Close())

	assert.Equal(t, Watermark{Kind: WatermarkBlock, Height: 5, BlockHash: other, Binary: testBinary}, watermarkOf(t, d))
	assert.Equal(t, []byte("x"), get(t, d, 5, "only-in-the-crashed-block"),
		"the orphan survives re-application, which is why the hash has to be compared at startup")
}

// --- watermark rules ---------------------------------------------------------

const testInitialHeight = 100

func TestRestartingASyncedDatabaseLeavesTheWatermarkUnchanged(t *testing.T) {
	dirs := newTierDirs(t)
	d := openTiered(t, dirs)
	s := newStack(t, d)
	_, err := s.flush(testInitialHeight, nil, true, genesisWrites)
	require.NoError(t, err)
	s.blocks(testInitialHeight, testInitialHeight+3)
	require.NoError(t, d.Close())

	d = openTiered(t, dirs)
	coldBefore := tierDump(t, d.cold)
	// mm.Init is a no-op on a database that has applied blocks, so the
	// startup flush is empty.
	rollback, err := newStack(t, d).flush(testInitialHeight, nil, true, func(tmdb.DB) {})
	require.NoError(t, err)
	require.NoError(t, rollback.Close())

	assert.Equal(t, blockWatermark(testInitialHeight+3), watermarkOf(t, d))
	assert.Equal(t, coldBefore, tierDump(t, d.cold))
}

func TestTheGenesisFlushWritesTheGenesisMarkerOnlyWhenThereIsNoWatermark(t *testing.T) {
	dirs := newTierDirs(t)
	d := openTiered(t, dirs)
	genesis := Watermark{Kind: WatermarkGenesis, Height: testInitialHeight, Binary: testBinary}

	_, err := newStack(t, d).flush(testInitialHeight, nil, true, genesisWrites)
	require.NoError(t, err)
	assert.Equal(t, genesis, watermarkOf(t, d))
	require.NoError(t, d.Close())

	// No block committed, so mm.Init runs again on restart and writes the same
	// genesis records; the marker stays.
	d = openTiered(t, dirs)
	_, err = newStack(t, d).flush(testInitialHeight, nil, true, genesisWrites)
	require.NoError(t, err)
	assert.Equal(t, genesis, watermarkOf(t, d))

	// The first block shares genesis's height and replaces the marker.
	s := newStack(t, d)
	s.blocks(testInitialHeight, testInitialHeight)
	assert.Equal(t, blockWatermark(testInitialHeight), watermarkOf(t, d))

	// A genesis flush that does write history still leaves a block's watermark.
	_, err = s.flush(testInitialHeight, nil, true, genesisWrites)
	require.NoError(t, err)
	assert.Equal(t, blockWatermark(testInitialHeight), watermarkOf(t, d))
}

// A block that writes no history still moves the state to its height, so it
// has to move the watermark too. Before, a block flush wrote the watermark
// only alongside [2] records, and a block that wrote none left the watermark a
// height behind the state: startup would have reported a history hole at a
// height that has none.
func TestABlockThatWritesNoHistoryStillMovesTheWatermark(t *testing.T) {
	d := openTiered(t, newTierDirs(t))
	s := newStack(t, d)
	s.blocks(1, 4)
	historyBefore := withoutWatermark(tierDump(t, d.cold))

	rollback, err := s.flush(5, hashOf(5), false, func(tmdb.DB) {})
	require.NoError(t, err)

	assert.Equal(t, blockWatermark(5), watermarkOf(t, d))
	assert.Equal(t, historyBefore, withoutWatermark(tierDump(t, d.cold)), "the block wrote no history")

	// Its rollback still takes the watermark back below it.
	require.NoError(t, rollback.WriteSync())
	require.NoError(t, rollback.Close())
	assert.Equal(t, Watermark{Kind: WatermarkRolledBack, Height: 4, Binary: testBinary}, watermarkOf(t, d))
}

// The genesis flush keeps both of its conditions: without history it writes
// no watermark, even on a store that has none.
func TestAnEmptyGenesisFlushWritesNoWatermark(t *testing.T) {
	d := openTiered(t, newTierDirs(t))

	rollback, err := newStack(t, d).flush(testInitialHeight, nil, true, func(tmdb.DB) {})
	require.NoError(t, err)
	require.NoError(t, rollback.Close())

	_, found, err := d.Watermark()
	require.NoError(t, err)
	assert.False(t, found)
}

func TestAFlushThatNamesNoBlockRefusesToWriteEitherTier(t *testing.T) {
	d := openTiered(t, newTierDirs(t))
	s := newStack(t, d)
	s.blocks(1, 2)
	warmBefore, coldBefore := tierDump(t, d.session), tierDump(t, d.cold)

	// An identity for another height is not this batch's.
	d.SetFlushIdentity(99, hashOf(99), false)
	s.hldb.SetWriteHeight(3)
	s.batched.Open()
	blockWrites(3)(s.batched)
	_, err := s.batched.Flush()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SetFlushIdentity")
	s.hldb.ClearWriteHeight()

	assert.Equal(t, warmBefore, tierDump(t, d.session))
	assert.Equal(t, coldBefore, tierDump(t, d.cold))
}

func TestAnIdentityIsUsedByOneBatchOnly(t *testing.T) {
	d := openTiered(t, newTierDirs(t))
	d.SetFlushIdentity(5, hashOf(5), false)
	assert.NotNil(t, NewLevelDBBatch(5, d).identity)
	assert.Nil(t, NewLevelDBBatch(5, d).identity)
}

func TestTheWatermarkRoundTrips(t *testing.T) {
	for _, w := range []Watermark{
		blockWatermark(4_724_002),
		{Kind: WatermarkGenesis, Height: 4_724_001, Binary: testBinary},
		{Kind: WatermarkRolledBack, Height: 4_724_000, Binary: testBinary},
		{Kind: WatermarkBlock, Height: 1, BlockHash: []byte{0}},
	} {
		raw, err := encodeWatermark(w)
		require.NoError(t, err)
		assert.Equal(t, byte(watermarkFormatV1), raw[0])
		got, err := decodeWatermark(raw)
		require.NoError(t, err)
		assert.Equal(t, w, got)
	}
}

func TestAnUnreadableWatermarkIsAnErrorNotAZeroValue(t *testing.T) {
	good, err := encodeWatermark(blockWatermark(10))
	require.NoError(t, err)

	future := append([]byte{watermarkFormatV1 + 1}, good[1:]...)
	unknownKind := append([]byte{good[0], 9}, good[2:]...)
	for name, raw := range map[string][]byte{
		"empty":          {},
		"future format":  future,
		"short":          good[:9],
		"truncated":      good[:len(good)-1],
		"trailing bytes": append(append([]byte{}, good...), 0),
		"unknown kind":   unknownKind,
	} {
		w, err := decodeWatermark(raw)
		assert.ErrorIs(t, err, ErrUnknownWatermark, name)
		assert.Equal(t, Watermark{}, w, name)
	}

	db := tmdb.NewMemDB()
	require.NoError(t, db.Set(watermarkKey, future))
	_, found, err := ReadWatermark(db)
	assert.ErrorIs(t, err, ErrUnknownWatermark)
	assert.Contains(t, err.Error(), "format version 2")
	assert.False(t, found)
}

func TestAWatermarkThatBreaksItsKindsRulesIsNotWritten(t *testing.T) {
	for _, w := range []Watermark{
		{Kind: WatermarkBlock, Height: 5},
		{Kind: WatermarkGenesis, Height: 5, BlockHash: []byte("h")},
		{Kind: WatermarkRolledBack, Height: 5, BlockHash: []byte("h"), Binary: testBinary},
		{Kind: WatermarkRolledBack, Height: 5},
		{Kind: 0, Height: 5},
		{Kind: WatermarkBlock, Height: -1, BlockHash: []byte("h")},
	} {
		_, err := encodeWatermark(w)
		assert.Error(t, err, "%+v", w)
	}
}

// Builds before the rolled-back watermark named its binary wrote it with
// empty binary fields, in the same layout. It still reads, as a rolled-back
// watermark whose binary is unknown; one with a hash still does not.
func TestARolledBackWatermarkWithoutABinaryFromAnEarlierBuildStillReads(t *testing.T) {
	raw := []byte{watermarkFormatV1, byte(WatermarkRolledBack), 0, 0, 0, 0, 0, 0x48, 0x15, 0x20, 0, 0, 0}
	w, err := decodeWatermark(raw)
	require.NoError(t, err)
	assert.Equal(t, Watermark{Kind: WatermarkRolledBack, Height: 4_724_000}, w)

	withHash := []byte{watermarkFormatV1, byte(WatermarkRolledBack), 0, 0, 0, 0, 0, 0x48, 0x15, 0x20, 1, 'h', 0, 0}
	_, err = decodeWatermark(withHash)
	assert.ErrorIs(t, err, ErrUnknownWatermark)
}

func TestNoWatermarkReadsAsAbsent(t *testing.T) {
	_, found, err := ReadWatermark(tmdb.NewMemDB())
	require.NoError(t, err)
	assert.False(t, found)
}

// --- configuration -----------------------------------------------------------

func TestBothTiersOpenWithDurableWrites(t *testing.T) {
	o := durableOptions(nil)
	assert.False(t, o.NoSync)
	assert.Equal(t, opt.GiB, o.BlockCacheCapacity)
	assert.Equal(t, 64*opt.MiB, o.WriteBuffer)
	assert.True(t, o.DisableSeeksCompaction)
	assert.NotNil(t, o.Filter)
	assert.Equal(t, opt.DefaultCompression, o.Compression)

	given := &opt.Options{NoSync: true, WriteBuffer: opt.MiB}
	o = durableOptions(given)
	assert.False(t, o.NoSync, "NoSync would turn every WriteSync into a plain write")
	assert.Equal(t, opt.MiB, o.WriteBuffer)
	assert.True(t, given.NoSync, "the caller's options are not modified")
}

func TestAColdStoreThatCannotBeOpenedClosesTheWarmOne(t *testing.T) {
	dirs := newTierDirs(t)
	openTiered(t, dirs)

	// goleveldb locks its directory, so a second open of the same cold store
	// fails, and must not leave a second warm store open behind it.
	other := t.TempDir()
	_, err := NewLevelDBDriver(&DriverConfig{Name: "test", Dir: other, Cold: &TierConfig{Name: "test", Dir: dirs.cold}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cold store")

	again, err := NewLevelDBDriver(&DriverConfig{Name: "test", Dir: other})
	require.NoError(t, err, "the warm store was left open")
	require.NoError(t, again.Close())
}

func TestClosingATieredDriverClosesBothStoresAndReportsEachError(t *testing.T) {
	d := openTiered(t, newTierDirs(t))
	require.NoError(t, d.session.Close())
	require.NoError(t, d.cold.Close())

	err := d.Close()
	assert.ErrorIs(t, err, leveldb.ErrClosed)
	assert.Contains(t, err.Error(), "warm store")
	assert.Contains(t, err.Error(), "cold store")
}

// --- cold reads during a sync ------------------------------------------------

// coldReads counts every read made of the store beneath it.
type coldReads struct {
	tmdb.DB
	n compat.Uint64
}

func (c *coldReads) Get(key []byte) ([]byte, error) { c.n.Add(1); return c.DB.Get(key) }
func (c *coldReads) Has(key []byte) (bool, error)   { c.n.Add(1); return c.DB.Has(key) }
func (c *coldReads) Iterator(start, end []byte) (tmdb.Iterator, error) {
	c.n.Add(1)
	return c.DB.Iterator(start, end)
}
func (c *coldReads) ReverseIterator(start, end []byte) (tmdb.Iterator, error) {
	c.n.Add(1)
	return c.DB.ReverseIterator(start, end)
}

// The point of the split: applying blocks reads nothing from the cold device.
// History is written without a backup lookup, the watermark is written without
// reading it back, and only the genesis flush looks for an existing watermark,
// once.
func TestApplyingBlocksReadsNothingFromTheColdStore(t *testing.T) {
	d := openTiered(t, newTierDirs(t))
	spy := &coldReads{DB: d.cold}
	d.cold = spy
	s := newStack(t, d)

	_, err := s.flush(testInitialHeight, nil, true, genesisWrites)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), spy.n.Load(), "the genesis flush reads the watermark once")

	before := rollbackable.BackupReads()
	historyBefore := d.HistoryReads()
	readsBefore := spy.n.Load()
	s.blocks(testInitialHeight, testInitialHeight+20)
	after := rollbackable.BackupReads()

	assert.Equal(t, uint64(0), after.ByPrefix[2]-before.ByPrefix[2], "no backup lookup of history")
	assert.Positive(t, after.ByPrefix[0]-before.ByPrefix[0], "the warm backups are still taken")
	assert.Equal(t, readsBefore, spy.n.Load(), "no read of the cold store")
	assert.Equal(t, historyBefore, d.HistoryReads())
}

// --- concurrency -------------------------------------------------------------

func TestHistoricalReadsDuringFlushesPassTheRaceDetector(t *testing.T) {
	d := openTiered(t, newTierDirs(t))
	s := newStack(t, d)
	s.blocks(1, 2)

	const last = 60
	var latest compat.Int64
	latest.Store(2)
	done := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-done:
					return
				default:
				}
				h := latest.Load()
				if h > 1 {
					h = 1 + int64(i+r)%h
				}
				v, err := d.Get(h, []byte("counter"))
				if err != nil {
					errs <- err
					return
				}
				// Heights at or below one that has been flushed are final.
				if !bytes.Equal(v, []byte(fmt.Sprintf("%d", h))) {
					errs <- fmt.Errorf("counter at %d read %q", h, v)
					return
				}
				it, err := d.Iterator(h, nil, nil)
				if err != nil {
					errs <- err
					return
				}
				for ; it.Valid(); it.Next() {
					_ = it.Value()
				}
				_ = it.Close()
			}
		}(r)
	}

	for h := int64(3); h <= last; h++ {
		require.NoError(t, s.block(h).Close())
		latest.Store(h)
	}
	close(done)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
