package heleveldb

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
	tmdb "github.com/tendermint/tm-db"
)

func TestAValueSetAtAHeightIsInvisibleBelowIt(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")

		assert.Equal(t, []byte("v"), get(t, d, 100, "k"))
		assert.Nil(t, get(t, d, 99, "k"))
		assert.Nil(t, get(t, d, 1, "k"))
		assert.Equal(t, []byte("v"), get(t, d, 0, "k"))
		assert.Equal(t, []byte("v"), get(t, d, 5000, "k"))

		assert.True(t, has(t, d, 100, "k"))
		assert.False(t, has(t, d, 99, "k"))
		assert.True(t, has(t, d, 0, "k"))
		assert.True(t, has(t, d, 5000, "k"))
	})
}

func TestAKeyThatWasNeverWrittenIsAbsentAtEveryHeight(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "other", "v")

		for _, h := range []int64{0, 1, 100, 5000} {
			assert.Nil(t, get(t, d, h, "k"), "height %d", h)
			assert.False(t, has(t, d, h, "k"), "height %d", h)
		}
	})
}

func TestAnOverwriteIsVisibleFromItsHeightAndTheOldValueBelowIt(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "first")
		setAt(t, d, 200, "k", "second")

		assert.Nil(t, get(t, d, 99, "k"))
		assert.Equal(t, []byte("first"), get(t, d, 100, "k"))
		assert.Equal(t, []byte("first"), get(t, d, 150, "k"))
		assert.Equal(t, []byte("first"), get(t, d, 199, "k"))
		assert.Equal(t, []byte("second"), get(t, d, 200, "k"))
		assert.Equal(t, []byte("second"), get(t, d, 5000, "k"))
		assert.Equal(t, []byte("second"), get(t, d, 0, "k"))
	})
}

func TestADeleteHidesTheKeyFromItsHeightButNotBelowIt(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		deleteAt(t, d, 200, "k")

		cases := []struct {
			height int64
			value  []byte
		}{
			{99, nil},
			{100, []byte("v")},
			{150, []byte("v")},
			{199, []byte("v")},
			{200, nil},
			{5000, nil},
			{0, nil},
		}
		for _, c := range cases {
			assert.Equal(t, c.value, get(t, d, c.height, "k"), "height %d", c.height)
			assert.Equal(t, c.value != nil, has(t, d, c.height, "k"), "height %d", c.height)
		}
	})
}

func TestAKeySetAgainAfterADeleteIsVisibleFromTheNewHeight(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "first")
		deleteAt(t, d, 200, "k")
		setAt(t, d, 300, "k", "again")

		assert.Equal(t, []byte("first"), get(t, d, 150, "k"))
		assert.Nil(t, get(t, d, 250, "k"))
		assert.Equal(t, []byte("again"), get(t, d, 300, "k"))
		assert.Equal(t, []byte("again"), get(t, d, 0, "k"))
	})
}

// An empty value stays distinguishable from an absent key on every read path:
// the history record carries a "not deleted" byte, and goleveldb hands back a
// non-nil empty slice for the current value.
func TestAnEmptyValueReadsBackAsAnEmptySliceNotNil(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "")

		for _, h := range []int64{0, 100, 5000} {
			v := get(t, d, h, "k")
			assert.NotNil(t, v, "height %d", h)
			assert.Equal(t, []byte{}, v, "height %d", h)
			assert.True(t, has(t, d, h, "k"), "height %d", h)
		}
		assert.Nil(t, get(t, d, 99, "k"))
		assert.False(t, has(t, d, 99, "k"))
	})
}

func TestAReadFarAboveTheTipReturnsTheLatestVersion(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "first")
		setAt(t, d, 200, "k", "second")

		// math.MaxInt64 overflows requestHeight+1 in the ascending mode; the
		// wrapped bound still sorts above every real height, so the read works.
		for _, h := range []int64{201, 1 << 40, math.MaxInt64} {
			assert.Equal(t, []byte("second"), get(t, d, h, "k"), "height %d", h)
			assert.True(t, has(t, d, h, "k"), "height %d", h)
		}
	})
}

// This looks like a bug, pinned as it is: a historical read scans the history
// records under the prefix [2]+key, and that prefix also covers the history of
// any longer key. When the longer key's next bytes sort like a height suffix
// (0xff in the descending mode, 0x00 in the ascending mode), the read returns
// the longer key's value for a key that was never written. Reads at height 0
// use the exact [0]+key record and are not affected.
func TestAHistoricalReadCanReturnTheValueOfALongerKeyThatSharesItsPrefix(t *testing.T) {
	longer := map[int]string{
		DriverModeKeySuffixDesc: "k\xff\xff\xff\xff\xff\xff\xff\xff",
		DriverModeKeySuffixAsc:  "k\x00\x00\x00\x00\x00\x00\x00\x00",
	}
	for _, m := range driverModes {
		m := m
		t.Run(m.name, func(t *testing.T) {
			d := newTestDriverWithMode(t, m.mode)
			setAt(t, d, 100, longer[m.mode], "longer")

			assert.Equal(t, []byte("longer"), get(t, d, 100, "k"))
			assert.True(t, has(t, d, 100, "k"))
			assert.Nil(t, get(t, d, 0, "k"))
			assert.False(t, has(t, d, 0, "k"))
		})
	}
}

func TestWritesThatBypassABatchPanic(t *testing.T) {
	d := newTestDriver(t)
	const msg = "should never reach here"

	assert.PanicsWithValue(t, msg, func() { _ = d.Set(100, []byte("k"), []byte("v")) })
	assert.PanicsWithValue(t, msg, func() { _ = d.SetSync(100, []byte("k"), []byte("v")) })
	assert.PanicsWithValue(t, msg, func() { _ = d.Delete(100, []byte("k")) })
	assert.PanicsWithValue(t, msg, func() { _ = d.DeleteSync(100, []byte("k")) })
	assert.Empty(t, rawEntries(t, d))
}

// --- history read counter ---------------------------------------------------

func TestAReadAtANonZeroHeightCountsAsAHistoryRead(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		require.Equal(t, uint64(0), d.HistoryReads(), "writing is not reading")

		get(t, d, 100, "k")
		has(t, d, 100, "k")
		get(t, d, 50, "absent")

		assert.Equal(t, uint64(3), d.HistoryReads())
	})
}

// Height 0 is served from the [0] prefix, which stays on the fast device.
func TestAReadAtHeightZeroIsNotAHistoryRead(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")

		get(t, d, 0, "k")
		has(t, d, 0, "k")
		get(t, d, 0, "absent")

		assert.Equal(t, uint64(0), d.HistoryReads())
	})
}

// A historical iterator resolves each key through Get, so the reads it makes
// are counted exactly once, by Get, and not again by the iterator.
func TestHistoricalIterationIsCountedThroughGetOnly(t *testing.T) {
	d := newTestDriver(t)
	setAt(t, d, 100, "a", "1")
	setAt(t, d, 100, "b", "2")

	it, err := d.Iterator(0, nil, nil)
	require.NoError(t, err)
	for ; it.Valid(); it.Next() {
		_ = it.Value()
	}
	require.NoError(t, it.Close())
	require.Equal(t, uint64(0), d.HistoryReads(), "iterating at height 0 reads no history")

	it, err = d.Iterator(100, nil, nil)
	require.NoError(t, err)
	var seen int
	for ; it.Valid(); it.Next() {
		_ = it.Value()
		seen++
	}
	require.NoError(t, it.Close())

	assert.Equal(t, 2, seen)
	// One Get per key, from Valid; Value is served from the cached result.
	assert.Equal(t, uint64(2), d.HistoryReads())
}

func TestTheHistoryReadCounterIsExactUnderConcurrentReaders(t *testing.T) {
	d := newTestDriver(t)
	setAt(t, d, 100, "k", "v")

	const readers, reads = 8, 200
	var wg sync.WaitGroup
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < reads; i++ {
				_, _ = d.Get(100, []byte("k"))
				_, _ = d.Has(100, []byte("k"))
				_, _ = d.Get(0, []byte("k"))
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, uint64(readers*reads*2), d.HistoryReads())
}

// assertHistoryReadFails checks that both point reads of key at height report
// a failed history read carrying cause, rather than absence.
func assertHistoryReadFails(t *testing.T, d *Driver, height int64, key string, cause error) {
	t.Helper()
	v, err := d.Get(height, []byte(key))
	assert.Nil(t, v)
	assert.ErrorIs(t, err, ErrHistoryRead)
	if cause != nil {
		assert.ErrorIs(t, err, cause)
	}

	ok, err := d.Has(height, []byte(key))
	assert.False(t, ok)
	assert.ErrorIs(t, err, ErrHistoryRead)
	if cause != nil {
		assert.ErrorIs(t, err, cause)
	}
}

func TestAHistoryIteratorErrorFailsTheReadInsteadOfReturningNil(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		cause := errors.New("table unreadable")
		breakHistoryOf(d, nil, func(it tmdb.Iterator) (tmdb.Iterator, error) {
			return &failingIterator{Iterator: it, err: cause}, nil
		})

		assertHistoryReadFails(t, d, 100, "k", cause)
		// The failure is reported even where the answer would have been
		// absence, because the store cannot know that.
		assertHistoryReadFails(t, d, 99, "k", cause)
	})
}

func TestAHistoryIteratorThatCannotBeOpenedFailsTheRead(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		cause := errors.New("cannot open")
		breakHistoryOf(d, nil, func(it tmdb.Iterator) (tmdb.Iterator, error) {
			_ = it.Close()
			return nil, cause
		})

		assertHistoryReadFails(t, d, 100, "k", cause)
	})
}

func TestAHistoricalReadOfAClosedStoreFailsInsteadOfReturningNil(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		require.NoError(t, d.session.Close())

		assertHistoryReadFails(t, d, 100, "k", leveldb.ErrClosed)
	})
}

func TestAnEmptyHistoryRecordFailsTheReadInsteadOfPanicking(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		require.NoError(t, d.session.Set([]byte(historyKey(d, "k", 100)), []byte{}))

		assertHistoryReadFails(t, d, 100, "k", nil)
	})
}

func TestAKeyWithNoVersionAtOrBelowTheHeightIsAbsentWithoutAnError(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		deleteAt(t, d, 200, "k")

		for _, height := range []int64{1, 99, 200, 5000} {
			v, err := d.Get(height, []byte("k"))
			assert.NoError(t, err, "height %d", height)
			assert.Nil(t, v, "height %d", height)

			ok, err := d.Has(height, []byte("k"))
			assert.NoError(t, err, "height %d", height)
			assert.False(t, ok, "height %d", height)
		}
		v, err := d.Get(100, []byte("never"))
		assert.NoError(t, err)
		assert.Nil(t, v)
	})
}

func TestAHistoryReadPanicFromBeneathTheDriverSurfacesAsAnError(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		// A layer beneath the driver can only report a value it cannot
		// produce by panicking, and it panics with its own typed error.
		cause := &HistoryReadError{Key: []byte("k"), Height: 100, Err: errors.New("bad frame")}
		breakHistoryOf(d, nil, func(it tmdb.Iterator) (tmdb.Iterator, error) {
			return &panickingIterator{Iterator: it, panicWith: cause}, nil
		})

		v, err := d.Get(100, []byte("k"))
		assert.Nil(t, v)
		assert.ErrorIs(t, err, ErrHistoryRead)
		assert.Same(t, cause, err, "an error that already reports a failed history read is not wrapped again")

		ok, err := d.Has(100, []byte("k"))
		assert.False(t, ok)
		assert.Same(t, cause, err)
	})
}

func TestAnUnrelatedPanicFromBeneathTheDriverIsRaisedAgain(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		for _, panicWith := range []interface{}{errors.New("unrelated"), "not an error"} {
			panicWith := panicWith
			breakHistoryOf(d, nil, func(it tmdb.Iterator) (tmdb.Iterator, error) {
				return &panickingIterator{Iterator: it, panicWith: panicWith}, nil
			})

			assert.PanicsWithValue(t, panicWith, func() { _, _ = d.Get(100, []byte("k")) })
			assert.PanicsWithValue(t, panicWith, func() { _, _ = d.Has(100, []byte("k")) })
		}
	})
}

// A table file lost from the history is the failure the cold tier makes
// likely: goleveldb opened read-only accepts a directory with a table
// missing, and only the lookup finds out.
func TestAMissingTableFileFailsAHistoricalReadInsteadOfReturningNil(t *testing.T) {
	for _, m := range driverModes {
		m := m
		t.Run(m.name, func(t *testing.T) {
			dir := t.TempDir()
			d, err := NewLevelDBDriver(&DriverConfig{Name: "test", Dir: dir, Mode: m.mode})
			require.NoError(t, err)
			for h := int64(1); h <= 50; h++ {
				commitAt(t, d, h, func(b *LevelBatch) {
					for k := 0; k < 20; k++ {
						require.NoError(t, b.Set([]byte(fmt.Sprintf("key-%02d", k)), []byte(fmt.Sprintf("value-%d-%d", k, h))))
					}
				})
			}
			// Push everything out of the journal into table files.
			require.NoError(t, d.session.DB().CompactRange(util.Range{}))
			require.NoError(t, d.session.Close())

			copied := t.TempDir()
			srcDir := filepath.Join(dir, "test.db")
			dstDir := filepath.Join(copied, "test.db")
			copyDir(t, srcDir, dstDir)

			tables, err := filepath.Glob(filepath.Join(dstDir, "*.ldb"))
			require.NoError(t, err)
			require.NotEmpty(t, tables, "the compaction wrote no table files")
			require.NoError(t, os.Remove(tables[0]))

			ro, err := tmdb.NewGoLevelDBWithOpts("test", copied, &opt.Options{ReadOnly: true})
			require.NoError(t, err, "a read-only open accepts a directory with a table missing")
			t.Cleanup(func() { _ = ro.Close() })
			damaged := &Driver{session: ro, mode: d.mode}

			failed := 0
			for k := 0; k < 20; k++ {
				key := []byte(fmt.Sprintf("key-%02d", k))
				v, err := damaged.Get(30, key)
				if err != nil {
					assert.ErrorIs(t, err, ErrHistoryRead)
					assert.ErrorIs(t, err, fs.ErrNotExist)
					failed++
					continue
				}
				assert.Equal(t, []byte(fmt.Sprintf("value-%d-30", k)), v, "a readable key reads its value, never nil")
			}
			assert.Positive(t, failed, "no read reached the missing table")
		})
	}
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dst, 0o755))
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, e.Name()))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dst, e.Name()), data, 0o644))
	}
}
