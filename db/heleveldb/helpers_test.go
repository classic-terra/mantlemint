package heleveldb

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tmdb "github.com/tendermint/tm-db"
)

var driverModes = []struct {
	name string
	mode int
}{
	{"desc", DriverModeKeySuffixDesc},
	{"asc", DriverModeKeySuffixAsc},
}

func newTestDriver(t *testing.T) *Driver {
	t.Helper()
	return newTestDriverWithMode(t, DriverModeKeySuffixDesc)
}

// testDriverFactory, when set, opens the driver newTestDriverWithMode returns,
// so that the characterization tests can be run unchanged against another
// configuration of the store. See coldenc_test.go.
var testDriverFactory func(t *testing.T, mode int) *Driver

func newTestDriverWithMode(t *testing.T, mode int) *Driver {
	t.Helper()
	if testDriverFactory != nil {
		return testDriverFactory(t, mode)
	}
	d, err := NewLevelDBDriver(&DriverConfig{
		Name: "test",
		Dir:  t.TempDir(),
		Mode: mode,
	})
	assert.Nil(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// forEachMode runs fn against a fresh driver in every key suffix mode, because
// both modes must answer every read the same way.
func forEachMode(t *testing.T, fn func(t *testing.T, d *Driver)) {
	for _, m := range driverModes {
		m := m
		t.Run(m.name, func(t *testing.T) {
			fn(t, newTestDriverWithMode(t, m.mode))
		})
	}
}

// commitAt writes one batch at a height the way a block commit does, and
// returns the batch that undoes it.
func commitAt(t *testing.T, d *Driver, height int64, fn func(b *LevelBatch)) tmdb.Batch {
	t.Helper()
	if d.tiered {
		// A tiered batch writes the cold watermark, which names the block;
		// the sync loop names it before opening the batch.
		d.SetFlushIdentity(height, hashOf(height), false)
	}
	b := NewLevelDBBatch(height, d)
	fn(b)
	rollback := b.RollbackBatch()
	require.NoError(t, b.WriteSync())
	require.NoError(t, b.Close())
	return rollback
}

func setAt(t *testing.T, d *Driver, height int64, key, value string) tmdb.Batch {
	t.Helper()
	return commitAt(t, d, height, func(b *LevelBatch) {
		require.NoError(t, b.Set([]byte(key), []byte(value)))
	})
}

func deleteAt(t *testing.T, d *Driver, height int64, key string) tmdb.Batch {
	t.Helper()
	return commitAt(t, d, height, func(b *LevelBatch) {
		require.NoError(t, b.Delete([]byte(key)))
	})
}

func get(t *testing.T, d *Driver, height int64, key string) []byte {
	t.Helper()
	v, err := d.Get(height, []byte(key))
	require.NoError(t, err)
	return v
}

func has(t *testing.T, d *Driver, height int64, key string) bool {
	t.Helper()
	ok, err := d.Has(height, []byte(key))
	require.NoError(t, err)
	return ok
}

// rawEntries dumps every key and value in the underlying goleveldb, below the
// height-limited layout, so a test can compare stores byte for byte.
func rawEntries(t *testing.T, d *Driver) map[string]string {
	t.Helper()
	it, err := d.session.Iterator(nil, nil)
	assert.Nil(t, err)
	defer it.Close()
	out := map[string]string{}
	for ; it.Valid(); it.Next() {
		out[string(it.Key())] = string(it.Value())
	}
	return out
}

func historyKey(d *Driver, key string, height int64) string {
	return string(prefixDataWithHeightKey([]byte(key))) + string(serializeHeight(d.mode, height))
}

// faultyHistory stands in for the store beneath the driver's history reads,
// passing everything through to the real store except the iterators that
// wrap decides to break. It exists because a real goleveldb cannot be made to
// fail one read on demand.
type faultyHistory struct {
	tmdb.DB
	wrap func(start []byte, it tmdb.Iterator) (tmdb.Iterator, error)
}

func (f *faultyHistory) Iterator(start, end []byte) (tmdb.Iterator, error) {
	it, err := f.DB.Iterator(start, end)
	if err != nil {
		return nil, err
	}
	return f.wrap(start, it)
}

func (f *faultyHistory) ReverseIterator(start, end []byte) (tmdb.Iterator, error) {
	it, err := f.DB.ReverseIterator(start, end)
	if err != nil {
		return nil, err
	}
	return f.wrap(start, it)
}

// breakHistoryOf makes every history read of key go through wrap, and leaves
// every other key readable. A nil key breaks every history read.
func breakHistoryOf(d *Driver, key []byte, wrap func(it tmdb.Iterator) (tmdb.Iterator, error)) {
	prefix := prefixDataWithHeightKey(key)
	// Break the store history lives in, but never wrap an earlier break: a
	// second call replaces the first rather than stacking on top of it.
	base := d.historyDB()
	if earlier, ok := base.(*faultyHistory); ok {
		base = earlier.DB
	}
	d.cold = &faultyHistory{
		DB: base,
		wrap: func(start []byte, it tmdb.Iterator) (tmdb.Iterator, error) {
			if key != nil && !bytes.HasPrefix(start, prefix) {
				return it, nil
			}
			return wrap(it)
		},
	}
}

// failingIterator is an iterator that stopped because it could not read, the
// way goleveldb reports a missing or corrupt table.
type failingIterator struct {
	tmdb.Iterator
	err error
}

func (f *failingIterator) Valid() bool  { return false }
func (f *failingIterator) Error() error { return f.err }

// panickingIterator is still valid but cannot produce its value, the way a
// decoding layer beneath the driver reports a value it cannot decode.
type panickingIterator struct {
	tmdb.Iterator
	panicWith interface{}
}

func (p *panickingIterator) Value() []byte { panic(p.panicWith) }

// recoverError runs fn and returns the error it panicked with, or nil if it
// did not panic. A panic that is not an error fails the test.
func recoverError(t *testing.T, fn func()) (err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(error)
			require.True(t, ok, "panicked with a non-error %v", r)
			err = e
		}
	}()
	fn()
	return nil
}
