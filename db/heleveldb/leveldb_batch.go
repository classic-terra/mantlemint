package heleveldb

import (
	"fmt"

	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/hld"
	"github.com/terra-money/mantlemint/db/rollbackable"
)

var _ hld.HeightLimitEnabledBatch = (*LevelBatch)(nil)
var _ rollbackable.HasRollbackBatch = (*LevelBatch)(nil)

type LevelBatch struct {
	height int64
	batch  *rollbackable.RollbackableBatch
	mode   int
}

func (b *LevelBatch) keyBytesWithHeight(key []byte) []byte {
	return append(prefixDataWithHeightKey(key), serializeHeight(b.mode, b.height)...)
}

func NewLevelDBBatch(atHeight int64, driver *Driver) *LevelBatch {
	return &LevelBatch{
		height: atHeight,
		batch:  rollbackable.NewRollbackableBatch(driver.session),
		mode:   driver.mode,
	}
}

func (b *LevelBatch) Set(key, value []byte) error {
	newKey := b.keyBytesWithHeight(key)

	// make fixed size byte slice for performance
	buf := make([]byte, 0, len(value)+1)
	buf = append(buf, byte(0)) // 0 => not deleted
	buf = append(buf, value...)

	if err := b.batch.Set(prefixCurrentDataKey(key), buf[1:]); err != nil {
		return err
	}
	if err := b.batch.Set(prefixKeysForIteratorKey(key), []byte{}); err != nil {
		return err
	}
	return b.setHistory(newKey, buf)
}

func (b *LevelBatch) Delete(key []byte) error {
	newKey := b.keyBytesWithHeight(key)

	buf := []byte{1}

	if err := b.batch.Delete(prefixCurrentDataKey(key)); err != nil {
		return err
	}
	if err := b.batch.Set(prefixKeysForIteratorKey(key), buf); err != nil {
		return err
	}
	return b.setHistory(newKey, buf)
}

// setHistory writes the [2] record for this batch's height without reading the
// record's prior value, because [2] is the history a split moves onto the cold
// device, and a backup read there costs one random read per write. The [0] and
// [1] entries keep their read-before-write backup: they are real overwrites,
// and their inverse needs the value they replace.
//
// The record key ends in this batch's height, so it is new at that height and
// deleting it undoes it. The one exception is a record the store already holds
// at the same height: genesis state at initial_height shares its height with
// the first block, and a rollback that only partly landed leaves records behind.
// Deleting those is still correct because of an invariant the sync loop keeps:
// every rollback is followed by a process exit and a re-application of the same
// height before any later block, and that re-application rewrites every record
// it deleted. Restoring the prior value by reading it would make no difference
// to the store and would put a cold read back on every write.
func (b *LevelBatch) setHistory(key, value []byte) error {
	return b.batch.SetNew(key, value)
}

func (b *LevelBatch) Write() error {
	return b.batch.Write()
}

func (b *LevelBatch) WriteSync() error {
	return b.batch.WriteSync()
}

func (b *LevelBatch) Close() error {
	return b.batch.Close()
}

func (b *LevelBatch) RollbackBatch() tmdb.Batch {
	b.Metric()
	return b.batch.RollbackBatch
}

func (b *LevelBatch) Metric() {
	fmt.Printf("[rollback-batch] rollback batch for height %d's record length %d\n",
		b.height,
		b.batch.RecordCount,
	)
}
