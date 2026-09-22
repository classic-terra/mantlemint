package heleveldb

import (
	"fmt"

	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/hld"
	"github.com/terra-money/mantlemint/db/rollbackable"
)

var _ hld.HeightLimitEnabledBatch = (*LevelBatch)(nil)
var _ rollbackable.HasRollbackBatch = (*LevelBatch)(nil)

// LevelBatch is one block's writes. In a single-store driver it is one
// rollbackable batch over the one store, written in one WriteSync, exactly as
// before the split. In a tiered driver it is two: batch over the warm store,
// holding current values and the iterator index, and cold over the cold store,
// holding history and the watermark.
type LevelBatch struct {
	height int64
	batch  *rollbackable.RollbackableBatch
	mode   int

	// cold is nil in a single-store driver. That is what collapses the
	// two-tier batch into one, and it follows from the driver's
	// configuration: see Driver.tiered.
	cold     *rollbackable.RollbackableBatch
	coldDB   tmdb.DB
	coldPath string

	// identity is the block this batch belongs to, taken from the driver when
	// the batch was opened. binary is the process writing it.
	identity *flushIdentity
	binary   BinaryIdentity

	// historyRecords counts the [2] records in cold. Only a genesis flush
	// holding history moves the watermark; a block's flush always does.
	historyRecords int

	// watermarkStaged is set once the watermark, or the decision not to write
	// one, has been added to cold.
	watermarkStaged bool
}

func (b *LevelBatch) keyBytesWithHeight(key []byte) []byte {
	return append(prefixDataWithHeightKey(key), serializeHeight(b.mode, b.height)...)
}

func NewLevelDBBatch(atHeight int64, driver *Driver) *LevelBatch {
	b := &LevelBatch{
		height:   atHeight,
		batch:    rollbackable.NewRollbackableBatch(driver.session),
		mode:     driver.mode,
		identity: driver.takeFlushIdentity(atHeight),
		binary:   driver.binary,
	}
	if driver.tiered {
		b.cold = rollbackable.NewRollbackableBatch(driver.cold)
		b.coldDB = driver.cold
		b.coldPath = driver.coldPath
	}
	return b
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
	if b.cold == nil {
		return b.batch.SetNew(key, value)
	}
	b.historyRecords++
	return b.cold.SetNew(key, value)
}

func (b *LevelBatch) Write() error {
	if b.cold == nil {
		return b.batch.Write()
	}
	return b.writeTiers(tmdb.Batch.Write)
}

func (b *LevelBatch) WriteSync() error {
	if b.cold == nil {
		return b.batch.WriteSync()
	}
	return b.writeTiers(tmdb.Batch.WriteSync)
}

// writeTiers commits cold, then warm, and writes warm only if cold landed. See
// orderedBatch for why the order matters.
func (b *LevelBatch) writeTiers(commit func(tmdb.Batch) error) error {
	if err := b.stageWatermark(); err != nil {
		return fmt.Errorf("block at height %d: %w", b.height, err)
	}
	if err := commit(newForwardBatch(b.batch, b.cold)); err != nil {
		return fmt.Errorf("block at height %d (cold store %s): %w", b.height, b.coldPath, err)
	}
	return nil
}

// stageWatermark adds the watermark to the cold half, and its inverse to the
// cold rollback half. Writing it in the cold batch is what makes it
// trustworthy: it commits atomically with the history it describes, so it can
// never claim history that did not land, nor miss history that did.
//
// A flush that names a block always writes the block's watermark, whether or
// not the block wrote any history. The watermark says how far the cold store
// has got, and startup compares it with the state: a block that wrote no [2]
// record but still moved the state to H would otherwise leave the watermark at
// H-1, and startup would report a history hole that is not there.
//
// The genesis flush is different, and writes a watermark only when it holds
// history and there is no watermark yet. It runs on every start. On a database
// that is already synced mm.Init does nothing and the flush is empty; if it
// wrote a watermark, every restart would drag the watermark back to the
// chain's initial height. On a database where no block has committed, genesis
// state is written again on every restart, and must not overwrite a watermark
// a block has since written. This is the watermark's only read, once per
// start. A flush that names nothing and holds no history writes nothing.
//
// The inverse is computed from this batch's height, not read back and not
// taken from the sync loop, so nothing uninitialised can reach the disk. A
// block at H rolls the watermark back to H-1 without a hash, which the
// rollback cannot know, but with this batch's binary: the binary that applied
// the block is the one rolling it back. When H is the chain's first block,
// that is also the binary that wrote the genesis state the rollback leaves
// behind, and startup needs to know it before genesis is written again. A
// genesis watermark only exists because there was none before it, so its
// inverse deletes it.
func (b *LevelBatch) stageWatermark() error {
	if b.watermarkStaged {
		return nil
	}
	id := b.identity
	if id == nil {
		if b.historyRecords == 0 {
			return nil
		}
		return fmt.Errorf("no block was named for this flush, so the cold watermark cannot say what wrote its history; " +
			"the sync loop must call SetFlushIdentity before opening each batch")
	}

	var forward Watermark
	var undo func() error
	if id.genesis {
		if b.historyRecords == 0 {
			b.watermarkStaged = true
			return nil
		}
		_, found, err := ReadWatermark(b.coldDB)
		if err != nil {
			return err
		}
		if found {
			b.watermarkStaged = true
			return nil
		}
		forward = Watermark{Kind: WatermarkGenesis, Height: b.height, Binary: b.binary}
		undo = func() error { return b.cold.RollbackBatch.Delete(watermarkKey) }
	} else {
		forward = Watermark{Kind: WatermarkBlock, Height: b.height, BlockHash: id.blockHash, Binary: b.binary}
		inverse, err := encodeWatermark(Watermark{Kind: WatermarkRolledBack, Height: b.height - 1, Binary: b.binary})
		if err != nil {
			return err
		}
		undo = func() error { return b.cold.RollbackBatch.Set(watermarkKey, inverse) }
	}

	encoded, err := encodeWatermark(forward)
	if err != nil {
		return fmt.Errorf("cannot encode the cold watermark: %w", err)
	}
	// Straight into the underlying batches, not through the rollbackable
	// Set, which would read the watermark back from the cold store to back
	// it up. The inverse is already known.
	if err := b.cold.Batch.Set(watermarkKey, encoded); err != nil {
		return err
	}
	if err := undo(); err != nil {
		return err
	}
	b.watermarkStaged = true
	return nil
}

// Close closes the forward batch, or both forward halves. It leaves the
// rollback batch open: SafeBatchDB.Flush closes the forward batch as soon as
// it is written, and the sync loop holds the rollback until the next block has
// applied. Closing it here would leave the loop holding a dead rollback at the
// one moment it is needed.
func (b *LevelBatch) Close() error {
	if b.cold == nil {
		return b.batch.Close()
	}
	return newForwardBatch(b.batch, b.cold).Close()
}

// RollbackBatch is the batch that undoes this one. With two tiers it undoes
// warm first and then cold, and stops at the first failure; see orderedBatch.
// Closing it closes both halves.
func (b *LevelBatch) RollbackBatch() tmdb.Batch {
	b.Metric()
	if b.cold == nil {
		return b.batch.RollbackBatch
	}
	return newRollbackBatch(b.batch.RollbackBatch, b.cold.RollbackBatch)
}

func (b *LevelBatch) Metric() {
	if b.cold == nil {
		fmt.Printf("[rollback-batch] rollback batch for height %d's record length %d\n",
			b.height,
			b.batch.RecordCount,
		)
		return
	}
	fmt.Printf("[rollback-batch] rollback batch for height %d's record length %d (warm %d, cold %d)\n",
		b.height,
		b.batch.RecordCount+b.cold.RecordCount,
		b.batch.RecordCount,
		b.cold.RecordCount,
	)
}
