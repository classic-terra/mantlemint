package heleveldb

import (
	"testing"

	"github.com/terra-money/mantlemint/db/rollbackable"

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

// The [0] and [1] backups are read from the store, not from the batch, and the
// [2] record is new at the batch's height, so a key written twice in one block
// still rolls back to its value before the block.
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

// --- the [2] record's synthesized inverse -----------------------------------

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

func TestAWriteReadsTheCurrentValueAndTheIndexButNotTheHistory(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		spy := &readRecorder{DB: d.session}
		b := &LevelBatch{height: 100, batch: rollbackable.NewRollbackableBatch(spy), mode: d.mode}
		t.Cleanup(func() { _ = b.Close() })

		before := rollbackable.BackupReads()
		require.NoError(t, b.Set([]byte("k"), []byte("v")))
		require.NoError(t, b.Delete([]byte("gone")))
		after := rollbackable.BackupReads()

		assert.Equal(t, []string{"\x00k", "\x01k", "\x00gone", "\x01gone"}, spy.reads)
		assert.Equal(t, uint64(0), after.ByPrefix[2]-before.ByPrefix[2])
		// Every write still records one inverse, read or not.
		assert.Equal(t, 6, b.batch.RecordCount)
	})
}

func TestASetAndThenADeleteInOneBatchRollBackToTheValueBeforeTheBatch(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		setAt(t, d, 100, "k", "v")
		before := rawEntries(t, d)

		rollback := commitAt(t, d, 200, func(b *LevelBatch) {
			require.NoError(t, b.Set([]byte("k"), []byte("a")))
			require.NoError(t, b.Delete([]byte("k")))
			require.NoError(t, b.Set([]byte("new"), []byte("n")))
			require.NoError(t, b.Delete([]byte("new")))
		})
		assert.Nil(t, get(t, d, 0, "k"))

		applyRollback(t, rollback)
		assert.Equal(t, before, rawEntries(t, d))
		assert.Equal(t, []byte("v"), get(t, d, 0, "k"))
	})
}

// applyHistory writes the same pre-block history to a store, so a test can
// compare a rolled-back store against one that never saw the block.
func applyHistory(t *testing.T, d *Driver) {
	t.Helper()
	setAt(t, d, 100, "k", "first")
	setAt(t, d, 100, "empty", "")
	deleteAt(t, d, 150, "gone")
}

func block200(t *testing.T) func(b *LevelBatch) {
	return func(b *LevelBatch) {
		require.NoError(t, b.Set([]byte("k"), []byte("second")))
		require.NoError(t, b.Delete([]byte("empty")))
		require.NoError(t, b.Set([]byte("gone"), []byte("back")))
		require.NoError(t, b.Set([]byte("new"), []byte("n")))
	}
}

// A rollback that only partly landed leaves [2] records at the block's height
// behind. Re-applying the block overwrites them and rolling it back again
// deletes them, so the store ends equal to one that never saw the block, even
// though the store the second application started from held those orphans.
func TestReapplyingABlockOverAPartialRollbackAndRollingItBackLeavesACleanStore(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		clean := newTestDriverWithMode(t, d.mode)
		applyHistory(t, clean)
		want := rawEntries(t, clean)

		applyHistory(t, d)
		commitAt(t, d, 200, block200(t))

		// Undo the [0] and [1] entries by hand, and leave the [2] records.
		for k := range rawEntries(t, d) {
			if _, ok := want[k]; !ok && k[0] != 2 {
				require.NoError(t, d.session.Delete([]byte(k)))
			}
		}
		for k, v := range want {
			if k[0] != 2 {
				require.NoError(t, d.session.Set([]byte(k), []byte(v)))
			}
		}
		orphaned := rawEntries(t, d)
		require.NotEqual(t, want, orphaned)
		require.Contains(t, orphaned, historyKey(d, "new", 200))

		rollback := commitAt(t, d, 200, block200(t))
		applyRollback(t, rollback)
		assert.Equal(t, want, rawEntries(t, d))
	})
}

// Genesis state is written at initial_height, the same height as the first
// block, so the first block overwrites genesis [2] records and its rollback
// deletes them. Re-applying the block writes them again, with the values the
// block gave them, so the store ends as if the block had never been rejected.
func TestRollingBackTheFirstBlockAndReapplyingItRestoresTheGenesisRecords(t *testing.T) {
	const initialHeight = 4_724_001
	genesis := func(b *LevelBatch) {
		require.NoError(t, b.Set([]byte("shared"), []byte("genesis")))
		require.NoError(t, b.Set([]byte("removed"), []byte("genesis")))
		require.NoError(t, b.Set([]byte("untouched"), []byte("genesis")))
	}
	block := func(b *LevelBatch) {
		require.NoError(t, b.Set([]byte("shared"), []byte("block")))
		require.NoError(t, b.Delete([]byte("removed")))
		require.NoError(t, b.Set([]byte("created"), []byte("block")))
	}

	forEachMode(t, func(t *testing.T, d *Driver) {
		accepted := newTestDriverWithMode(t, d.mode)
		commitAt(t, accepted, initialHeight, genesis)
		commitAt(t, accepted, initialHeight, block)
		want := rawEntries(t, accepted)

		commitAt(t, d, initialHeight, genesis)
		rollback := commitAt(t, d, initialHeight, block)
		applyRollback(t, rollback)

		// The rollback took the genesis records of the keys the block touched
		// with it, and restored their current values.
		rolledBack := rawEntries(t, d)
		assert.NotContains(t, rolledBack, historyKey(d, "shared", initialHeight))
		assert.NotContains(t, rolledBack, historyKey(d, "removed", initialHeight))
		assert.Contains(t, rolledBack, historyKey(d, "untouched", initialHeight))
		assert.Equal(t, []byte("genesis"), get(t, d, 0, "shared"))
		assert.Equal(t, []byte("genesis"), get(t, d, 0, "removed"))

		commitAt(t, d, initialHeight, block)
		assert.Equal(t, want, rawEntries(t, d))
	})
}
