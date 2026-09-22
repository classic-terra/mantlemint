package heleveldb

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/opt"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/coldenc"
	"github.com/terra-money/mantlemint/db/coldenc/coldenctest"
)

// testDictID is a four-byte ID, the width a production dictionary's frames
// carry.
const testDictID = 0x01000007

// writeDictFile writes dict to a file, as an operator hands the initial
// dictionary to the node.
func writeDictFile(t *testing.T, dict []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cold.dict")
	require.NoError(t, os.WriteFile(path, dict, 0o644))
	return path
}

func encodedConfig(dirs tierDirs, mode int, dictPath string) *DriverConfig {
	c := managedConfig(dirs.warm, dirs.cold)
	c.Mode = mode
	c.ColdInitDictionary = dictPath
	return c
}

// openEncoded opens a tiered database the way production does, creating it
// with the initial dictionary in dictPath when it is new.
func openEncoded(t *testing.T, dirs tierDirs, mode int, dictPath string) *Driver {
	t.Helper()
	d, err := NewLevelDBDriver(encodedConfig(dirs, mode, dictPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// newEncodedDriver is a new tiered database with the enveloped encoding and a
// registered dictionary.
func newEncodedDriver(t *testing.T, mode int) *Driver {
	t.Helper()
	return openEncoded(t, newTierDirs(t), mode, writeDictFile(t, coldenctest.Dictionary(testDictID)))
}

// coldEngine is the goleveldb beneath the driver's cold encoding.
func coldEngine(t *testing.T, d *Driver) tmdb.DB {
	t.Helper()
	enc, ok := d.cold.(*coldenc.DB)
	require.True(t, ok, "the cold store has no encoding layer: %T", d.cold)
	return enc.Engine()
}

// rawHistory reads every [2] record of a store as it is stored.
func rawHistory(t *testing.T, db tmdb.DB) map[string][]byte {
	t.Helper()
	it, err := db.Iterator([]byte{2}, []byte{3})
	require.NoError(t, err)
	defer it.Close()
	out := map[string][]byte{}
	for ; it.Valid(); it.Next() {
		out[string(it.Key())] = it.Value()
	}
	require.NoError(t, it.Error())
	return out
}

func frameDictionaryID(t *testing.T, stored []byte) uint32 {
	t.Helper()
	require.Equal(t, coldenc.EnvelopeZstd, stored[0])
	var h zstd.Header
	require.NoError(t, h.Decode(stored[1:]))
	return h.DictionaryID
}

// stateWrites writes n keys with values of size bytes, seeded by seed.
func stateWrites(seed int64, n, size int) func(db tmdb.DB) {
	return func(db tmdb.DB) {
		for i := 0; i < n; i++ {
			must(db.Set([]byte(fmt.Sprintf("state-%04d", i)), coldenctest.Value(seed+int64(i), size)))
		}
	}
}

// --- the initial dictionary -------------------------------------------------

func TestAFreshTieredInitWithADictionaryRegistersItInBothTiersAndCompressesTheGenesisFlush(t *testing.T) {
	dict := coldenctest.Dictionary(testDictID)
	dirs := newTierDirs(t)
	d := openEncoded(t, dirs, DriverModeKeySuffixDesc, writeDictFile(t, dict))

	want := []DictionaryEntry{{ID: testDictID, Digest: sha256.Sum256(dict)}}
	assert.Equal(t, want, topologyOf(t, d).Dictionaries)
	got, err := d.Dictionaries()
	require.NoError(t, err)
	assert.Equal(t, []Dictionary{{ID: testDictID, Bytes: dict}}, got)

	s := newStack(t, d)
	_, err = s.flush(1, nil, true, stateWrites(0, 50, 1<<10))
	require.NoError(t, err)
	require.NoError(t, d.Close())

	// Beneath the encoding, every genesis history record is a frame naming
	// the dictionary.
	withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) {
		history := rawHistory(t, db)
		require.Len(t, history, 50)
		for k, v := range history {
			assert.Equal(t, uint32(testDictID), frameDictionaryID(t, v), "record %x", k)
		}
		dicts, err := readColdDictionaries(db, dirs.cold)
		require.NoError(t, err)
		assert.Equal(t, []Dictionary{{ID: testDictID, Bytes: dict}}, dicts, "the cold store holds the dictionary itself")
	})
	withStore(t, dirs.warm, func(db *tmdb.GoLevelDB) {
		raw, err := db.Get(warmTopologyKey)
		require.NoError(t, err)
		top, err := decodeWarmTopology(raw)
		require.NoError(t, err)
		assert.Equal(t, want, top.Dictionaries)
	})

	// The next start needs no dictionary file: the dictionary is in the
	// cold store.
	again := openEncoded(t, dirs, DriverModeKeySuffixDesc, "")
	for i := 0; i < 50; i++ {
		assert.Equal(t, coldenctest.Value(int64(i), 1<<10), get(t, again, 1, fmt.Sprintf("state-%04d", i)))
	}
}

func TestAFreshTieredInitWithoutADictionaryStoresHistoryRawInItsEnvelope(t *testing.T) {
	dirs := newTierDirs(t)
	d := openEncoded(t, dirs, DriverModeKeySuffixDesc, "")
	assert.Equal(t, EncodingEnvelopedZstd, topologyOf(t, d).Encoding)
	assert.Empty(t, topologyOf(t, d).Dictionaries)
	setAt(t, d, 5, "k", "v")

	stored, err := coldEngine(t, d).Get([]byte(historyKey(d, "k", 5)))
	require.NoError(t, err)
	assert.Equal(t, []byte{coldenc.EnvelopeRaw, 0, 'v'}, stored, "envelope, then the deletion flag and the value")
	assert.Equal(t, []byte("v"), get(t, d, 5, "k"))
}

func TestTheInitDictionaryVariableIsRefusedOnAnythingButAFreshTieredInit(t *testing.T) {
	path := writeDictFile(t, coldenctest.Dictionary(testDictID))
	wants := []string{coldInitDictionaryVariable + "=" + path, "Unset " + coldInitDictionaryVariable}

	t.Run("an existing tiered database", func(t *testing.T) {
		dirs, _ := newTieredDatabase(t)
		before := storeDump(t, dirs.warm)
		_, err := NewLevelDBDriver(encodedConfig(dirs, DriverModeKeySuffixDesc, path))
		requireRefused(t, err, append(wants, "already records its topology")...)
		assert.Equal(t, before, storeDump(t, dirs.warm), "nothing was registered")
	})
	t.Run("a legacy single store", func(t *testing.T) {
		dir := newLegacyStore(t)
		c := managedConfig(dir, "")
		c.ColdInitDictionary = path
		_, err := NewLevelDBDriver(c)
		requireRefused(t, err, append(wants, "already holds a database")...)
	})
	t.Run("a new single store", func(t *testing.T) {
		dir := t.TempDir()
		c := managedConfig(dir, "")
		c.ColdInitDictionary = path
		_, err := NewLevelDBDriver(c)
		requireRefused(t, err, append(wants, coldDirVariable+" is not set")...)
		assert.Empty(t, storeDump(t, dir), "no topology was recorded")
	})
	t.Run("a driver that does not manage its topology", func(t *testing.T) {
		dirs := newTierDirs(t)
		c := encodedConfig(dirs, DriverModeKeySuffixDesc, path)
		c.ManageTopology = false
		_, err := NewLevelDBDriver(c)
		requireRefused(t, err, wants...)
	})
}

func TestAnInitDictionaryThatIsNotAUsableDictionaryIsRefusedBeforeAnythingIsCreated(t *testing.T) {
	cases := map[string]struct {
		path string
		want string
	}{
		"missing":          {filepath.Join(t.TempDir(), "absent.dict"), "cannot be read"},
		"not a dictionary": {writeDictFile(t, []byte("this is not a zstd dictionary")), "is not a zstd dictionary"},
		"no ID":            {writeDictFile(t, coldenctest.Dictionary(0)), "ID 0"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dirs := newTierDirs(t)
			coldPath := tierPath(dirs.cold, "test")
			_, err := NewLevelDBDriver(encodedConfig(dirs, DriverModeKeySuffixDesc, c.path))
			requireRefused(t, err, coldInitDictionaryVariable+"="+c.path, c.want)
			assert.Nil(t, fileTree(t, coldPath), "nothing was created on the cold path")
			assert.Empty(t, storeDump(t, dirs.warm))
		})
	}
}

func TestACrashBetweenTheInitDictionaryAndTheWarmTopologyIsCompletedOnTheNextStart(t *testing.T) {
	dict := coldenctest.Dictionary(testDictID)
	path := writeDictFile(t, dict)
	dirs := newTierDirs(t)
	crashBetweenTierWrites(t, "init dictionary", nil)
	_, err := NewLevelDBDriver(encodedConfig(dirs, DriverModeKeySuffixDesc, path))
	require.Error(t, err)
	betweenTierWrites = nil
	assert.Empty(t, storeDump(t, dirs.warm), "the warm store, the commit point, was not written")

	d := openEncoded(t, dirs, DriverModeKeySuffixDesc, path)
	assert.Equal(t, []DictionaryEntry{{ID: testDictID, Digest: sha256.Sum256(dict)}}, topologyOf(t, d).Dictionaries)

	t.Run("with a different dictionary under the same ID", func(t *testing.T) {
		dirs := newTierDirs(t)
		crashBetweenTierWrites(t, "init dictionary", nil)
		_, err := NewLevelDBDriver(encodedConfig(dirs, DriverModeKeySuffixDesc, path))
		require.Error(t, err)
		betweenTierWrites = nil

		// The same ID, other bytes: a dictionary built from other samples.
		other := writeDictFile(t, otherDictionary(t, testDictID))
		_, err = NewLevelDBDriver(encodedConfig(dirs, DriverModeKeySuffixDesc, other))
		requireRefused(t, err, "already holds a different dictionary")
	})
}

// otherDictionary is a valid dictionary carrying id whose bytes differ from
// coldenctest.Dictionary(id).
func otherDictionary(t *testing.T, id uint32) []byte {
	t.Helper()
	samples := coldenctest.Values(42, 64, 300)
	d, err := zstd.BuildDict(zstd.BuildDictOptions{
		ID: id, Contents: samples, History: bytes.Join(samples[:16], nil), Offsets: [3]int{1, 4, 8},
	})
	require.NoError(t, err)
	require.NotEqual(t, coldenctest.Dictionary(id), d)
	return d
}

// --- opening ------------------------------------------------------------------

// newRawTieredDatabase creates a tiered database that records the raw
// encoding, as one created before the enveloped encoding existed does.
func newRawTieredDatabase(t *testing.T) tierDirs {
	t.Helper()
	dirs := newTierDirs(t)
	require.NoError(t, mustOpenManaged(t, dirs.warm, dirs.cold).Close())
	rewriteColdIdentity(t, dirs.cold, func(c *coldIdentity) { c.Encoding = EncodingRaw })
	rewriteWarmTopology(t, dirs.warm, func(top *Topology) { top.Encoding = EncodingRaw })
	return dirs
}

func TestARawEncodedTieredStoreOpensWithoutTheEncodingAndReadsRaw(t *testing.T) {
	dirs := newRawTieredDatabase(t)
	d := mustOpenManaged(t, dirs.warm, dirs.cold)
	assert.Equal(t, EncodingRaw, topologyOf(t, d).Encoding)
	_, layered := d.cold.(*coldenc.DB)
	assert.False(t, layered, "a raw store has no encoding layer")

	s := newStack(t, d)
	s.blocks(1, 3)
	assert.Equal(t, []byte("3"), get(t, d, 3, "counter"))
	assert.Equal(t, []byte("2"), get(t, d, 2, "counter"))
	require.NoError(t, d.Close())

	withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) {
		stored, err := db.Get(historyKeyBytes("counter", 3))
		require.NoError(t, err)
		assert.Equal(t, []byte("\x003"), stored, "the deletion flag and the value, with no envelope")
	})
}

func TestASingleStoreRecordsTheRawEncodingAndHasNoEncodingLayer(t *testing.T) {
	for name, dir := range map[string]string{"new": t.TempDir(), "legacy": newLegacyStore(t)} {
		d := mustOpenManaged(t, dir, "")
		assert.Equal(t, EncodingRaw, topologyOf(t, d).Encoding, name)
		_, layered := d.cold.(*coldenc.DB)
		assert.False(t, layered, name)
		setAt(t, d, 50, "k", "v")
		assert.Equal(t, "\x00v", rawEntries(t, d)[historyKey(d, "k", 50)], "%s: history is stored as before", name)
	}
}

func TestADictionaryThatCannotBeLoadedIsRefusedAtOpenNamingItsID(t *testing.T) {
	dirs := newTierDirs(t)
	require.NoError(t, mustOpenManaged(t, dirs.warm, dirs.cold).Close())
	garbage := []byte("registered in both tiers, but no dictionary")
	withStore(t, dirs.cold, func(db *tmdb.GoLevelDB) {
		require.NoError(t, db.SetSync(coldDictionaryKey(7), encodeColdDictionary(garbage)))
	})
	rewriteWarmTopology(t, dirs.warm, func(top *Topology) {
		top.Dictionaries = []DictionaryEntry{{ID: 7, Digest: sha256.Sum256(garbage)}}
	})

	_, err := openManagedDriver(t, dirs.warm, dirs.cold)
	requireRefused(t, err, "dictionary 7 cannot be loaded", tierPath(dirs.cold, "test"))
}

func TestAnEnvelopedColdStoreKeepsSnappyBlockCompression(t *testing.T) {
	c := managedConfig(t.TempDir(), t.TempDir())
	assert.Equal(t, opt.SnappyCompression, coldEngineOptions(c, EncodingEnvelopedZstd).Compression,
		"measured on era-1 history: with compression off the encoding stored more than no encoding at all")
	assert.False(t, coldEngineOptions(c, EncodingEnvelopedZstd).NoSync)
	assert.Equal(t, durableOptions(nil).Compression, coldEngineOptions(c, EncodingRaw).Compression,
		"a raw store keeps the engine's own compression")
}

func TestADictionaryRegisteredOnAnEnvelopedStoreMustBeAZstdDictionaryUnderItsOwnID(t *testing.T) {
	d := openEncoded(t, newTierDirs(t), DriverModeKeySuffixDesc, "")
	err := d.AddDictionary(3, []byte("not a dictionary"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a zstd dictionary")
	err = d.AddDictionary(3, coldenctest.Dictionary(4))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "carries ID 4")
	require.NoError(t, d.AddDictionary(4, coldenctest.Dictionary(4)))
}

// --- reading ------------------------------------------------------------------

func TestHistoricalPointReadsDecodeInBothModes(t *testing.T) {
	for _, m := range driverModes {
		t.Run(m.name, func(t *testing.T) {
			d := newEncodedDriver(t, m.mode)
			for h := int64(1); h <= 20; h++ {
				h := h
				commitAt(t, d, h*10, func(b *LevelBatch) {
					require.NoError(t, b.Set([]byte("big"), coldenctest.Value(h, 2<<10)))
					require.NoError(t, b.Set([]byte("small"), coldenctest.Value(h, 74)))
					require.NoError(t, b.Set([]byte("empty"), []byte{}))
					if h%4 == 0 {
						require.NoError(t, b.Delete([]byte("gone")))
					} else {
						require.NoError(t, b.Set([]byte("gone"), []byte{byte(h)}))
					}
				})
			}
			compressed := 0
			for _, v := range rawHistory(t, coldEngine(t, d)) {
				if v[0] == coldenc.EnvelopeZstd {
					compressed++
				}
			}
			assert.GreaterOrEqual(t, compressed, 20, "the large values are stored compressed")

			for h := int64(1); h <= 20; h++ {
				for _, at := range []int64{h * 10, h*10 + 9} {
					assert.Equal(t, coldenctest.Value(h, 2<<10), get(t, d, at, "big"), "height %d", at)
					assert.Equal(t, coldenctest.Value(h, 74), get(t, d, at, "small"), "height %d", at)
					assert.Equal(t, []byte{}, get(t, d, at, "empty"), "height %d", at)
					if h%4 == 0 {
						assert.Nil(t, get(t, d, at, "gone"), "height %d", at)
						assert.False(t, has(t, d, at, "gone"))
					} else {
						assert.Equal(t, []byte{byte(h)}, get(t, d, at, "gone"), "height %d", at)
						assert.True(t, has(t, d, at, "gone"))
					}
				}
			}
			assert.Nil(t, get(t, d, 9, "big"))
		})
	}
}

// damageHistory replaces the stored record of key at height beneath the
// encoding.
func damageHistory(t *testing.T, d *Driver, key string, height int64, damage func(stored []byte) []byte) {
	t.Helper()
	engine := coldEngine(t, d)
	k := []byte(historyKey(d, key, height))
	stored, err := engine.Get(k)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NoError(t, engine.SetSync(k, damage(append([]byte(nil), stored...))))
}

func TestAValueThatCannotBeDecodedFailsTheHistoricalReadWithATypedError(t *testing.T) {
	damages := map[string]func([]byte) []byte{
		"a truncated frame":       func(s []byte) []byte { return s[:len(s)/2] },
		"an unknown envelope":     func(s []byte) []byte { s[0] = 0x09; return s },
		"a frame header damaged":  func(s []byte) []byte { s[1] ^= 0xff; return s },
		"an unregistered diction": func(s []byte) []byte { return reframe(t, s, 99) },
	}
	for _, m := range driverModes {
		for name, damage := range damages {
			t.Run(m.name+"/"+name, func(t *testing.T) {
				d := newEncodedDriver(t, m.mode)
				setAt(t, d, 10, "k", string(coldenctest.Value(1, 2<<10)))
				setAt(t, d, 10, "neighbour", "fine")
				damageHistory(t, d, "k", 10, damage)
				before := rawHistory(t, coldEngine(t, d))

				for _, at := range []int64{10, 11, 1000} {
					v, err := d.Get(at, []byte("k"))
					require.Error(t, err)
					assert.ErrorIs(t, err, ErrHistoryRead)
					assert.ErrorIs(t, err, coldenc.ErrDecode)
					var hre *HistoryReadError
					require.True(t, errors.As(err, &hre))
					assert.Equal(t, []byte("k"), hre.Key)
					assert.Equal(t, at, hre.Height)
					assert.Nil(t, v)

					ok, err := d.Has(at, []byte("k"))
					assert.ErrorIs(t, err, ErrHistoryRead)
					assert.False(t, ok)
				}
				if name == "an unregistered diction" {
					_, err := d.Get(10, []byte("k"))
					assert.ErrorIs(t, err, zstd.ErrUnknownDictionary)
				}

				// Historical iteration panics with the same typed error rather
				// than skipping the key.
				it, err := d.Iterator(10, nil, nil)
				require.NoError(t, err)
				perr := recoverError(t, func() {
					for ; it.Valid(); it.Next() {
						_ = it.Value()
					}
				})
				_ = it.Close()
				assert.ErrorIs(t, perr, ErrHistoryRead)

				assert.Equal(t, []byte("fine"), get(t, d, 10, "neighbour"))
				assert.Equal(t, before, rawHistory(t, coldEngine(t, d)), "a failed read rewrites nothing")
			})
		}
	}
}

// reframe compresses the value in stored again with a dictionary carrying id,
// which the store does not hold.
func reframe(t *testing.T, stored []byte, id uint32) []byte {
	t.Helper()
	require.Equal(t, coldenc.EnvelopeZstd, stored[0])
	dec, err := zstd.NewReader(nil, zstd.WithDecoderDicts(coldenctest.Dictionary(testDictID)))
	require.NoError(t, err)
	defer dec.Close()
	value, err := dec.DecodeAll(stored[1:], nil)
	require.NoError(t, err)
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderDict(coldenctest.Dictionary(id)), zstd.WithSingleSegment(true))
	require.NoError(t, err)
	defer enc.Close()
	return enc.EncodeAll(value, []byte{coldenc.EnvelopeZstd})
}

func TestTopologyRecordsAndTheWatermarkReadTheSameThroughTheEncodingAndBeneathIt(t *testing.T) {
	d := newEncodedDriver(t, DriverModeKeySuffixDesc)
	s := newStack(t, d)
	_, err := s.flush(1, nil, true, stateWrites(0, 10, 1<<10))
	require.NoError(t, err)
	s.blocks(1, 4)

	engine := coldEngine(t, d)
	keys := [][]byte{coldIdentityKey, coldDictionaryKey(testDictID), watermarkKey}
	for _, k := range keys {
		beneath, err := engine.Get(k)
		require.NoError(t, err)
		require.NotNil(t, beneath, "%q", k)
		through, err := d.cold.Get(k)
		require.NoError(t, err)
		assert.Equal(t, beneath, through, "%q", k)
	}
	w, found, err := ReadWatermark(engine)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, blockWatermark(4), w)
	assert.Equal(t, w, watermarkOf(t, d))

	dump := tierDump(t, engine)
	for k, v := range tierDump(t, d.cold) {
		if k[0] != 2 {
			assert.Equal(t, dump[k], v, "%q", k)
		}
	}
}

func TestConcurrentHistoricalReadsOfEncodedValuesPassTheRaceDetector(t *testing.T) {
	d := newEncodedDriver(t, DriverModeKeySuffixDesc)
	for h := int64(1); h <= 10; h++ {
		h := h
		commitAt(t, d, h, func(b *LevelBatch) {
			for k := 0; k < 10; k++ {
				require.NoError(t, b.Set([]byte(fmt.Sprintf("k%d", k)), coldenctest.Value(h*100+int64(k), 1<<10)))
			}
		})
	}
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for g := 0; g < 32; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < 40; r++ {
				h, k := int64(1+(g+r)%10), (g*3+r)%10
				v, err := d.Get(h, []byte(fmt.Sprintf("k%d", k)))
				if err == nil && !bytes.Equal(v, coldenctest.Value(h*100+int64(k), 1<<10)) {
					err = fmt.Errorf("k%d at %d decoded wrongly", k, h)
				}
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// --- the characterization suite, over the encoding ---------------------------

// TestTheCharacterizationSuitePassesWithTheEncodingUnderTheColdTier runs U1's
// read, write and iteration scenarios unchanged against a tiered store whose
// history is enveloped and compressed with a registered dictionary. The
// scenarios left out inspect or damage the single store's own goleveldb
// directly (d.session, its raw entries or its table files), where a tiered
// store keeps no history; their counterparts over the encoding are above.
func TestTheCharacterizationSuitePassesWithTheEncodingUnderTheColdTier(t *testing.T) {
	testDriverFactory = newEncodedDriver
	t.Cleanup(func() { testDriverFactory = nil })

	for name, scenario := range map[string]func(*testing.T){
		"ValueSetAtAHeightIsInvisibleBelowIt":                TestAValueSetAtAHeightIsInvisibleBelowIt,
		"KeyThatWasNeverWrittenIsAbsentAtEveryHeight":        TestAKeyThatWasNeverWrittenIsAbsentAtEveryHeight,
		"OverwriteIsVisibleFromItsHeight":                    TestAnOverwriteIsVisibleFromItsHeightAndTheOldValueBelowIt,
		"DeleteHidesTheKeyFromItsHeight":                     TestADeleteHidesTheKeyFromItsHeightButNotBelowIt,
		"KeySetAgainAfterADelete":                            TestAKeySetAgainAfterADeleteIsVisibleFromTheNewHeight,
		"EmptyValueReadsBackAsAnEmptySlice":                  TestAnEmptyValueReadsBackAsAnEmptySliceNotNil,
		"ReadFarAboveTheTip":                                 TestAReadFarAboveTheTipReturnsTheLatestVersion,
		"LongerKeyThatSharesItsPrefix":                       TestAHistoricalReadCanReturnTheValueOfALongerKeyThatSharesItsPrefix,
		"ReadAtANonZeroHeightCountsAsAHistoryRead":           TestAReadAtANonZeroHeightCountsAsAHistoryRead,
		"ReadAtHeightZeroIsNotAHistoryRead":                  TestAReadAtHeightZeroIsNotAHistoryRead,
		"HistoricalIterationIsCountedThroughGetOnly":         TestHistoricalIterationIsCountedThroughGetOnly,
		"HistoryReadCounterUnderConcurrentReaders":           TestTheHistoryReadCounterIsExactUnderConcurrentReaders,
		"HistoryIteratorErrorFailsTheRead":                   TestAHistoryIteratorErrorFailsTheReadInsteadOfReturningNil,
		"HistoryIteratorThatCannotBeOpened":                  TestAHistoryIteratorThatCannotBeOpenedFailsTheRead,
		"KeyWithNoVersionAtOrBelowTheHeightIsAbsent":         TestAKeyWithNoVersionAtOrBelowTheHeightIsAbsentWithoutAnError,
		"HistoryReadPanicFromBeneathSurfacesAsAnError":       TestAHistoryReadPanicFromBeneathTheDriverSurfacesAsAnError,
		"UnrelatedPanicFromBeneathIsRaisedAgain":             TestAnUnrelatedPanicFromBeneathTheDriverIsRaisedAgain,
		"LatestIteratorReturnsCurrentValuesInKeyOrder":       TestTheLatestIteratorReturnsCurrentValuesInKeyOrder,
		"HistoricalIteratorReturnsTheKeysVisibleAtItsHeight": TestAHistoricalIteratorReturnsTheKeysVisibleAtItsHeight,
		"HistoricalReverseIteratorWalksTheSameKeysBackwards": TestAHistoricalReverseIteratorWalksTheSameKeysBackwards,
		"HistoricalIterationPanicsWhenOneKeyCannotBeRead":    TestAHistoricalIterationPanicsWhenOneKeyCannotBeReadInsteadOfEndingShort,
		"HistoricalIteratorValuePanicsWithTheReadError":      TestAHistoricalIteratorValuePanicsWithTheReadError,
		"IterationAtHeightZeroDoesNotReadTheHistory":         TestIterationAtHeightZeroDoesNotReadTheHistory,
		"ASetAndThenADeleteInOneBatchRollBack":               TestASetAndThenADeleteInOneBatchRollBackToTheValueBeforeTheBatch,
		"AWriteReadsTheCurrentValueAndTheIndexButNotHistory": TestAWriteReadsTheCurrentValueAndTheIndexButNotTheHistory,
	} {
		t.Run(name, scenario)
	}
}

// --- density ------------------------------------------------------------------

// historyBytes sums the stored size of every [2] record, keys and values.
func historyBytes(t *testing.T, db tmdb.DB) (keys, values int) {
	t.Helper()
	for k, v := range rawHistory(t, db) {
		keys += len(k)
		values += len(v)
	}
	return keys, values
}

func TestTheEnvelopedEncodingWithADictionaryStoresHistoryInFewerBytesThanRaw(t *testing.T) {
	// The same blocks, of values like era-1's (about 74 bytes) and like the
	// current era's (about a kilobyte), into a raw store and an enveloped one.
	write := func(d *Driver) {
		s := newStack(t, d)
		_, err := s.flush(1, nil, true, stateWrites(0, 500, 74))
		require.NoError(t, err)
		for h := int64(1); h <= 40; h++ {
			h := h
			_, err := s.flush(h, hashOf(h), false, func(db tmdb.DB) {
				stateWrites(h*1000, 20, 74)(db)
				for i := 0; i < 5; i++ {
					must(db.Set([]byte(fmt.Sprintf("large-%d", i)), coldenctest.Value(h*10+int64(i), 1<<10)))
				}
			})
			require.NoError(t, err)
		}
	}

	rawDirs := newRawTieredDatabase(t)
	raw := mustOpenManaged(t, rawDirs.warm, rawDirs.cold)
	write(raw)
	rawKeys, rawValues := historyBytes(t, raw.cold)

	enc := newEncodedDriver(t, DriverModeKeySuffixDesc)
	write(enc)
	encKeys, encValues := historyBytes(t, coldEngine(t, enc))

	require.Equal(t, rawKeys, encKeys, "the same records")
	assert.Less(t, encValues, rawValues)
	t.Logf("stored [2] values: raw %d bytes, enveloped zstd with a dictionary %d bytes, ratio %.3f; "+
		"with keys: raw %d, enveloped %d, ratio %.3f",
		rawValues, encValues, float64(encValues)/float64(rawValues),
		rawKeys+rawValues, encKeys+encValues, float64(encKeys+encValues)/float64(rawKeys+rawValues))
}
