package heleveldb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tmdb "github.com/tendermint/tm-db"
)

func TestASetWritesTheCurrentValueTheIteratorIndexAndAHistoryRecord(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")

		assert.Equal(t, map[string]string{
			"\x00k":                 "v",
			"\x01k":                 "",
			historyKey(d, "k", 100): "\x00v",
		}, rawEntries(t, d))
	})
}

func TestADeleteRemovesTheCurrentValueAndMarksTheIndexAndTheHistory(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		deleteAt(t, d, 200, "k")

		assert.Equal(t, map[string]string{
			"\x01k":                 "\x01",
			historyKey(d, "k", 100): "\x00v",
			historyKey(d, "k", 200): "\x01",
		}, rawEntries(t, d))
	})
}

// Per-block atomicity: nothing a batch holds reaches the store until it is
// written.
func TestAnUnwrittenBatchLeavesTheStoreUntouched(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		before := rawEntries(t, d)

		b := NewLevelDBBatch(200, d)
		require.NoError(t, b.Set([]byte("k"), []byte("changed")))
		require.NoError(t, b.Set([]byte("new"), []byte("n")))
		require.NoError(t, b.Delete([]byte("k")))

		assert.Equal(t, before, rawEntries(t, d))
		assert.Equal(t, []byte("v"), get(t, d, 0, "k"))
		assert.Nil(t, get(t, d, 0, "new"))

		require.NoError(t, b.Close())
		assert.Equal(t, before, rawEntries(t, d))
	})
}

func applyRollback(t *testing.T, rollback tmdb.Batch) {
	t.Helper()
	require.NoError(t, rollback.WriteSync())
	require.NoError(t, rollback.Close())
}

func TestTheRollbackBatchOfASetRestoresTheStoreToItsPriorBytes(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "first")
		setAt(t, d, 100, "empty", "")
		deleteAt(t, d, 150, "gone")
		before := rawEntries(t, d)

		rollback := commitAt(t, d, 200, func(b *LevelBatch) {
			require.NoError(t, b.Set([]byte("k"), []byte("second")))
			require.NoError(t, b.Set([]byte("empty"), []byte("now full")))
			require.NoError(t, b.Set([]byte("gone"), []byte("back")))
			require.NoError(t, b.Set([]byte("new"), []byte("n")))
		})
		assert.NotEqual(t, before, rawEntries(t, d))

		applyRollback(t, rollback)
		assert.Equal(t, before, rawEntries(t, d))
		assert.Equal(t, []byte("first"), get(t, d, 0, "k"))
		assert.Equal(t, []byte{}, get(t, d, 0, "empty"))
		assert.Nil(t, get(t, d, 0, "gone"))
		assert.Nil(t, get(t, d, 0, "new"))
	})
}

func TestTheRollbackBatchOfTheFirstSetEmptiesTheStore(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		rollback := setAt(t, d, 100, "k", "v")

		applyRollback(t, rollback)
		assert.Empty(t, rawEntries(t, d))
	})
}

func TestTheRollbackBatchOfADeleteRestoresTheStoreToItsPriorBytes(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		setAt(t, d, 100, "empty", "")
		before := rawEntries(t, d)

		rollback := commitAt(t, d, 200, func(b *LevelBatch) {
			require.NoError(t, b.Delete([]byte("k")))
			require.NoError(t, b.Delete([]byte("empty")))
			require.NoError(t, b.Delete([]byte("never")))
		})
		assert.NotEqual(t, before, rawEntries(t, d))

		applyRollback(t, rollback)
		assert.Equal(t, before, rawEntries(t, d))
		assert.Equal(t, []byte("v"), get(t, d, 0, "k"))
		assert.Equal(t, []byte("v"), get(t, d, 5000, "k"))
	})
}

// The backup is read from the store, not from the batch, so a key written
// twice in one block still rolls back to its value before the block.
func TestTheRollbackBatchOfAKeyWrittenTwiceInOneBatchRestoresItsValueBeforeTheBatch(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		before := rawEntries(t, d)

		rollback := commitAt(t, d, 200, func(b *LevelBatch) {
			require.NoError(t, b.Set([]byte("k"), []byte("a")))
			require.NoError(t, b.Delete([]byte("k")))
			require.NoError(t, b.Set([]byte("k"), []byte("b")))
		})
		assert.Equal(t, []byte("b"), get(t, d, 0, "k"))

		applyRollback(t, rollback)
		assert.Equal(t, before, rawEntries(t, d))
	})
}

func TestTheRollbackBatchRecordsOneEntryPerRawWrite(t *testing.T) {
	d := newTestDriver(t)
	b := NewLevelDBBatch(100, d)
	require.NoError(t, b.Set([]byte("a"), []byte("1")))
	require.NoError(t, b.Delete([]byte("b")))

	// Each Set and Delete touches [0], [1] and [2] once.
	assert.Equal(t, 6, b.batch.RecordCount)
	require.NoError(t, b.Close())
}
