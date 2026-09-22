package heleveldb

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/coldenc/coldenctest"
)

// dictOne and dictTwo are zstd dictionaries carrying IDs 1 and 2, the only
// kind of dictionary a database with the enveloped cold encoding registers.
var (
	dictOne = coldenctest.Dictionary(1)
	dictTwo = coldenctest.Dictionary(2)
)

// managedConfig is the configuration sync.go builds: topology managed, and a
// cold store only when coldDir is not empty.
func managedConfig(warmDir, coldDir string) *DriverConfig {
	c := &DriverConfig{
		Name:           "test",
		Dir:            warmDir,
		Mode:           DriverModeKeySuffixDesc,
		Binary:         testBinary,
		ManageTopology: true,
	}
	if coldDir != "" {
		c.Cold = &TierConfig{Name: "test", Dir: coldDir}
	}
	return c
}

// openManagedDriver opens a driver the way production does. On success the driver
// is closed when the test ends, unless the test closes it first.
func openManagedDriver(t *testing.T, warmDir, coldDir string) (*Driver, error) {
	t.Helper()
	d, err := NewLevelDBDriver(managedConfig(warmDir, coldDir))
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, nil
}

func mustOpenManaged(t *testing.T, warmDir, coldDir string) *Driver {
	t.Helper()
	d, err := openManagedDriver(t, warmDir, coldDir)
	require.NoError(t, err)
	return d
}

func topologyOf(t *testing.T, d *Driver) Topology {
	t.Helper()
	top, ok := d.Topology()
	require.True(t, ok, "the driver does not manage its topology")
	return top
}

// requireRefused asserts a topology refusal whose message names every one of
// wants.
func requireRefused(t *testing.T, err error, wants ...string) {
	t.Helper()
	require.Error(t, err)
	require.ErrorIs(t, err, ErrTopology, "not a topology refusal: %v", err)
	for _, w := range wants {
		assert.Contains(t, err.Error(), w)
	}
}

// withStore opens the goleveldb at dir/test.db directly, below the driver, so
// a test can inspect or damage it the way an operator's mistake or a crash
// would.
func withStore(t *testing.T, dir string, fn func(db *tmdb.GoLevelDB)) {
	t.Helper()
	db, err := tmdb.NewGoLevelDB("test", dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	fn(db)
}

func storeDump(t *testing.T, dir string) map[string]string {
	t.Helper()
	var out map[string]string
	withStore(t, dir, func(db *tmdb.GoLevelDB) { out = tierDump(t, db) })
	return out
}

// fileTree lists every path under root, or nil when root does not exist.
func fileTree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		out = append(out, path)
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	sort.Strings(out)
	return out
}

func keysWithPrefix(dump map[string]string, prefix []byte) []string {
	var out []string
	for k := range dump {
		if bytes.HasPrefix([]byte(k), prefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// newTieredDatabase creates a tiered database with the production open
// sequence, applies genesis and a few blocks, and closes it.
func newTieredDatabase(t *testing.T) (tierDirs, RunIdentity) {
	t.Helper()
	dirs := newTierDirs(t)
	d := mustOpenManaged(t, dirs.warm, dirs.cold)
	id := topologyOf(t, d).Identity
	s := newStack(t, d)
	_, err := s.flush(1, nil, true, genesisWrites)
	require.NoError(t, err)
	s.blocks(1, 3)
	require.NoError(t, d.Close())
	return dirs, id
}

// newLegacyStore builds a store the way the single-store binary did before
// topology existed -- no topology management, genesis and blocks through the
// same stack sync.go uses -- and closes it.
func newLegacyStore(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	d, err := NewLevelDBDriver(&DriverConfig{Name: "test", Dir: dir, Mode: DriverModeKeySuffixDesc})
	require.NoError(t, err)
	s := newStack(t, d)
	_, err = s.flush(1, nil, true, genesisWrites)
	require.NoError(t, err)
	s.blocks(1, 5)
	require.NoError(t, d.Close())
	return dir
}

// crashBetweenTierWrites makes the named cold-then-warm write stop after its
// cold half, as a crash would, for the rest of the test.
func crashBetweenTierWrites(t *testing.T, stage string, check func()) {
	t.Helper()
	betweenTierWrites = func(s string) error {
		if s != stage {
			return nil
		}
		if check != nil {
			check()
		}
		return errors.New("simulated crash between the cold and warm writes")
	}
	t.Cleanup(func() { betweenTierWrites = nil })
}

// --- a new database ---------------------------------------------------------

func TestAFreshTieredInitWritesBothTopologyRecordsAndTheySurviveReopen(t *testing.T) {
	dirs := newTierDirs(t)
	d := mustOpenManaged(t, dirs.warm, dirs.cold)
	require.True(t, d.Tiered())
	top := topologyOf(t, d)
	assert.Equal(t, LayoutTiered, top.Layout)
	assert.Equal(t, EncodingEnvelopedZstd, top.Encoding)
	assert.NotEqual(t, RunIdentity{}, top.Identity)
	assert.Empty(t, top.Dictionaries)
	require.NoError(t, d.Close())

	warm := storeDump(t, dirs.warm)
	cold := storeDump(t, dirs.cold)
	require.Contains(t, warm, string(warmTopologyKey))
	require.Contains(t, cold, string(coldIdentityKey))
	assert.Len(t, warm, 1, "a new warm store holds only its topology")
	assert.Len(t, cold, 1, "a new cold store holds only its identity")

	wt, err := decodeWarmTopology([]byte(warm[string(warmTopologyKey)]))
	require.NoError(t, err)
	assert.Equal(t, top, wt)
	ci, err := decodeColdIdentity([]byte(cold[string(coldIdentityKey)]))
	require.NoError(t, err)
	assert.Equal(t, coldIdentity{Identity: top.Identity, Encoding: EncodingEnvelopedZstd}, ci)

	again := mustOpenManaged(t, dirs.warm, dirs.cold)
	assert.Equal(t, top, topologyOf(t, again))
}

func TestAFreshSingleStoreRecordsItsLayout(t *testing.T) {
	dir := t.TempDir()
	d := mustOpenManaged(t, dir, "")
	assert.False(t, d.Tiered())
	top := topologyOf(t, d)
	assert.Equal(t, LayoutSingle, top.Layout)
	require.NoError(t, d.Close())

	again := mustOpenManaged(t, dir, "")
	assert.Equal(t, top, topologyOf(t, again))
}

// The check runs when the driver opens, before the genesis flush writes
// anything; if it ran after, every new database would look legacy.
func TestAFreshTieredStartIsNotMisreadAsLegacy(t *testing.T) {
	dirs := newTierDirs(t)
	d := mustOpenManaged(t, dirs.warm, dirs.cold)
	id := topologyOf(t, d).Identity

	// The startup genesis flush, exactly as run() does it.
	s := newStack(t, d)
	_, err := s.flush(1, nil, true, genesisWrites)
	require.NoError(t, err)
	assert.Equal(t, WatermarkGenesis, watermarkOf(t, d).Kind)
	require.NoError(t, d.Close())

	again := mustOpenManaged(t, dirs.warm, dirs.cold)
	top := topologyOf(t, again)
	assert.Equal(t, LayoutTiered, top.Layout)
	assert.Equal(t, id, top.Identity)
	assert.Equal(t, []byte("genesis"), get(t, again, 1, "params"))
	require.NoError(t, again.Close())

	// And it is still recorded as tiered: without its cold store it refuses.
	_, err = openManagedDriver(t, dirs.warm, "")
	requireRefused(t, err, "tiered", coldDirVariable)
}

// --- a crash during init ----------------------------------------------------

func TestACrashBetweenTheColdAndWarmTopologyWritesIsCompletedOnTheNextStart(t *testing.T) {
	dirs := newTierDirs(t)
	crashBetweenTierWrites(t, "init", nil)
	_, err := openManagedDriver(t, dirs.warm, dirs.cold)
	require.Error(t, err)
	betweenTierWrites = nil

	// The crash left cold holding only its identity, and warm empty.
	cold := storeDump(t, dirs.cold)
	require.Equal(t, []string{string(coldIdentityKey)}, keysWithPrefix(cold, nil))
	assert.Empty(t, storeDump(t, dirs.warm))
	ci, err := decodeColdIdentity([]byte(cold[string(coldIdentityKey)]))
	require.NoError(t, err)

	// The next start completes the init with the cold identity.
	d := mustOpenManaged(t, dirs.warm, dirs.cold)
	assert.Equal(t, ci.Identity, topologyOf(t, d).Identity)
	assert.Equal(t, LayoutTiered, topologyOf(t, d).Layout)
	require.NoError(t, d.Close())

	again := mustOpenManaged(t, dirs.warm, dirs.cold)
	assert.Equal(t, ci.Identity, topologyOf(t, again).Identity)
}

func TestACrashedInitWhoseColdStoreHoldsDataIsRefusedAndNotHalfAccepted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   []byte
		value []byte
		wants string
	}{
		{"history", historyKeyBytes("k", 1), []byte{0, 'v'}, "history records"},
		{"watermark", watermarkKey, mustEncodeWatermark(t, blockWatermark(4)), "a cold watermark"},
		{"stray key", []byte{0, 'x'}, []byte("y"), "not tier topology"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dirs := newTierDirs(t)
			crashBetweenTierWrites(t, "init", nil)
			_, err := openManagedDriver(t, dirs.warm, dirs.cold)
			require.Error(t, err)
			betweenTierWrites = nil

			withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) { require.NoError(t, db.SetSync(tc.key, tc.value)) })

			_, err = openManagedDriver(t, dirs.warm, dirs.cold)
			requireRefused(t, err, tc.wants, tierPath(dirs.cold, "test"), coldDirVariable)
			assert.Empty(t, storeDump(t, dirs.warm), "the refused start wrote to the warm store")
		})
	}
}

func historyKeyBytes(key string, height int64) []byte {
	return append(prefixDataWithHeightKey([]byte(key)), serializeHeight(DriverModeKeySuffixDesc, height)...)
}

func mustEncodeWatermark(t *testing.T, w Watermark) []byte {
	b, err := encodeWatermark(w)
	require.NoError(t, err)
	return b
}

func TestAFreshWarmStoreNextToAnEmptyExistingColdStoreInitialises(t *testing.T) {
	dirs := newTierDirs(t)
	withStore(t, dirs.cold, func(*tmdb.GoLevelDB) {})

	d := mustOpenManaged(t, dirs.warm, dirs.cold)
	assert.Equal(t, LayoutTiered, topologyOf(t, d).Layout)
}

func TestAFreshWarmStoreNextToAColdStoreFromAnotherRunIsRefused(t *testing.T) {
	other, _ := newTieredDatabase(t)
	warm := t.TempDir()

	_, err := openManagedDriver(t, warm, other.cold)
	requireRefused(t, err, "is empty, so this is a new database", "history records",
		tierPath(other.cold, "test"), coldDirVariable)
	assert.Empty(t, storeDump(t, warm), "the refused start wrote to the warm store")
}

func TestAFreshWarmStoreNextToFilesThatAreNotADatabaseIsRefused(t *testing.T) {
	dirs := newTierDirs(t)
	coldStore := tierPath(dirs.cold, "test")
	require.NoError(t, os.MkdirAll(coldStore, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(coldStore, "000001.ldb"), []byte("x"), 0o644))

	_, err := openManagedDriver(t, dirs.warm, dirs.cold)
	requireRefused(t, err, "files but no database")
}

// --- invisibility -----------------------------------------------------------

func iterKeys(t *testing.T, d *Driver, height int64, reverse bool) []string {
	t.Helper()
	var it tmdb.Iterator
	var err error
	if reverse {
		it, err = d.ReverseIterator(height, nil, nil)
	} else {
		it, err = d.Iterator(height, nil, nil)
	}
	require.NoError(t, err)
	defer it.Close()
	var keys []string
	for ; it.Valid(); it.Next() {
		keys = append(keys, string(it.Key()))
	}
	return keys
}

func TestTopologyRecordsAreInvisibleToIterationOfApplicationState(t *testing.T) {
	t.Run("single", func(t *testing.T) {
		d := mustOpenManaged(t, t.TempDir(), "")
		require.NotNil(t, rawEntries(t, d)[string(warmTopologyKey)])
		setAt(t, d, 10, "a", "1")
		for _, h := range []int64{0, 10} {
			assert.Equal(t, []string{"a"}, iterKeys(t, d, h, false), "height %d", h)
			assert.Equal(t, []string{"a"}, iterKeys(t, d, h, true), "height %d", h)
		}
	})
	t.Run("tiered", func(t *testing.T) {
		dirs := newTierDirs(t)
		d := mustOpenManaged(t, dirs.warm, dirs.cold)
		require.NoError(t, d.AddDictionary(1, dictOne))
		s := newStack(t, d)
		s.blocks(1, 2)
		want := []string{"acct-1", "acct-2", "counter", "tmp-2"}
		for _, h := range []int64{0, 2} {
			assert.Equal(t, want, iterKeys(t, d, h, false), "height %d", h)
		}
		assert.Equal(t, []string{"tmp-2", "counter", "acct-2", "acct-1"}, iterKeys(t, d, 2, true))
	})
}

// --- legacy single stores ---------------------------------------------------

func TestALegacyStoreIsRecordedAsSingleOnFirstOpenAndAColdPathIsThenRefused(t *testing.T) {
	dir := newLegacyStore(t)
	before := storeDump(t, dir)
	require.NotEmpty(t, keysWithPrefix(before, cDataWithHeightPrefix))
	require.Empty(t, keysWithPrefix(before, cTopologyPrefix))

	d := mustOpenManaged(t, dir, "")
	assert.False(t, d.Tiered())
	assert.Equal(t, LayoutSingle, topologyOf(t, d).Layout)
	assert.Equal(t, []byte("5"), get(t, d, 0, "counter"))
	assert.Equal(t, []byte("3"), get(t, d, 3, "counter"))
	require.NoError(t, d.Close())

	// The record is the only change to the store.
	after := storeDump(t, dir)
	require.Contains(t, after, string(warmTopologyKey))
	delete(after, string(warmTopologyKey))
	assert.Equal(t, before, after)

	coldParent := t.TempDir()
	cold := filepath.Join(coldParent, "cold")
	_, err := openManagedDriver(t, dir, cold)
	requireRefused(t, err, "single-store layout", "cannot be split", coldDirVariable+"="+cold, "Unset "+coldDirVariable)
	assert.Nil(t, fileTree(t, cold), "the refused start created files on the cold path")
}

func TestALegacyStoreFirstOpenedWithAColdPathIsRefusedAndStaysSingle(t *testing.T) {
	dir := newLegacyStore(t)
	coldParent := t.TempDir()

	_, err := openManagedDriver(t, dir, coldParent)
	requireRefused(t, err, "written by a binary that kept everything in one store", coldDirVariable)
	assert.Equal(t, []string{coldParent}, fileTree(t, coldParent), "the refused start created files on the cold path")

	// Recorded as a single store, which it is, even though the start was refused.
	d := mustOpenManaged(t, dir, "")
	assert.Equal(t, LayoutSingle, topologyOf(t, d).Layout)
}

// A warm store written by the two-tier driver before topology was recorded
// holds state and no history. Recording it as a single store would let it run
// without its history.
func TestAWarmStoreWithStateButNoHistoryOrTopologyIsRefused(t *testing.T) {
	dirs := newTierDirs(t)
	d := openTiered(t, dirs) // unmanaged, as the two-tier binary before this one opened it
	newStack(t, d).blocks(1, 3)
	require.NoError(t, d.Close())

	for _, coldDir := range []string{"", dirs.cold} {
		_, err := openManagedDriver(t, dirs.warm, coldDir)
		requireRefused(t, err, "holds state but no history and no topology record", tierPath(dirs.warm, "test"))
	}
	assert.Empty(t, keysWithPrefix(storeDump(t, dirs.warm), cTopologyPrefix))
}

// --- a cold store where the warm store should be -----------------------------

// MANTLEMINT_HOME pointed at the cold store's directory, MANTLEMINT_COLD_DIR
// unset. Adopting the cold store as a legacy single store (it has keys, history
// and no warm topology record) would let the genesis flush write unenveloped
// history into it, which the cold encoding later misreads.
func TestAColdStoreOpenedAsTheWarmPathIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) string
	}{
		{"a tiered database's cold store", func(t *testing.T) string {
			dirs, _ := newTieredDatabase(t)
			return dirs.cold
		}},
		{"the cold store of a new database that holds only its identity", func(t *testing.T) string {
			dirs := newTierDirs(t)
			require.NoError(t, mustOpenManaged(t, dirs.warm, dirs.cold).Close())
			return dirs.cold
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cold := tc.setup(t)
			before := storeDump(t, cold)
			require.Empty(t, keysWithPrefix(before, cCurrentDataPrefix))

			_, err := openManagedDriver(t, cold, "")
			requireRefused(t, err, tierPath(cold, "test"), "it is the cold store of a two-store database",
				homeVariable, coldDirVariable+" is not set", "Nothing was written")
			assert.Equal(t, before, storeDump(t, cold), "the refused start wrote to the cold store")
		})
	}
}

func TestSwappedWarmAndColdDirectoriesAreRefusedAndBothStoresAreUnchanged(t *testing.T) {
	dirs, _ := newTieredDatabase(t)
	warmBefore, coldBefore := storeDump(t, dirs.warm), storeDump(t, dirs.cold)
	warmFiles := fileTree(t, dirs.warm)

	_, err := openManagedDriver(t, dirs.cold, dirs.warm)
	requireRefused(t, err, tierPath(dirs.cold, "test"), "it is the cold store of a two-store database",
		coldDirVariable+" is "+dirs.warm, "Nothing was written")
	assert.Equal(t, warmFiles, fileTree(t, dirs.warm), "the refused start touched the store named as cold")
	assert.Equal(t, coldBefore, storeDump(t, dirs.cold), "the refused start wrote to the cold store")
	assert.Equal(t, warmBefore, storeDump(t, dirs.warm), "the refused start wrote to the warm store")

	// The pair still opens the right way round.
	require.NoError(t, mustOpenManaged(t, dirs.warm, dirs.cold).Close())
}

// A cold store an earlier, misconfigured start opened as the warm store holds
// records no cold store holds. It is refused, not adopted, whichever way it is
// opened.
func TestAColdStoreHoldingWarmOnlyRecordsIsRefused(t *testing.T) {
	single, err := encodeWarmTopology(Topology{Layout: LayoutSingle, Encoding: EncodingRaw})
	require.NoError(t, err)
	for _, tc := range []struct {
		name, holds string
		key, value  []byte
	}{
		{"a warm topology record", "a warm topology record", warmTopologyKey, single},
		{"a current value", "current state ([0] records)", prefixCurrentDataKey([]byte("params")), []byte{0, 'x'}},
		{"an iterator index entry", "an iterator index ([1] records)", prefixKeysForIteratorKey([]byte("params")), []byte{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dirs, _ := newTieredDatabase(t)
			withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) { require.NoError(t, db.SetSync(tc.key, tc.value)) })
			before := storeDump(t, dirs.cold)

			_, err := openManagedDriver(t, dirs.warm, dirs.cold)
			requireRefused(t, err, "the cold store "+tierPath(dirs.cold, "test"), "holds "+tc.holds,
				"which a cold store never holds", homeVariable)

			_, err = OpenHistoryReadOnly(dirs.cold, "test")
			requireRefused(t, err, "holds "+tc.holds, "which a cold store never holds")

			_, err = openManagedDriver(t, dirs.cold, "")
			requireRefused(t, err, tierPath(dirs.cold, "test"), "a cold identity record")
			assert.Equal(t, before, storeDump(t, dirs.cold), "a refused start wrote to the cold store")
		})
	}
}

// --- mismatched pairs -------------------------------------------------------

func TestATieredWarmStoreWithoutAColdPathIsRefusedNamingTheVariable(t *testing.T) {
	dirs, id := newTieredDatabase(t)
	_, err := openManagedDriver(t, dirs.warm, "")
	requireRefused(t, err, "records a tiered layout", id.String(), coldDirVariable+" is not set", "Set "+coldDirVariable)
}

func TestATieredWarmStoreWithAMissingOrEmptyColdDirectoryIsRefusedAndNothingIsCreated(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) string
	}{
		{"missing directory", func(t *testing.T) string { return filepath.Join(t.TempDir(), "gone") }},
		{"empty directory", func(t *testing.T) string { return t.TempDir() }},
		{"empty store directory", func(t *testing.T) string {
			dir := t.TempDir()
			require.NoError(t, os.Mkdir(tierPath(dir, "test"), 0o755))
			return dir
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dirs, id := newTieredDatabase(t)
			cold := tc.setup(t)
			before := fileTree(t, cold)

			_, err := openManagedDriver(t, dirs.warm, cold)
			requireRefused(t, err, "records a tiered layout", id.String(), "there is no cold store",
				tierPath(cold, "test"), coldDirVariable+"="+cold, "Nothing was created")
			assert.Equal(t, before, fileTree(t, cold), "the refused start created files on the cold path")
		})
	}
}

func TestATieredWarmStoreWhoseColdPathHoldsFilesButNoDatabaseIsRefused(t *testing.T) {
	dirs, _ := newTieredDatabase(t)
	cold := t.TempDir()
	require.NoError(t, os.Mkdir(tierPath(cold, "test"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tierPath(cold, "test"), "000005.ldb"), []byte("x"), 0o644))

	_, err := openManagedDriver(t, dirs.warm, cold)
	requireRefused(t, err, "holds files but no database")
}

func TestASingleStoreWithAColdPathIsRefused(t *testing.T) {
	dir := t.TempDir()
	d := mustOpenManaged(t, dir, "")
	setAt(t, d, 1, "a", "1")
	require.NoError(t, d.Close())

	cold := t.TempDir()
	_, err := openManagedDriver(t, dir, cold)
	requireRefused(t, err, "records a single-store layout", "cannot be split", coldDirVariable+"="+cold)
	assert.Equal(t, []string{cold}, fileTree(t, cold), "the refused start created files on the cold path")
}

func TestAColdStoreFromAnotherRunIsRefusedNamingBothIdentities(t *testing.T) {
	mine, myID := newTieredDatabase(t)
	theirs, theirID := newTieredDatabase(t)
	require.NotEqual(t, myID, theirID)

	_, err := openManagedDriver(t, mine.warm, theirs.cold)
	requireRefused(t, err, "belongs to run "+theirID.String(), "belongs to run "+myID.String(),
		"were not created together", coldDirVariable)
}

func TestAColdStoreWithoutAnIdentityIsRefused(t *testing.T) {
	dirs, id := newTieredDatabase(t)
	withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) { require.NoError(t, db.DeleteSync(coldIdentityKey)) })

	_, err := openManagedDriver(t, dirs.warm, dirs.cold)
	requireRefused(t, err, "holds no identity record", id.String())
}

func rewriteColdIdentity(t *testing.T, dir string, fn func(c *coldIdentity)) {
	withStore(t, dir, func(db *tmdb.GoLevelDB) {
		raw, err := db.Get(coldIdentityKey)
		require.NoError(t, err)
		c, err := decodeColdIdentity(raw)
		require.NoError(t, err)
		fn(&c)
		require.NoError(t, db.SetSync(coldIdentityKey, encodeColdIdentity(c)))
	})
}

func rewriteWarmTopology(t *testing.T, dir string, fn func(top *Topology)) {
	withStore(t, dir, func(db *tmdb.GoLevelDB) {
		raw, err := db.Get(warmTopologyKey)
		require.NoError(t, err)
		top, err := decodeWarmTopology(raw)
		require.NoError(t, err)
		fn(&top)
		encoded, err := encodeWarmTopology(top)
		require.NoError(t, err)
		require.NoError(t, db.SetSync(warmTopologyKey, encoded))
	})
}

func TestWarmAndColdThatDisagreeOnTheEncodingVersionAreRefusedNamingBoth(t *testing.T) {
	dirs, _ := newTieredDatabase(t)
	rewriteColdIdentity(t, dirs.cold, func(c *coldIdentity) { c.Encoding = EncodingRaw })

	_, err := openManagedDriver(t, dirs.warm, dirs.cold)
	requireRefused(t, err, "records cold encoding version 1 (enveloped zstd)", "records version 0 (raw values)", "disagree",
		tierPath(dirs.warm, "test"), tierPath(dirs.cold, "test"))
}

func TestAnUnknownEncodingVersionIsRefusedNamingIt(t *testing.T) {
	t.Run("tiered", func(t *testing.T) {
		dirs, _ := newTieredDatabase(t)
		rewriteColdIdentity(t, dirs.cold, func(c *coldIdentity) { c.Encoding = 7 })
		rewriteWarmTopology(t, dirs.warm, func(top *Topology) { top.Encoding = 7 })

		_, err := openManagedDriver(t, dirs.warm, dirs.cold)
		requireRefused(t, err, "encoding version 7, which this binary does not know", "reads encoding version 7")
	})
	t.Run("single", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, mustOpenManaged(t, dir, "").Close())
		rewriteWarmTopology(t, dir, func(top *Topology) { top.Encoding = 9 })

		_, err := openManagedDriver(t, dir, "")
		requireRefused(t, err, "encoding version 9, which this binary does not know")
	})
	t.Run("half-finished init", func(t *testing.T) {
		dirs := newTierDirs(t)
		crashBetweenTierWrites(t, "init", nil)
		_, err := openManagedDriver(t, dirs.warm, dirs.cold)
		require.Error(t, err)
		betweenTierWrites = nil
		rewriteColdIdentity(t, dirs.cold, func(c *coldIdentity) { c.Encoding = 4 })

		_, err = openManagedDriver(t, dirs.warm, dirs.cold)
		requireRefused(t, err, "encoding version 4, which this binary does not know")
		assert.Empty(t, storeDump(t, dirs.warm))
	})
}

func TestAnUnknownTopologyRecordFormatIsRefusedNamingIt(t *testing.T) {
	t.Run("warm", func(t *testing.T) {
		dirs, _ := newTieredDatabase(t)
		withStore(t, dirs.warm, func(db *tmdb.GoLevelDB) {
			raw, err := db.Get(warmTopologyKey)
			require.NoError(t, err)
			raw[0] = 2
			require.NoError(t, db.SetSync(warmTopologyKey, raw))
		})
		_, err := openManagedDriver(t, dirs.warm, dirs.cold)
		requireRefused(t, err, "format version 2", tierPath(dirs.warm, "test"))
	})
	t.Run("cold", func(t *testing.T) {
		dirs, _ := newTieredDatabase(t)
		withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) {
			raw, err := db.Get(coldIdentityKey)
			require.NoError(t, err)
			raw[0] = 9
			require.NoError(t, db.SetSync(coldIdentityKey, raw))
		})
		_, err := openManagedDriver(t, dirs.warm, dirs.cold)
		requireRefused(t, err, "format version 9", tierPath(dirs.cold, "test"))
	})
	t.Run("unknown layout", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, mustOpenManaged(t, dir, "").Close())
		withStore(t, dir, func(db *tmdb.GoLevelDB) {
			raw, err := db.Get(warmTopologyKey)
			require.NoError(t, err)
			raw[1] = 3
			require.NoError(t, db.SetSync(warmTopologyKey, raw))
		})
		_, err := openManagedDriver(t, dir, "")
		requireRefused(t, err, "layout 3")
	})
}

func TestTopologyRecordsRoundTripAndRejectDamage(t *testing.T) {
	top := Topology{
		Layout:   LayoutTiered,
		Identity: RunIdentity{1, 2, 3},
		Encoding: EncodingRaw,
		Dictionaries: []DictionaryEntry{
			{ID: 1, Digest: sha256.Sum256([]byte("a"))},
			{ID: 3, Digest: sha256.Sum256([]byte("b"))},
		},
	}
	raw, err := encodeWarmTopology(top)
	require.NoError(t, err)
	assert.Equal(t, byte(topologyFormatV1), raw[0])
	got, err := decodeWarmTopology(raw)
	require.NoError(t, err)
	assert.Equal(t, top, got)

	for name, damaged := range map[string][]byte{
		"empty":          {},
		"truncated":      raw[:10],
		"trailing bytes": append(append([]byte{}, raw...), 0),
		"short entries":  raw[:len(raw)-1],
	} {
		_, err := decodeWarmTopology(damaged)
		assert.Error(t, err, name)
	}

	_, err = encodeWarmTopology(Topology{Layout: LayoutSingle, Dictionaries: top.Dictionaries})
	assert.Error(t, err, "a single store has no cold dictionaries")
	_, err = encodeWarmTopology(Topology{Layout: LayoutTiered, Dictionaries: []DictionaryEntry{{ID: 2}, {ID: 1}}})
	assert.Error(t, err, "out of order")
	_, err = encodeWarmTopology(Topology{Layout: LayoutTiered, Dictionaries: []DictionaryEntry{{ID: 0}}})
	assert.Error(t, err, "ID 0")

	c := coldIdentity{Identity: RunIdentity{9}, Encoding: 1}
	gotC, err := decodeColdIdentity(encodeColdIdentity(c))
	require.NoError(t, err)
	assert.Equal(t, c, gotC)
	_, err = decodeColdIdentity(encodeColdIdentity(c)[:5])
	assert.Error(t, err)

	_, err = decodeColdDictionary([]byte{topologyFormatV1})
	assert.Error(t, err, "an empty dictionary")
	_, err = decodeColdDictionary([]byte{2, 'x'})
	assert.Error(t, err, "an unknown format")
}

func TestTopologyKeysDoNotCollideWithTheWatermark(t *testing.T) {
	keys := [][]byte{warmTopologyKey, coldIdentityKey, coldDictionaryKey(1), watermarkKey}
	for i, a := range keys {
		assert.Equal(t, byte(5), a[0])
		for j, b := range keys {
			if i != j {
				assert.False(t, bytes.HasPrefix(a, b), "%q is a prefix of %q", b, a)
			}
		}
	}
	_, ok := isColdDictionaryKey(watermarkKey)
	assert.False(t, ok)
}

// --- dictionaries -----------------------------------------------------------

func TestTheDictionaryRegistryRoundTripsInBothTiers(t *testing.T) {
	dirs := newTierDirs(t)
	d := mustOpenManaged(t, dirs.warm, dirs.cold)
	require.NoError(t, d.AddDictionary(2, dictTwo))
	require.NoError(t, d.AddDictionary(1, dictOne))
	require.NoError(t, d.Close())

	want := []Dictionary{{ID: 1, Bytes: dictOne}, {ID: 2, Bytes: dictTwo}}
	again := mustOpenManaged(t, dirs.warm, dirs.cold)
	got, err := again.Dictionaries()
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Equal(t, []DictionaryEntry{
		{ID: 1, Digest: sha256.Sum256(dictOne)},
		{ID: 2, Digest: sha256.Sum256(dictTwo)},
	}, topologyOf(t, again).Dictionaries)
	require.NoError(t, again.Close())

	// The cold store holds every dictionary in full, so it decodes alone.
	withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) {
		got, err := readColdDictionaries(db, dirs.cold)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}

func TestADictionaryIsWrittenToTheColdStoreBeforeTheWarmRegistry(t *testing.T) {
	dirs := newTierDirs(t)
	d := mustOpenManaged(t, dirs.warm, dirs.cold)

	var coldHadIt, warmHadIt bool
	crashBetweenTierWrites(t, "dictionary", func() {
		raw, err := d.cold.Get(coldDictionaryKey(1))
		require.NoError(t, err)
		coldHadIt = raw != nil
		raw, err = d.session.Get(warmTopologyKey)
		require.NoError(t, err)
		top, err := decodeWarmTopology(raw)
		require.NoError(t, err)
		warmHadIt = len(top.Dictionaries) > 0
	})
	require.Error(t, d.AddDictionary(1, dictOne))
	betweenTierWrites = nil
	assert.True(t, coldHadIt, "the cold store did not hold the dictionary when the warm write was due")
	assert.False(t, warmHadIt, "the warm store registered the dictionary before the cold store held it")
	require.NoError(t, d.Close())

	// The crash left a dictionary the warm store never registered, so no
	// value was ever compressed with it. The next start completes the
	// registration, and compresses with it.
	again := mustOpenManaged(t, dirs.warm, dirs.cold)
	assert.Equal(t, []DictionaryEntry{{ID: 1, Digest: sha256.Sum256(dictOne)}}, topologyOf(t, again).Dictionaries)
	s := newStack(t, again)
	_, err := s.flush(1, nil, true, stateWrites(0, 20, 1<<10))
	require.NoError(t, err)
	require.NoError(t, again.Close())

	// The completion is on disk: the start after it finds the stores agreeing.
	third := mustOpenManaged(t, dirs.warm, dirs.cold)
	got, err := third.Dictionaries()
	require.NoError(t, err)
	assert.Equal(t, []Dictionary{{ID: 1, Bytes: dictOne}}, got)
	require.NoError(t, third.Close())
	withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) {
		history := rawHistory(t, db)
		require.Len(t, history, 20)
		for k, v := range history {
			assert.Equal(t, uint32(1), frameDictionaryID(t, v), "record %x", k)
		}
	})
}

// Only the shape a crash inside AddDictionary leaves is completed: one
// dictionary above every registered ID, that loads under its own ID, next to
// registries that otherwise agree. Every other disagreement is still refused,
// and the warm store is left as it was.
func TestOnlyAnInterruptedRegistrationIsCompletedAndEveryOtherDisagreementIsRefused(t *testing.T) {
	setup := func(t *testing.T) tierDirs {
		dirs := newTierDirs(t)
		d := mustOpenManaged(t, dirs.warm, dirs.cold)
		require.NoError(t, d.AddDictionary(2, dictTwo))
		require.NoError(t, d.Close())
		return dirs
	}
	coldOnly := func(t *testing.T, dirs tierDirs, id uint32, dict []byte) {
		withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) {
			require.NoError(t, db.SetSync(coldDictionaryKey(id), encodeColdDictionary(dict)))
		})
	}
	refusedAndUntouched := func(t *testing.T, dirs tierDirs, wants ...string) {
		before := storeDump(t, dirs.warm)
		_, err := openManagedDriver(t, dirs.warm, dirs.cold)
		requireRefused(t, err, wants...)
		assert.Equal(t, before, storeDump(t, dirs.warm), "a refused open changed the warm store")
	}

	t.Run("the tail of a registration is completed", func(t *testing.T) {
		dirs := setup(t)
		coldOnly(t, dirs, 3, coldenctest.Dictionary(3))
		d := mustOpenManaged(t, dirs.warm, dirs.cold)
		ids := []uint32{}
		for _, e := range topologyOf(t, d).Dictionaries {
			ids = append(ids, e.ID)
		}
		assert.Equal(t, []uint32{2, 3}, ids)
	})
	t.Run("a cold-only ID below a registered one", func(t *testing.T) {
		dirs := setup(t)
		coldOnly(t, dirs, 1, dictOne)
		refusedAndUntouched(t, dirs, "in the cold store but not registered in the warm store: IDs 1")
	})
	t.Run("two cold-only IDs", func(t *testing.T) {
		dirs := setup(t)
		coldOnly(t, dirs, 3, coldenctest.Dictionary(3))
		coldOnly(t, dirs, 4, coldenctest.Dictionary(4))
		refusedAndUntouched(t, dirs, "in the cold store but not registered in the warm store: IDs 3, 4")
	})
	t.Run("a cold-only record that is not a dictionary", func(t *testing.T) {
		dirs := setup(t)
		coldOnly(t, dirs, 3, []byte("not a dictionary"))
		refusedAndUntouched(t, dirs, "IDs 3")
	})
	t.Run("a cold-only dictionary carrying another ID", func(t *testing.T) {
		dirs := setup(t)
		coldOnly(t, dirs, 3, coldenctest.Dictionary(5))
		refusedAndUntouched(t, dirs, "IDs 3")
	})
	t.Run("a tail next to another disagreement", func(t *testing.T) {
		dirs := setup(t)
		coldOnly(t, dirs, 2, []byte("other"))
		coldOnly(t, dirs, 3, coldenctest.Dictionary(3))
		refusedAndUntouched(t, dirs, "registered with different bytes in the two stores: IDs 2", "IDs 3")
	})
}

func TestDictionaryRegistriesThatDisagreeAreRefusedNamingTheIDs(t *testing.T) {
	setup := func(t *testing.T) tierDirs {
		dirs := newTierDirs(t)
		d := mustOpenManaged(t, dirs.warm, dirs.cold)
		require.NoError(t, d.AddDictionary(1, dictOne))
		require.NoError(t, d.AddDictionary(2, dictTwo))
		require.NoError(t, d.Close())
		return dirs
	}
	t.Run("different bytes", func(t *testing.T) {
		dirs := setup(t)
		withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) {
			require.NoError(t, db.SetSync(coldDictionaryKey(2), encodeColdDictionary([]byte("other"))))
		})
		_, err := openManagedDriver(t, dirs.warm, dirs.cold)
		requireRefused(t, err, "registered with different bytes in the two stores: IDs 2")
	})
	t.Run("missing from cold", func(t *testing.T) {
		dirs := setup(t)
		withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) { require.NoError(t, db.DeleteSync(coldDictionaryKey(1))) })
		_, err := openManagedDriver(t, dirs.warm, dirs.cold)
		requireRefused(t, err, "registered in the warm store but missing from the cold store: IDs 1")
	})
	t.Run("unreadable in cold", func(t *testing.T) {
		dirs := setup(t)
		withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) { require.NoError(t, db.SetSync(coldDictionaryKey(1), []byte{7, 'x'})) })
		_, err := openManagedDriver(t, dirs.warm, dirs.cold)
		requireRefused(t, err, "dictionary 1", "format version 7")
	})
}

func TestADictionaryThatCannotBeRegisteredIsRefused(t *testing.T) {
	dirs := newTierDirs(t)
	d := mustOpenManaged(t, dirs.warm, dirs.cold)
	require.NoError(t, d.AddDictionary(1, dictOne))

	assert.Error(t, d.AddDictionary(0, []byte("x")), "ID 0 means no dictionary")
	assert.Error(t, d.AddDictionary(2, nil), "empty")
	err := d.AddDictionary(1, coldenctest.Dictionary(1))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already registered")

	single := mustOpenManaged(t, t.TempDir(), "")
	err = single.AddDictionary(1, []byte("x"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "single store")

	assert.Error(t, newTestDriver(t).AddDictionary(1, []byte("x")), "an unmanaged driver has no registry")
}

// --- the gate ---------------------------------------------------------------

func TestWithoutTopologyManagementNoRecordIsWritten(t *testing.T) {
	d := newTestDriver(t)
	setAt(t, d, 1, "a", "1")
	_, ok := d.Topology()
	assert.False(t, ok)
	assert.Empty(t, keysWithPrefix(rawEntries(t, d), cTopologyPrefix))

	dirs := newTierDirs(t)
	tiered := openTiered(t, dirs)
	newStack(t, tiered).blocks(1, 2)
	assert.Empty(t, keysWithPrefix(tierDump(t, tiered.session), cTopologyPrefix))
	assert.Equal(t, []string{string(watermarkKey)}, keysWithPrefix(tierDump(t, tiered.cold), cTopologyPrefix))
}
