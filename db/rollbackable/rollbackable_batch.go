package rollbackable

import (
	"sync/atomic"

	tmdb "github.com/tendermint/tm-db"
)

// backupReads counts backup lookups by the first byte of the key. A batch lives
// for one block, so the counts are package-level to outlive it. What a prefix
// means is the caller's business; this package only counts the byte.
var (
	backupReads         [256]atomic.Uint64
	backupReadsEmptyKey atomic.Uint64
)

// BackupReadCounts is a snapshot of the backup lookups made since the process
// started.
type BackupReadCounts struct {
	// ByPrefix is indexed by the first byte of the key read.
	ByPrefix [256]uint64
	// EmptyKey counts lookups of a zero-length key, which has no first byte.
	EmptyKey uint64
}

// BackupReads returns the cumulative backup lookup counts. Each counter is read
// atomically, but the snapshot as a whole is not: a lookup racing it may appear
// in one prefix and not yet in the total a caller derives.
func BackupReads() BackupReadCounts {
	var c BackupReadCounts
	for i := range backupReads {
		c.ByPrefix[i] = backupReads[i].Load()
	}
	c.EmptyKey = backupReadsEmptyKey.Load()
	return c
}

func countBackupRead(key []byte) {
	if len(key) == 0 {
		backupReadsEmptyKey.Add(1)
		return
	}
	backupReads[key[0]].Add(1)
}

type HasRollbackBatch interface {
	RollbackBatch() tmdb.Batch
}

var _ tmdb.Batch = (*RollbackableBatch)(nil)

type RollbackableBatch struct {
	tmdb.Batch

	db            tmdb.DB
	RollbackBatch tmdb.Batch
	RecordCount   int
}

func NewRollbackableBatch(db tmdb.DB) *RollbackableBatch {
	return &RollbackableBatch{
		db:            db,
		Batch:         db.NewBatch(),
		RollbackBatch: db.NewBatch(),
	}
}

// revert value for key to previous state
func (b *RollbackableBatch) backup(key []byte) error {
	b.RecordCount++
	countBackupRead(key)
	data, err := b.db.Get(key)
	if err != nil {
		return err
	}
	if data == nil {
		return b.RollbackBatch.Delete(key)
	} else {
		return b.RollbackBatch.Set(key, data)
	}
}

func (b *RollbackableBatch) Set(key, value []byte) error {
	if err := b.backup(key); err != nil {
		return err
	}
	return b.Batch.Set(key, value)
}

func (b *RollbackableBatch) Delete(key []byte) error {
	if err := b.backup(key); err != nil {
		return err
	}
	return b.Batch.Delete(key)
}
