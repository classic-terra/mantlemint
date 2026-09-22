package coldenc

import tmdb "github.com/tendermint/tm-db"

var _ tmdb.Iterator = (*iterator)(nil)

// iterator passes keys through and decodes values in Value. Both directions
// matter: the driver finds the version of a key visible at a height by
// iterating over that key's history, forward in the descending key suffix mode
// production runs, and in reverse in the ascending one.
type iterator struct {
	tmdb.Iterator
	db *DB
}

// Value decodes the current value. tmdb.Iterator.Value has no error return, so
// a value that cannot be decoded panics with a *DecodeError, which matches
// ErrDecode. The driver's history reads recover exactly that panic and return
// it as a failed history read; returning nil or the stored bytes instead would
// hand a caller an answer that looks legitimate and is not.
func (it *iterator) Value() []byte {
	stored := it.Iterator.Value()
	key := it.Iterator.Key()
	v, err := it.db.decodeFor(key, stored)
	if err != nil {
		panic(err)
	}
	return v
}
