package height

import (
	"fmt"

	tmjson "github.com/tendermint/tendermint/libs/json"
	tmdb "github.com/tendermint/tm-db"
)

// LoadLastKnownHeight reports the highest height the indexer has written, and
// whether it has written anything at all.
//
// The marker is set in the same batch as the block record it belongs to, so it
// can never disagree with the archive: either both landed or neither did. That
// is the only reason a single key can stand in for "how far does the archive
// go" -- the indexer database is snappy-wrapped and does not support
// iterators, so the archive cannot be scanned for its highest key.
func LoadLastKnownHeight(indexerDB tmdb.DB) (int64, bool, error) {
	recordJSON, err := indexerDB.Get(getKey())
	if err != nil {
		return 0, false, err
	}
	if recordJSON == nil {
		return 0, false, nil
	}

	var record HeightRecord
	if err := tmjson.Unmarshal(recordJSON, &record); err != nil {
		return 0, false, fmt.Errorf("the indexer's last known height is unreadable: %w", err)
	}

	return int64(record.Height), true, nil
}
