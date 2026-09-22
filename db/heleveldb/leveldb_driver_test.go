package heleveldb

import (
	"math"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
