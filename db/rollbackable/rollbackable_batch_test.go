package rollbackable

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tmdb "github.com/tendermint/tm-db"
)

// readRecorder records every key read through it, so a test can see which
// reads a write costs.
type readRecorder struct {
	tmdb.DB
	reads []string
}

func (r *readRecorder) Get(key []byte) ([]byte, error) {
	r.reads = append(r.reads, string(key))
	return r.DB.Get(key)
}

func newTestDB(t *testing.T) *readRecorder {
	t.Helper()
	db, err := tmdb.NewGoLevelDB("test", t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return &readRecorder{DB: db}
}

func dump(t *testing.T, db tmdb.DB) map[string]string {
	t.Helper()
	it, err := db.Iterator(nil, nil)
	require.NoError(t, err)
	defer it.Close()
	out := map[string]string{}
	for ; it.Valid(); it.Next() {
		out[string(it.Key())] = string(it.Value())
	}
	return out
}

func write(t *testing.T, b tmdb.Batch) {
	t.Helper()
	require.NoError(t, b.WriteSync())
	require.NoError(t, b.Close())
}

func TestTheRollbackBatchUndoesEveryKindOfWrite(t *testing.T) {
	db := newTestDB(t)
	require.NoError(t, db.Set([]byte("overwritten"), []byte("old")))
	require.NoError(t, db.Set([]byte("deleted"), []byte("old")))
	require.NoError(t, db.Set([]byte("empty"), []byte{}))
	before := dump(t, db)

	b := NewRollbackableBatch(db)
	require.NoError(t, b.Set([]byte("overwritten"), []byte("new")))
	require.NoError(t, b.Delete([]byte("deleted")))
	require.NoError(t, b.Set([]byte("empty"), []byte("full")))
	require.NoError(t, b.Set([]byte("created"), []byte("new")))
	require.NoError(t, b.Delete([]byte("never existed")))
	rollback := b.RollbackBatch
	write(t, b)

	assert.Equal(t, map[string]string{
		"overwritten": "new",
		"empty":       "full",
		"created":     "new",
	}, dump(t, db))

	write(t, rollback)
	assert.Equal(t, before, dump(t, db))
}

// The backup is taken from the store at the time of the write, so it does not
// see earlier writes in the same batch.
func TestTheRollbackBatchRestoresTheValueFromBeforeTheBatch(t *testing.T) {
	db := newTestDB(t)
	require.NoError(t, db.Set([]byte("k"), []byte("old")))

	b := NewRollbackableBatch(db)
	require.NoError(t, b.Set([]byte("k"), []byte("a")))
	require.NoError(t, b.Set([]byte("k"), []byte("b")))
	rollback := b.RollbackBatch
	write(t, b)

	write(t, rollback)
	assert.Equal(t, map[string]string{"k": "old"}, dump(t, db))
}

func TestEveryWriteReadsItsKeyFromTheStoreFirst(t *testing.T) {
	db := newTestDB(t)

	b := NewRollbackableBatch(db)
	require.NoError(t, b.Set([]byte("a"), []byte("1")))
	require.NoError(t, b.Delete([]byte("b")))
	require.NoError(t, b.Set([]byte("a"), []byte("2")))

	assert.Equal(t, []string{"a", "b", "a"}, db.reads)
	assert.Equal(t, 3, b.RecordCount)
	require.NoError(t, b.Close())
}

func TestANewKeyIsWrittenWithoutAReadAndRolledBackByADelete(t *testing.T) {
	db := newTestDB(t)
	require.NoError(t, db.Set([]byte("existing"), []byte("old")))
	before := dump(t, db)

	b := NewRollbackableBatch(db)
	got := backupReadsDuring(func() {
		require.NoError(t, b.SetNew([]byte("\x02new"), []byte("v")))
		require.NoError(t, b.SetNew([]byte("\x02new"), []byte("w")))
	})
	rollback := b.RollbackBatch
	assert.Empty(t, db.reads)
	assert.Equal(t, BackupReadCounts{}, got)
	assert.Equal(t, 2, b.RecordCount)
	write(t, b)
	assert.Equal(t, "w", dump(t, db)["\x02new"])

	write(t, rollback)
	assert.Equal(t, before, dump(t, db))
}

// The caller vouches that the key is new. If it was not, the rollback deletes
// it rather than restoring it; that is the caller's contract to keep.
func TestANewKeyThatAlreadyExistedIsDeletedByTheRollback(t *testing.T) {
	db := newTestDB(t)
	require.NoError(t, db.Set([]byte("k"), []byte("old")))

	b := NewRollbackableBatch(db)
	require.NoError(t, b.SetNew([]byte("k"), []byte("new")))
	rollback := b.RollbackBatch
	write(t, b)

	write(t, rollback)
	assert.Empty(t, dump(t, db))
}

func TestClosingTheBatchLeavesTheRollbackBatchUsable(t *testing.T) {
	db := newTestDB(t)
	require.NoError(t, db.Set([]byte("k"), []byte("old")))

	b := NewRollbackableBatch(db)
	require.NoError(t, b.Set([]byte("k"), []byte("new")))
	write(t, b)

	write(t, b.RollbackBatch)
	assert.Equal(t, map[string]string{"k": "old"}, dump(t, db))
}

// --- backup read counter ----------------------------------------------------

// The counters are process-wide, so each test measures the change it causes.
func backupReadsDuring(fn func()) BackupReadCounts {
	before := BackupReads()
	fn()
	after := BackupReads()

	var d BackupReadCounts
	for i := range d.ByPrefix {
		d.ByPrefix[i] = after.ByPrefix[i] - before.ByPrefix[i]
	}
	d.EmptyKey = after.EmptyKey - before.EmptyKey
	return d
}

func TestABackupLookupIsCountedUnderTheFirstByteOfItsKey(t *testing.T) {
	db := newTestDB(t)
	b := NewRollbackableBatch(db)
	t.Cleanup(func() { _ = b.Close() })

	got := backupReadsDuring(func() {
		require.NoError(t, b.Set([]byte("\x02history"), []byte("v")))
		require.NoError(t, b.Delete([]byte("\x02history")))
		require.NoError(t, b.Set([]byte("\x00current"), []byte("v")))
	})

	var want BackupReadCounts
	want.ByPrefix[2] = 2
	want.ByPrefix[0] = 1
	assert.Equal(t, want, got)
}

func TestABackupLookupOfAnEmptyKeyIsCountedApart(t *testing.T) {
	db := newTestDB(t)
	b := NewRollbackableBatch(db)
	t.Cleanup(func() { _ = b.Close() })

	got := backupReadsDuring(func() {
		// tm-db refuses an empty key, but the lookup is still attempted and counted.
		_ = b.Set([]byte{}, []byte("v"))
	})

	assert.Equal(t, BackupReadCounts{EmptyKey: 1}, got)
}

// The sync loop builds one batch at a time, but nothing in this package relies
// on that, so the counters must not lose lookups made concurrently.
func TestBackupReadCountsAreExactUnderConcurrentBatches(t *testing.T) {
	db, err := tmdb.NewGoLevelDB("test", t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	const writers, writes = 8, 200
	got := backupReadsDuring(func() {
		var wg sync.WaitGroup
		for w := 0; w < writers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				b := NewRollbackableBatch(db)
				defer b.Close()
				for i := 0; i < writes; i++ {
					_ = b.Set([]byte{2, byte(i)}, []byte("v"))
					_ = b.Set([]byte{1, byte(i)}, []byte("v"))
				}
			}()
		}
		wg.Wait()
	})

	assert.Equal(t, uint64(writers*writes), got.ByPrefix[2])
	assert.Equal(t, uint64(writers*writes), got.ByPrefix[1])
	assert.Equal(t, uint64(0), got.ByPrefix[0])
}
