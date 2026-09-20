package height

import (
	"testing"

	"github.com/stretchr/testify/assert"
	tmjson "github.com/tendermint/tendermint/libs/json"
	tm "github.com/tendermint/tendermint/types"
	tmdb "github.com/tendermint/tm-db"
)

// The marker is what makes the archive's extent knowable at all: the indexer
// database is snappy-wrapped and supports no iterators, so there is no way to
// scan for the highest key.

func TestAnEmptyArchiveReportsNoHeightRatherThanZero(t *testing.T) {
	// Zero is a real height in principle, so "nothing indexed" must be a
	// separate answer rather than a value.
	height, indexed, err := LoadLastKnownHeight(tmdb.NewMemDB())

	assert.NoError(t, err)
	assert.False(t, indexed)
	assert.Equal(t, int64(0), height)
}

func TestTheMarkerRoundTripsThroughTheIndexer(t *testing.T) {
	db := tmdb.NewMemDB()
	batch := db.NewBatch()

	assert.NoError(t, IndexHeight(batch, &tm.Block{Header: tm.Header{Height: 4724001}}, nil, nil))
	assert.NoError(t, batch.WriteSync())
	assert.NoError(t, batch.Close())

	height, indexed, err := LoadLastKnownHeight(db)

	assert.NoError(t, err)
	assert.True(t, indexed)
	assert.Equal(t, int64(4724001), height)
}

func TestTheMarkerAdvancesWithEachBlock(t *testing.T) {
	db := tmdb.NewMemDB()

	for _, height := range []int64{4724001, 4724002, 4724003} {
		batch := db.NewBatch()
		assert.NoError(t, IndexHeight(batch, &tm.Block{Header: tm.Header{Height: height}}, nil, nil))
		assert.NoError(t, batch.WriteSync())
		assert.NoError(t, batch.Close())
	}

	height, indexed, err := LoadLastKnownHeight(db)

	assert.NoError(t, err)
	assert.True(t, indexed)
	assert.Equal(t, int64(4724003), height)
}

// A block record and the marker land in one batch, which is what lets a single
// key stand in for the archive's extent.
func TestTheMarkerAndTheBlockLandInTheSameBatch(t *testing.T) {
	db := tmdb.NewMemDB()
	batch := db.NewBatch()

	assert.NoError(t, IndexHeight(batch, &tm.Block{Header: tm.Header{Height: 4724001}}, nil, nil))

	// Nothing is visible before the batch is written.
	_, indexed, err := LoadLastKnownHeight(db)
	assert.NoError(t, err)
	assert.False(t, indexed, "the marker was visible before its batch was written")

	assert.NoError(t, batch.WriteSync())
	assert.NoError(t, batch.Close())

	_, indexed, err = LoadLastKnownHeight(db)
	assert.NoError(t, err)
	assert.True(t, indexed)
}

func TestAnUnreadableMarkerIsReportedRatherThanTreatedAsAbsent(t *testing.T) {
	db := tmdb.NewMemDB()
	assert.NoError(t, db.Set(getKey(), []byte("{not json")))

	_, _, err := LoadLastKnownHeight(db)

	assert.Error(t, err, "a corrupt marker must not read as an empty archive")
}

// The marker is JSON, so its key is part of the archive format a later run
// reads.
func TestTheMarkerFormatIsPinned(t *testing.T) {
	encoded, err := tmjson.Marshal(HeightRecord{Height: 4724001})

	assert.NoError(t, err)
	assert.Contains(t, string(encoded), `"height"`)
	assert.Equal(t, []byte("lastKnownHeight"), getKey())
}
