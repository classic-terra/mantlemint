package heleveldb

import (
	"errors"
	"fmt"

	"github.com/terra-money/mantlemint/lib/compat"

	tmdb "github.com/tendermint/tm-db"
)

var _ tmdb.Batch = (*orderedBatch)(nil)

// errOrderedBatchIsNotWritable is returned by Set and Delete on an
// orderedBatch. Its halves are filled by whoever built them; the composite
// only decides the order they commit in.
var errOrderedBatchIsNotWritable = errors.New("a two-tier batch is filled through its halves, not directly")

// orderedBatch commits two batches, one after the other, and stops at the
// first that fails. It is how one block's writes to two stores keep the single
// tmdb.Batch the layers above expect.
//
// The order is the whole point, and it is opposite in the two directions:
//
//   - Forward, the cold half commits first and the warm half second. Warm is
//     the commit point. A crash between the two leaves cold one block ahead,
//     holding history for a block the warm state has not reached; the block is
//     applied again on restart and overwrites it. The other order would leave
//     warm state at H with no history for H, and nothing would ever write it.
//
//   - Rolling back, the warm half is undone first and the cold half second,
//     which again leaves cold ahead of warm and never behind.
//
// Stopping at the first failure is what keeps cold from ever falling behind.
// If the first half fails, writing the second anyway would reverse the order
// the paragraph above depends on: a failed warm rollback followed by a cold
// one leaves warm at H with cold history ending at H-1, a hole no restart
// can see or fill. So the second half is only written once the first is on
// disk, and a failure is returned to the caller rather than worked around.
type orderedBatch struct {
	first, second         tmdb.Batch
	firstName, secondName string
}

// newForwardBatch commits cold, then warm.
func newForwardBatch(warm, cold tmdb.Batch) *orderedBatch {
	return &orderedBatch{first: cold, firstName: "cold", second: warm, secondName: "warm"}
}

// newRollbackBatch undoes warm, then cold.
func newRollbackBatch(warm, cold tmdb.Batch) *orderedBatch {
	return &orderedBatch{first: warm, firstName: "warm", second: cold, secondName: "cold"}
}

func (b *orderedBatch) Set(key, value []byte) error {
	return errOrderedBatchIsNotWritable
}

func (b *orderedBatch) Delete(key []byte) error {
	return errOrderedBatchIsNotWritable
}

func (b *orderedBatch) Write() error {
	return b.write(tmdb.Batch.Write)
}

func (b *orderedBatch) WriteSync() error {
	return b.write(tmdb.Batch.WriteSync)
}

func (b *orderedBatch) write(commit func(tmdb.Batch) error) error {
	if err := commit(b.first); err != nil {
		return fmt.Errorf("the %s half failed, so the %s half was not written: %w", b.firstName, b.secondName, err)
	}
	if err := commit(b.second); err != nil {
		return fmt.Errorf("the %s half was written but the %s half failed: %w", b.firstName, b.secondName, err)
	}
	return nil
}

// Close closes both halves, and returns both errors.
func (b *orderedBatch) Close() error {
	return compat.Join(b.first.Close(), b.second.Close())
}
