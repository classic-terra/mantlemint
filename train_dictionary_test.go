package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/opt"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/config"
	"github.com/terra-money/mantlemint/db/coldenc"
	"github.com/terra-money/mantlemint/db/coldenc/coldenctest"
	"github.com/terra-money/mantlemint/db/heleveldb"
)

const trainDBName = "mantlemint"

// trainDB locates a database made for these tests: a warm store under home,
// and a cold store under cold when it has one.
type trainDB struct {
	home, cold string
}

func (d trainDB) config() config.Config {
	return config.Config{Home: d.home, MantlemintDB: trainDBName, ColdDir: d.cold}
}

// newTrainDB creates a database the way the node does: two stores when tiered,
// one otherwise, with the initial dictionary in initDict when it is not empty.
func newTrainDB(t *testing.T, tiered bool, initDict []byte) trainDB {
	t.Helper()
	d := trainDB{home: t.TempDir()}
	if tiered {
		d.cold = t.TempDir()
	}
	cfg := d.config()
	if initDict != nil {
		cfg.ColdInitDict = filepath.Join(t.TempDir(), "init.dict")
		require.NoError(t, os.WriteFile(cfg.ColdInitDict, initDict, 0o644))
	}
	ldb, err := openDatabase(cfg)
	require.NoError(t, err)
	require.NoError(t, ldb.Close())
	return d
}

// writeHistory opens the database as the node does, commits one block at
// height that writes n state values, and closes it again, as a stopped node
// is. It returns what it wrote.
func writeHistory(t *testing.T, d trainDB, height int64, n int, value func(i int) []byte) map[string][]byte {
	t.Helper()
	ldb, err := openDatabase(d.config())
	require.NoError(t, err)
	if ldb.Tiered() {
		ldb.SetFlushIdentity(height, testHash(height), false)
	}
	written := map[string][]byte{}
	b := heleveldb.NewLevelDBBatch(height, ldb)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("block-%d/state-%04d", height, i)
		written[key] = value(i)
		require.NoError(t, b.Set([]byte(key), written[key]))
	}
	require.NoError(t, b.WriteSync())
	require.NoError(t, b.Close())
	require.NoError(t, ldb.Close())
	return written
}

func stateValues(seed int64) func(i int) []byte {
	return func(i int) []byte { return coldenctest.Value(seed+int64(i), 300) }
}

// runTrain runs the subcommand with the node's variables unset, so only args
// say where the database is.
func runTrain(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("MANTLEMINT_HOME", "")
	t.Setenv("MANTLEMINT_DB", "")
	t.Setenv("MANTLEMINT_COLD_DIR", "")
	var stdout, stderr bytes.Buffer
	code := trainDictionaryMain(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func (d trainDB) args(extra ...string) []string {
	a := []string{"-home", d.home, "-db", trainDBName}
	if d.cold != "" {
		a = append(a, "-cold-dir", d.cold)
	}
	return append(a, extra...)
}

func registered(t *testing.T, d trainDB) []uint32 {
	t.Helper()
	top, found, err := heleveldb.ReadTopology(d.home, trainDBName)
	require.NoError(t, err)
	require.True(t, found)
	ids := []uint32{}
	for _, e := range top.Dictionaries {
		ids = append(ids, e.ID)
	}
	return ids
}

// openColdAlone opens the cold store read-only, below the driver and without
// the warm store, the way someone holding only the cold device would.
func openColdAlone(t *testing.T, cold string) *tmdb.GoLevelDB {
	t.Helper()
	db, err := tmdb.NewGoLevelDBWithOpts(trainDBName, cold, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// coldDictionaries reads the dictionaries the cold store holds under
// [5]"dictionary/"<id BE32>, each record a format byte and the dictionary.
func coldDictionaries(t *testing.T, cold tmdb.DB) []coldenc.Dictionary {
	t.Helper()
	prefix := append([]byte{5}, "dictionary/"...)
	it, err := cold.Iterator(prefix, append(append([]byte{}, prefix[:len(prefix)-1]...), prefix[len(prefix)-1]+1))
	require.NoError(t, err)
	defer it.Close()
	var out []coldenc.Dictionary
	for ; it.Valid(); it.Next() {
		require.Len(t, it.Key(), len(prefix)+4)
		require.Equal(t, byte(1), it.Value()[0])
		out = append(out, coldenc.Dictionary{
			ID:    binary.BigEndian.Uint32(it.Key()[len(prefix):]),
			Bytes: append([]byte(nil), it.Value()[1:]...),
		})
	}
	return out
}

// storedDictionaryIDs reads, beneath the encoding, which dictionary each
// stored history value of each block names: 0 for a value stored raw.
func storedDictionaryIDs(t *testing.T, cold tmdb.DB) map[string]map[uint32]int {
	t.Helper()
	it, err := cold.Iterator([]byte{2}, []byte{3})
	require.NoError(t, err)
	defer it.Close()
	out := map[string]map[uint32]int{}
	for ; it.Valid(); it.Next() {
		block := strings.SplitN(string(it.Key()[1:]), "/", 2)[0]
		if out[block] == nil {
			out[block] = map[uint32]int{}
		}
		v := it.Value()
		switch v[0] {
		case coldenc.EnvelopeRaw:
			out[block][0]++
		case coldenc.EnvelopeZstd:
			var h zstd.Header
			require.NoError(t, h.Decode(v[1:]))
			out[block][h.DictionaryID]++
		default:
			t.Fatalf("unknown envelope %x", v[0])
		}
	}
	return out
}

// fileContents is every file under root and a digest of its bytes.
func fileContents(t *testing.T, root string) map[string][sha256.Size]byte {
	t.Helper()
	out := map[string][sha256.Size]byte{}
	require.NoError(t, filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[path] = sha256.Sum256(b)
		return nil
	}))
	return out
}

// --- register ---------------------------------------------------------------

// The plan's verification: a database trained twice decodes every value
// written before, between and after the two trainings -- through the node's
// own open, and from the cold store alone.
func TestADatabaseTrainedTwiceDecodesEveryValueWrittenBeforeBetweenAndAfter(t *testing.T) {
	db := newTrainDB(t, true, nil)
	before := writeHistory(t, db, 1, 600, stateValues(0))

	code, out, errOut := runTrain(t, db.args()...)
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, out, "registered dictionary 1,")
	assert.Contains(t, out, "trained on 600 of 600 live history values")
	assert.Equal(t, []uint32{1}, registered(t, db))
	cold := openColdAlone(t, db.cold)
	first := coldDictionaries(t, cold)
	require.Len(t, first, 1)
	assert.EqualValues(t, 1, first[0].ID, "the cold store does not hold dictionary 1")
	// The node cannot open the store while anything else holds it.
	require.NoError(t, cold.Close())

	between := writeHistory(t, db, 2, 600, stateValues(10_000))

	code, out, errOut = runTrain(t, db.args()...)
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, out, "registered dictionary 2,")
	assert.Equal(t, []uint32{1, 2}, registered(t, db))

	after := writeHistory(t, db, 3, 600, stateValues(20_000))

	// Beneath the encoding: values written before any dictionary stay raw,
	// and each later block names the dictionary that was newest when it was
	// written.
	func() {
		cold := openColdAlone(t, db.cold)
		defer cold.Close()
		ids := storedDictionaryIDs(t, cold)
		assert.Equal(t, map[uint32]int{0: 600}, ids["block-1"])
		assert.Equal(t, map[uint32]int{1: 600}, ids["block-2"])
		assert.Equal(t, map[uint32]int{2: 600}, ids["block-3"])
	}()

	// Through the node's open.
	ldb, err := openDatabase(db.config())
	require.NoError(t, err)
	for height, written := range map[int64]map[string][]byte{1: before, 2: between, 3: after} {
		for k, v := range written {
			got, err := ldb.Get(height, []byte(k))
			require.NoError(t, err)
			require.Equal(t, v, got, "key %s at height %d", k, height)
		}
	}
	require.NoError(t, ldb.Close())

	// With the warm store gone, from the cold store and the dictionaries it
	// holds.
	require.NoError(t, os.RemoveAll(db.home))
	cold = openColdAlone(t, db.cold)
	dicts := coldDictionaries(t, cold)
	require.Len(t, dicts, 2)
	enc, err := coldenc.New(cold, dicts)
	require.NoError(t, err)
	it, err := enc.Iterator([]byte{2}, []byte{3})
	require.NoError(t, err)
	decoded := 0
	for ; it.Valid(); it.Next() {
		key := string(it.Key()[1 : len(it.Key())-8])
		want, ok := before[key]
		if !ok {
			want, ok = between[key]
		}
		if !ok {
			want = after[key]
		}
		require.Equal(t, append([]byte{0}, want...), it.Value(), "key %s", key)
		decoded++
	}
	require.NoError(t, it.Close())
	assert.Equal(t, 1800, decoded)
}

func TestRegisteringTakesTheIDAfterTheHighestRegistered(t *testing.T) {
	db := newTrainDB(t, true, coldenctest.Dictionary(5))
	writeHistory(t, db, 1, 400, stateValues(0))

	code, out, errOut := runTrain(t, db.args()...)
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, out, "registered dictionary 6,")
	assert.Equal(t, []uint32{5, 6}, registered(t, db))
}

func TestTheSubcommandReadsTheNodesVariables(t *testing.T) {
	db := newTrainDB(t, true, nil)
	writeHistory(t, db, 1, 400, stateValues(0))

	t.Setenv("MANTLEMINT_HOME", db.home)
	t.Setenv("MANTLEMINT_DB", trainDBName)
	t.Setenv("MANTLEMINT_COLD_DIR", db.cold)
	var stdout, stderr bytes.Buffer
	require.Equal(t, 0, trainDictionaryMain(nil, &stdout, &stderr), stderr.String())
	assert.Equal(t, []uint32{1}, registered(t, db))
}

func TestTrainingAgainstARunningNodeFailsAtOnceSayingItMustBeStopped(t *testing.T) {
	db := newTrainDB(t, true, nil)
	writeHistory(t, db, 1, 100, stateValues(0))
	running, err := openDatabase(db.config())
	require.NoError(t, err)
	defer running.Close()

	for _, args := range [][]string{db.args(), db.args("-out", filepath.Join(t.TempDir(), "d"))} {
		code, _, errOut := runTrain(t, args...)
		assert.Equal(t, 1, code)
		assert.Contains(t, errOut, "the mantlemint node must be stopped")
	}
}

func TestABuilderPanicFailsTheCommandAndRegistersNothing(t *testing.T) {
	db := newTrainDB(t, true, nil)
	// Identical values make the builder panic, as one narrow, uniform key
	// range of real era-1 history did.
	writeHistory(t, db, 1, 300, func(int) []byte { return []byte("the same value, again and again") })

	code, _, errOut := runTrain(t, db.args()...)
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "training a dictionary on 300 values failed: the dictionary builder panicked")
	assert.Empty(t, registered(t, db))
}

func TestAnExternalDictionaryIsRegisteredUnderItsOwnIDOnlyAboveEveryRegisteredOne(t *testing.T) {
	db := newTrainDB(t, true, coldenctest.Dictionary(3))
	file := func(b []byte) string {
		p := filepath.Join(t.TempDir(), "external.dict")
		require.NoError(t, os.WriteFile(p, b, 0o644))
		return p
	}

	code, _, errOut := runTrain(t, db.args("-dict", file(coldenctest.Dictionary(3)))...)
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "carries ID 3, and dictionary 3 is already registered")

	code, _, errOut = runTrain(t, db.args("-dict", file(coldenctest.Dictionary(2)))...)
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "carries ID 2, which is not above dictionary 3")

	code, _, errOut = runTrain(t, db.args("-dict", file([]byte("not a dictionary")))...)
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "is not a zstd dictionary")
	assert.Equal(t, []uint32{3}, registered(t, db), "a refused dictionary was registered")

	code, out, errOut := runTrain(t, db.args("-dict", file(coldenctest.Dictionary(9)))...)
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, out, "registered dictionary 9,")
	assert.Equal(t, []uint32{3, 9}, registered(t, db))

	// The node compresses with it from its next start.
	writeHistory(t, db, 1, 50, stateValues(0))
	cold := openColdAlone(t, db.cold)
	assert.Equal(t, map[uint32]int{9: 50}, storedDictionaryIDs(t, cold)["block-1"])
}

func TestRegisteringRefusesADatabaseItDoesNotApplyToNamingWhy(t *testing.T) {
	t.Run("a single store", func(t *testing.T) {
		db := newTrainDB(t, false, nil)
		writeHistory(t, db, 1, 50, stateValues(0))
		code, _, errOut := runTrain(t, db.args()...)
		assert.Equal(t, 1, code)
		assert.Contains(t, errOut, "is a single store")
		assert.Contains(t, errOut, "-out")
	})
	t.Run("a single store named with a cold path", func(t *testing.T) {
		db := newTrainDB(t, false, nil)
		cold := filepath.Join(t.TempDir(), "cold")
		code, _, errOut := runTrain(t, append(db.args(), "-cold-dir", cold)...)
		assert.Equal(t, 1, code)
		assert.Contains(t, errOut, "is a single store")
		_, err := os.Stat(cold)
		assert.True(t, os.IsNotExist(err), "the refused command created the cold path")
	})
	t.Run("a two-store database with the raw encoding", func(t *testing.T) {
		home := t.TempDir()
		// The warm topology record of a two-store database recording cold
		// encoding version 0: format 1, layout 2, a run identity, encoding
		// 0, no dictionaries. A binary before the encoding wrote these.
		record := append([]byte{1, 2}, bytes.Repeat([]byte{0xab}, 16)...)
		record = append(record, 0, 0)
		warm, err := tmdb.NewGoLevelDB(trainDBName, home)
		require.NoError(t, err)
		require.NoError(t, warm.SetSync(append([]byte{5}, "topology"...), record))
		require.NoError(t, warm.Close())

		code, _, errOut := runTrain(t, "-home", home, "-db", trainDBName, "-cold-dir", t.TempDir())
		assert.Equal(t, 1, code)
		assert.Contains(t, errOut, "encoding version 0 (raw values)")
	})
	t.Run("a store that records no topology", func(t *testing.T) {
		home := t.TempDir()
		legacy, err := heleveldb.NewLevelDBDriver(&heleveldb.DriverConfig{Name: trainDBName, Dir: home, Mode: heleveldb.DriverModeKeySuffixDesc})
		require.NoError(t, err)
		b := heleveldb.NewLevelDBBatch(1, legacy)
		require.NoError(t, b.Set([]byte("k"), []byte("v")))
		require.NoError(t, b.WriteSync())
		require.NoError(t, b.Close())
		require.NoError(t, legacy.Close())
		before := fileContents(t, home)

		code, _, errOut := runTrain(t, "-home", home, "-db", trainDBName, "-cold-dir", t.TempDir())
		assert.Equal(t, 1, code)
		assert.Contains(t, errOut, "records no topology")
		assert.Equal(t, before, fileContents(t, home), "the refused command wrote to the store")
	})
	t.Run("no database at all", func(t *testing.T) {
		home := t.TempDir()
		code, _, errOut := runTrain(t, "-home", home, "-db", trainDBName, "-cold-dir", t.TempDir())
		assert.Equal(t, 1, code)
		assert.Contains(t, errOut, "there is no database at")
		assert.Empty(t, fileContents(t, home), "the refused command created a database")
	})
	t.Run("a two-store database without its cold path", func(t *testing.T) {
		db := newTrainDB(t, true, nil)
		code, _, errOut := runTrain(t, "-home", db.home, "-db", trainDBName)
		assert.Equal(t, 1, code)
		assert.Contains(t, errOut, "MANTLEMINT_COLD_DIR is not set")
	})
}

// --- export -----------------------------------------------------------------

func TestExportWritesALoadableDictionaryFromASingleStoreAndLeavesTheStoreUnchanged(t *testing.T) {
	db := newTrainDB(t, false, nil)
	writeHistory(t, db, 1, 600, stateValues(0))
	before := fileContents(t, db.home)

	out := filepath.Join(t.TempDir(), "era-1.dict")
	code, stdout, errOut := runTrain(t, db.args("-out", out, "-id", "7")...)
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, stdout, "wrote dictionary 7")

	d, err := os.ReadFile(out)
	require.NoError(t, err)
	id, err := coldenc.DictionaryID(d)
	require.NoError(t, err)
	assert.EqualValues(t, 7, id)
	require.NoError(t, coldenc.CheckLoads(7, d))
	assert.Equal(t, before, fileContents(t, db.home), "export changed the source database")

	// The file is what a new two-store database takes as its first
	// dictionary.
	fresh := newTrainDB(t, true, d)
	assert.Equal(t, []uint32{7}, registered(t, fresh))

	// An existing file is never replaced.
	code, _, errOut = runTrain(t, db.args("-out", out)...)
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "file exists")
}

func TestExportTrainsOnTheDecodedHistoryOfAnEncodedColdStore(t *testing.T) {
	db := newTrainDB(t, true, coldenctest.Dictionary(4))
	writeHistory(t, db, 1, 600, stateValues(0))
	before := fileContents(t, db.cold)

	out := filepath.Join(t.TempDir(), "d")
	code, stdout, errOut := runTrain(t, db.args("-out", out)...)
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, stdout, "wrote dictionary 1")
	assert.Contains(t, stdout, "trained on 600 of 600 live history values")
	assert.Equal(t, before, fileContents(t, db.cold), "export changed the cold store")
	assert.Equal(t, []uint32{4}, registered(t, db), "export registered a dictionary")
}

func TestExportRefusesTheWarmStoreOfATwoStoreDatabase(t *testing.T) {
	db := newTrainDB(t, true, nil)
	code, _, errOut := runTrain(t, "-home", db.home, "-db", trainDBName, "-out", filepath.Join(t.TempDir(), "d"))
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "holds no history")
}

// --- usage ------------------------------------------------------------------

func TestUsageErrorsExitWithTwo(t *testing.T) {
	home := t.TempDir()
	for name, args := range map[string][]string{
		"no home":              {"-db", trainDBName},
		"no database name":     {"-home", home},
		"-id when registering": {"-home", home, "-db", trainDBName, "-id", "3"},
		"-dict and -out":       {"-home", home, "-db", trainDBName, "-dict", "a", "-out", "b"},
		"-id 0":                {"-home", home, "-db", trainDBName, "-out", "b", "-id", "0"},
		"no samples":           {"-home", home, "-db", trainDBName, "-samples", "0"},
		"an unknown flag":      {"-home", home, "-db", trainDBName, "-bogus"},
		"a stray argument":     {"-home", home, "-db", trainDBName, "extra"},
	} {
		code, _, errOut := runTrain(t, args...)
		assert.Equal(t, 2, code, "%s: %s", name, errOut)
		assert.Contains(t, errOut, "Usage:", name)
	}
	code, _, _ := runTrain(t, "-h")
	assert.Equal(t, 0, code)
}
