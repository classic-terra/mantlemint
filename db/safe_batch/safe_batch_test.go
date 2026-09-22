package safe_batch

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/terra-money/mantlemint/db/heleveldb"
	"github.com/terra-money/mantlemint/db/hld"
)

var driverModes = []struct {
	name string
	mode int
}{
	{"desc", heleveldb.DriverModeKeySuffixDesc},
	{"asc", heleveldb.DriverModeKeySuffixAsc},
}

// newTestStack wires driver, height-limited db and safe batch the way sync.go
// does.
func newTestStack(t *testing.T, mode int) (*hld.HeightLimitedDB, SafeBatchDBCloser) {
	t.Helper()
	driver, err := heleveldb.NewLevelDBDriver(&heleveldb.DriverConfig{
		Name: "test",
		Dir:  t.TempDir(),
		Mode: mode,
	})
	require.NoError(t, err)
	hldb := hld.ApplyHeightLimitedDB(driver, &hld.HeightLimitedDBConfig{})
	t.Cleanup(func() { _ = hldb.Close() })
	return hldb, NewSafeBatchDB(hldb).(SafeBatchDBCloser)
}

func forEachMode(t *testing.T, fn func(t *testing.T, hldb *hld.HeightLimitedDB, db SafeBatchDBCloser)) {
	for _, m := range driverModes {
		m := m
		t.Run(m.name, func(t *testing.T) {
			hldb, db := newTestStack(t, m.mode)
			fn(t, hldb, db)
		})
	}
}

func getAt(t *testing.T, hldb *hld.HeightLimitedDB, height int64, key string) []byte {
	t.Helper()
	v, err := hldb.BranchHeightLimitedDB(height).Get([]byte(key))
	require.NoError(t, err)
	return v
}

func TestReadsDoNotSeeWritesInAnOpenBatch(t *testing.T) {
	forEachMode(t, func(t *testing.T, hldb *hld.HeightLimitedDB, db SafeBatchDBCloser) {
		hldb.SetWriteHeight(100)
		db.Open()
		require.NoError(t, db.Set([]byte("k"), []byte("v")))

		v, err := db.Get([]byte("k"))
		require.NoError(t, err)
		assert.Nil(t, v)
		ok, err := db.Has([]byte("k"))
		require.NoError(t, err)
		assert.False(t, ok)

		_, err = db.Flush()
		require.NoError(t, err)
	})
}

func TestFlushMakesTheWritesVisibleAtTheWriteHeightAndReturnsTheirRollbackBatch(t *testing.T) {
	forEachMode(t, func(t *testing.T, hldb *hld.HeightLimitedDB, db SafeBatchDBCloser) {
		hldb.SetWriteHeight(100)
		db.Open()
		require.NoError(t, db.Set([]byte("k"), []byte("v")))
		require.NoError(t, db.Set([]byte("gone"), []byte("x")))
		require.NoError(t, db.Delete([]byte("gone")))

		rollback, err := db.Flush()
		require.NoError(t, err)
		require.NotNil(t, rollback)

		v, err := db.Get([]byte("k"))
		require.NoError(t, err)
		assert.Equal(t, []byte("v"), v)
		assert.Equal(t, []byte("v"), getAt(t, hldb, 100, "k"))
		assert.Nil(t, getAt(t, hldb, 99, "k"))
		assert.Nil(t, getAt(t, hldb, 0, "gone"))

		require.NoError(t, rollback.WriteSync())
		require.NoError(t, rollback.Close())
		assert.Nil(t, getAt(t, hldb, 0, "k"))
		assert.Nil(t, getAt(t, hldb, 100, "k"))
	})
}

func TestBatchesCreatedWhileABatchIsOpenWriteIntoIt(t *testing.T) {
	forEachMode(t, func(t *testing.T, hldb *hld.HeightLimitedDB, db SafeBatchDBCloser) {
		hldb.SetWriteHeight(100)
		db.Open()

		inner := db.NewBatch()
		require.NoError(t, inner.Set([]byte("k"), []byte("v")))
		// Writing and closing the inner batch is a no-op; only Flush commits.
		require.NoError(t, inner.Write())
		require.NoError(t, inner.Close())
		assert.Nil(t, getAt(t, hldb, 0, "k"))

		_, err := db.Flush()
		require.NoError(t, err)
		assert.Equal(t, []byte("v"), getAt(t, hldb, 0, "k"))
	})
}

func TestEachFlushCommitsAtTheWriteHeightSetBeforeItsOpen(t *testing.T) {
	forEachMode(t, func(t *testing.T, hldb *hld.HeightLimitedDB, db SafeBatchDBCloser) {
		for _, h := range []int64{100, 200} {
			hldb.SetWriteHeight(h)
			db.Open()
			require.NoError(t, db.Set([]byte("k"), []byte{byte(h)}))
			_, err := db.Flush()
			require.NoError(t, err)
		}

		assert.Equal(t, []byte{100}, getAt(t, hldb, 150, "k"))
		assert.Equal(t, []byte{200}, getAt(t, hldb, 200, "k"))
		assert.Equal(t, []byte{200}, getAt(t, hldb, 0, "k"))
	})
}

// With no open batch a write falls through to the driver, which refuses
// unbatched writes.
func TestAWriteWithNoOpenBatchPanics(t *testing.T) {
	_, db := newTestStack(t, heleveldb.DriverModeKeySuffixDesc)

	assert.PanicsWithValue(t, "should never reach here", func() { _ = db.Set([]byte("k"), []byte("v")) })
	assert.PanicsWithValue(t, "should never reach here", func() { _ = db.Delete([]byte("k")) })
}

// Pinned as it is: Flush without Open calls WriteSync on a nil batch.
func TestFlushWithNoOpenBatchPanics(t *testing.T) {
	_, db := newTestStack(t, heleveldb.DriverModeKeySuffixDesc)

	assert.Panics(t, func() { _, _ = db.Flush() })
}
