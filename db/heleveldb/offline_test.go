package heleveldb

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/terra-money/mantlemint/db/coldenc"
	"github.com/terra-money/mantlemint/db/coldenc/coldenctest"
)

func TestTheHistoryOfAnEncodedColdStoreIsReadBackAsWrittenReadOnly(t *testing.T) {
	dirs := newTierDirs(t)
	d := openEncoded(t, dirs, DriverModeKeySuffixDesc, writeDictFile(t, coldenctest.Dictionary(testDictID)))
	_, err := newStack(t, d).flush(1, nil, true, stateWrites(0, 30, 1<<10))
	require.NoError(t, err)
	want := rawHistory(t, d.HistoryStore())
	require.Len(t, want, 30)
	require.NoError(t, d.Close())

	before := fileTree(t, dirs.cold)
	store, err := OpenHistoryReadOnly(dirs.cold, "test")
	require.NoError(t, err)
	_, isEncoding := store.(*coldenc.DB)
	assert.True(t, isEncoding, "an enveloped cold store was not opened behind the encoding")
	assert.Equal(t, want, rawHistory(t, store))
	require.NoError(t, store.Close())
	assert.Equal(t, before, fileTree(t, dirs.cold), "a read-only open changed the cold store's files")
}

func TestTheHistoryOfASingleStoreIsReadAsStored(t *testing.T) {
	dir := newLegacyStore(t)
	store, err := OpenHistoryReadOnly(dir, "test")
	require.NoError(t, err)
	defer store.Close()
	assert.NotEmpty(t, rawHistory(t, store))
}

func TestTheWarmStoreOfATwoStoreDatabaseIsRefusedAsAHistorySource(t *testing.T) {
	dirs, id := newTieredDatabase(t)
	_, err := OpenHistoryReadOnly(dirs.warm, "test")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "warm store of a two-store database")
	assert.Contains(t, err.Error(), id.String())
	assert.Contains(t, err.Error(), coldDirVariable)
}

func TestAStoreANodeHoldsCannotBeReadAndTheRefusalSaysToStopTheNode(t *testing.T) {
	dirs := newTierDirs(t)
	_ = mustOpenManaged(t, dirs.warm, dirs.cold)

	for _, dir := range []string{dirs.warm, dirs.cold} {
		_, err := OpenHistoryReadOnly(dir, "test")
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrNodeRunning)
		assert.Contains(t, err.Error(), "must be stopped")
	}
	_, _, err := ReadTopology(dirs.warm, "test")
	assert.ErrorIs(t, err, ErrNodeRunning)
}

func TestAMissingStoreIsNotCreatedByAReadOnlyOpen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	_, err := OpenHistoryReadOnly(dir, "test")
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("there is no database at %s", tierPath(dir, "test")))
	_, _, err = ReadTopology(dir, "test")
	require.Error(t, err)
	assert.Nil(t, fileTree(t, dir), "a read-only open created the path")
}

func TestReadTopologyReportsWhatTheWarmStoreRecords(t *testing.T) {
	dirs, id := newTieredDatabase(t)
	top, found, err := ReadTopology(dirs.warm, "test")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, LayoutTiered, top.Layout)
	assert.Equal(t, id, top.Identity)

	_, found, err = ReadTopology(newLegacyStore(t), "test")
	require.NoError(t, err)
	assert.False(t, found, "a store written before topology existed records none")
}

// coldenc cannot import this package, so it declares the history prefix
// itself. Were the two to differ, the encoding would envelope the wrong keys
// and leave history raw, and nothing else would notice.
func TestTheColdEncodingEnvelopesExactlyTheKeysTheDriverWritesHistoryUnder(t *testing.T) {
	require.Equal(t, []byte{coldenc.HistoryPrefix}, cDataWithHeightPrefix)
	assert.Equal(t, coldenc.HistoryPrefix, prefixDataWithHeightKey([]byte("k"))[0], "a history key does not start with the prefix the encoding envelopes")
}
