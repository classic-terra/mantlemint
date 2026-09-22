package heleveldb

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/rollbackable"
)

// spyBatch records what happens to it in a log shared with other spies, so a
// test can see the order two batches were committed in.
type spyBatch struct {
	tmdb.Batch
	name     string
	log      *[]string
	writeErr error
	closeErr error
}

func (s *spyBatch) Write() error {
	*s.log = append(*s.log, s.name+" write")
	if s.writeErr != nil {
		return s.writeErr
	}
	return s.Batch.Write()
}

func (s *spyBatch) WriteSync() error {
	*s.log = append(*s.log, s.name+" writesync")
	if s.writeErr != nil {
		return s.writeErr
	}
	return s.Batch.WriteSync()
}

func (s *spyBatch) Close() error {
	*s.log = append(*s.log, s.name+" close")
	_ = s.Batch.Close()
	return s.closeErr
}

func newSpy(name string, log *[]string) *spyBatch {
	return &spyBatch{Batch: tmdb.NewMemDB().NewBatch(), name: name, log: log}
}

func TestTheForwardBatchCommitsColdBeforeWarm(t *testing.T) {
	for _, sync := range []bool{false, true} {
		var log []string
		warm, cold := newSpy("warm", &log), newSpy("cold", &log)
		b := newForwardBatch(warm, cold)
		if sync {
			require.NoError(t, b.WriteSync())
			assert.Equal(t, []string{"cold writesync", "warm writesync"}, log)
		} else {
			require.NoError(t, b.Write())
			assert.Equal(t, []string{"cold write", "warm write"}, log)
		}
	}
}

func TestTheRollbackBatchUndoesWarmBeforeCold(t *testing.T) {
	for _, sync := range []bool{false, true} {
		var log []string
		warm, cold := newSpy("warm", &log), newSpy("cold", &log)
		b := newRollbackBatch(warm, cold)
		if sync {
			require.NoError(t, b.WriteSync())
			assert.Equal(t, []string{"warm writesync", "cold writesync"}, log)
		} else {
			require.NoError(t, b.Write())
			assert.Equal(t, []string{"warm write", "cold write"}, log)
		}
	}
}

func TestAFailedColdCommitIsNotFollowedByWarm(t *testing.T) {
	var log []string
	warm, cold := newSpy("warm", &log), newSpy("cold", &log)
	cause := errors.New("cold device gone")
	cold.writeErr = cause

	err := newForwardBatch(warm, cold).WriteSync()
	assert.ErrorIs(t, err, cause)
	assert.Equal(t, []string{"cold writesync"}, log)
}

func TestAFailedWarmRollbackLeavesColdUntouched(t *testing.T) {
	var log []string
	warm, cold := newSpy("warm", &log), newSpy("cold", &log)
	cause := errors.New("warm device gone")
	warm.writeErr = cause

	err := newRollbackBatch(warm, cold).WriteSync()
	assert.ErrorIs(t, err, cause)
	assert.Contains(t, err.Error(), "cold half was not written")
	assert.Equal(t, []string{"warm writesync"}, log)
}

func TestAFailedSecondHalfIsReportedAfterTheFirstLanded(t *testing.T) {
	var log []string
	warm, cold := newSpy("warm", &log), newSpy("cold", &log)
	cause := errors.New("cold device gone")
	cold.writeErr = cause

	err := newRollbackBatch(warm, cold).WriteSync()
	assert.ErrorIs(t, err, cause)
	assert.Contains(t, err.Error(), "warm half was written")
	assert.Equal(t, []string{"warm writesync", "cold writesync"}, log)
}

func TestClosingATwoTierBatchClosesBothHalvesAndReportsBothErrors(t *testing.T) {
	var log []string
	warm, cold := newSpy("warm", &log), newSpy("cold", &log)
	warmErr, coldErr := errors.New("warm close"), errors.New("cold close")
	warm.closeErr, cold.closeErr = warmErr, coldErr

	err := newRollbackBatch(warm, cold).Close()
	assert.ErrorIs(t, err, warmErr)
	assert.ErrorIs(t, err, coldErr)
	assert.ElementsMatch(t, []string{"warm close", "cold close"}, log)
}

func TestATwoTierBatchCannotBeWrittenToDirectly(t *testing.T) {
	var log []string
	b := newRollbackBatch(newSpy("warm", &log), newSpy("cold", &log))
	assert.ErrorIs(t, b.Set([]byte("k"), []byte("v")), errOrderedBatchIsNotWritable)
	assert.ErrorIs(t, b.Delete([]byte("k")), errOrderedBatchIsNotWritable)
}

// spyDB hands out spy batches, so a LevelBatch built over it shows the order
// its halves commit in.
type spyDB struct {
	tmdb.DB
	name string
	log  *[]string
}

func (s *spyDB) NewBatch() tmdb.Batch {
	return &spyBatch{Batch: s.DB.NewBatch(), name: s.name, log: s.log}
}

// The same orders, observed through a whole two-tier LevelBatch rather than
// the composite alone: the block's forward batch goes cold first, its rollback
// warm first, and closing the forward batch touches neither rollback half.
func TestATwoTierBlockCommitsColdFirstAndRollsBackWarmFirst(t *testing.T) {
	var log []string
	warmDB := &spyDB{DB: tmdb.NewMemDB(), name: "warm", log: &log}
	coldDB := &spyDB{DB: tmdb.NewMemDB(), name: "cold", log: &log}
	b := &LevelBatch{
		height:   7,
		mode:     DriverModeKeySuffixDesc,
		batch:    rollbackable.NewRollbackableBatch(warmDB),
		cold:     rollbackable.NewRollbackableBatch(coldDB),
		coldDB:   coldDB,
		binary:   testBinary,
		identity: &flushIdentity{height: 7, blockHash: []byte("hash-7")},
	}
	require.NoError(t, b.Set([]byte("k"), []byte("v")))

	rollback := b.RollbackBatch()
	require.NoError(t, b.WriteSync())
	assert.Equal(t, []string{"cold writesync", "warm writesync"}, log)

	log = nil
	require.NoError(t, b.Close())
	assert.ElementsMatch(t, []string{"cold close", "warm close"}, log, "only the two forward halves are closed")

	log = nil
	require.NoError(t, rollback.WriteSync())
	assert.Equal(t, []string{"warm writesync", "cold writesync"}, log)
}
