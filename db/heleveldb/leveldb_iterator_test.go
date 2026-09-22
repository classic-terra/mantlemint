package heleveldb

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tmdb "github.com/tendermint/tm-db"
)

func drain(t *testing.T, it tmdb.Iterator) (keys, values []string) {
	t.Helper()
	for ; it.Valid(); it.Next() {
		keys = append(keys, string(it.Key()))
		values = append(values, string(it.Value()))
	}
	require.NoError(t, it.Close())
	return keys, values
}

// seedIteratorHistory writes a small history:
//
//	100: a=a1, b=b1, c=c1, e=""
//	200: b=b2, d=d1
//	300: delete c
func seedIteratorHistory(t *testing.T, d *Driver) {
	commitAt(t, d, 100, func(b *LevelBatch) {
		// written out of order on purpose
		for _, kv := range [][2]string{{"c", "c1"}, {"a", "a1"}, {"e", ""}, {"b", "b1"}} {
			require.NoError(t, b.Set([]byte(kv[0]), []byte(kv[1])))
		}
	})
	commitAt(t, d, 200, func(b *LevelBatch) {
		require.NoError(t, b.Set([]byte("b"), []byte("b2")))
		require.NoError(t, b.Set([]byte("d"), []byte("d1")))
	})
	deleteAt(t, d, 300, "c")
}

func TestTheLatestIteratorReturnsCurrentValuesInKeyOrder(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		seedIteratorHistory(t, d)

		it, err := d.Iterator(0, nil, nil)
		require.NoError(t, err)
		keys, values := drain(t, it)
		assert.Equal(t, []string{"a", "b", "d", "e"}, keys)
		assert.Equal(t, []string{"a1", "b2", "d1", ""}, values)

		rit, err := d.ReverseIterator(0, nil, nil)
		require.NoError(t, err)
		keys, _ = drain(t, rit)
		assert.Equal(t, []string{"e", "d", "b", "a"}, keys)

		it, err = d.Iterator(0, []byte("b"), []byte("e"))
		require.NoError(t, err)
		keys, _ = drain(t, it)
		assert.Equal(t, []string{"b", "d"}, keys)
	})
}

func TestAHistoricalIteratorReturnsTheKeysVisibleAtItsHeight(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		seedIteratorHistory(t, d)

		cases := []struct {
			height int64
			keys   []string
			values []string
		}{
			{99, nil, nil},
			{100, []string{"a", "b", "c", "e"}, []string{"a1", "b1", "c1", ""}},
			{150, []string{"a", "b", "c", "e"}, []string{"a1", "b1", "c1", ""}},
			{200, []string{"a", "b", "c", "d", "e"}, []string{"a1", "b2", "c1", "d1", ""}},
			{299, []string{"a", "b", "c", "d", "e"}, []string{"a1", "b2", "c1", "d1", ""}},
			// c was deleted at 300, so from 300 on it is skipped.
			{300, []string{"a", "b", "d", "e"}, []string{"a1", "b2", "d1", ""}},
			{5000, []string{"a", "b", "d", "e"}, []string{"a1", "b2", "d1", ""}},
		}
		for _, c := range cases {
			it, err := d.Iterator(c.height, nil, nil)
			require.NoError(t, err)
			keys, values := drain(t, it)
			assert.Equal(t, c.keys, keys, "height %d", c.height)
			assert.Equal(t, c.values, values, "height %d", c.height)
		}
	})
}

func TestAHistoricalReverseIteratorWalksTheSameKeysBackwards(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		seedIteratorHistory(t, d)

		rit, err := d.ReverseIterator(250, nil, nil)
		require.NoError(t, err)
		keys, values := drain(t, rit)
		assert.Equal(t, []string{"e", "d", "c", "b", "a"}, keys)
		assert.Equal(t, []string{"", "d1", "c1", "b2", "a1"}, values)

		rit, err = d.ReverseIterator(300, []byte("b"), []byte("e"))
		require.NoError(t, err)
		keys, _ = drain(t, rit)
		assert.Equal(t, []string{"d", "b"}, keys)
	})
}

func TestAHistoricalIterationPanicsWhenOneKeyCannotBeReadInsteadOfEndingShort(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		seedIteratorHistory(t, d)
		cause := errors.New("table unreadable")
		breakHistoryOf(d, []byte("c"), func(it tmdb.Iterator) (tmdb.Iterator, error) {
			return &failingIterator{Iterator: it, err: cause}, nil
		})

		for _, reverse := range []bool{false, true} {
			var it tmdb.Iterator
			var err error
			if reverse {
				it, err = d.ReverseIterator(200, nil, nil)
			} else {
				it, err = d.Iterator(200, nil, nil)
			}
			require.NoError(t, err)

			var seen []string
			perr := recoverError(t, func() {
				for ; it.Valid(); it.Next() {
					seen = append(seen, string(it.Key()))
				}
			})
			require.NoError(t, it.Close())

			assert.ErrorIs(t, perr, ErrHistoryRead, "reverse=%v", reverse)
			assert.ErrorIs(t, perr, cause, "reverse=%v", reverse)
			if reverse {
				assert.Equal(t, []string{"e", "d"}, seen)
			} else {
				assert.Equal(t, []string{"a", "b"}, seen)
			}
		}
	})
}

func TestAHistoricalIteratorValuePanicsWithTheReadError(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		seedIteratorHistory(t, d)
		it, err := d.Iterator(200, nil, nil)
		require.NoError(t, err)
		defer it.Close()
		require.True(t, it.Valid())
		it.Next() // past the cached value of "a", onto "b"

		cause := errors.New("table unreadable")
		breakHistoryOf(d, []byte("b"), func(it tmdb.Iterator) (tmdb.Iterator, error) {
			return &failingIterator{Iterator: it, err: cause}, nil
		})

		perr := recoverError(t, func() { it.Value() })
		assert.ErrorIs(t, perr, ErrHistoryRead)
		assert.ErrorIs(t, perr, cause)
	})
}

func TestIterationAtHeightZeroDoesNotReadTheHistory(t *testing.T) {
	forEachMode(t, func(t *testing.T, d *Driver) {
		seedIteratorHistory(t, d)
		breakHistoryOf(d, nil, func(it tmdb.Iterator) (tmdb.Iterator, error) {
			return &failingIterator{Iterator: it, err: errors.New("table unreadable")}, nil
		})

		it, err := d.Iterator(0, nil, nil)
		require.NoError(t, err)
		keys, values := drain(t, it)
		assert.Equal(t, []string{"a", "b", "d", "e"}, keys)
		assert.Equal(t, []string{"a1", "b2", "d1", ""}, values)

		rit, err := d.ReverseIterator(0, nil, nil)
		require.NoError(t, err)
		keys, _ = drain(t, rit)
		assert.Equal(t, []string{"e", "d", "b", "a"}, keys)
	})
}
