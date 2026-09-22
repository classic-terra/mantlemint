package coldenc

import tmdb "github.com/tendermint/tm-db"

var _ tmdb.Batch = (*batch)(nil)

// batch encodes history values as they are added, so what a block commits to
// the cold store is already in its stored form. Deletes carry no value and pass
// through, as do Write, WriteSync and Close.
type batch struct {
	tmdb.Batch
	db *DB
}

func (b *batch) Set(key, value []byte) error {
	return b.Batch.Set(key, b.db.encodeFor(key, value))
}
