package heleveldb

import (
	"errors"
	"fmt"
	"math"
	"sync/atomic"

	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/hld"
	"github.com/terra-money/mantlemint/lib"
)

type Driver struct {
	session *tmdb.GoLevelDB
	mode    int

	// historyReads counts point reads that reach the [2] history prefix, which
	// is what a later split would move onto the cold device. Historical
	// iteration resolves every key through Get, so it is counted there.
	historyReads atomic.Uint64

	// history, when set, replaces session for the history point reads in Get
	// and Has. Only tests set it, to inject failures that a real goleveldb
	// cannot produce on demand.
	history tmdb.DB
}

func (d *Driver) historyDB() tmdb.DB {
	if d.history != nil {
		return d.history
	}
	return d.session
}

// HistoryReads is the number of Get and Has calls at a non-zero height since
// the driver was opened. Reads at height 0 are served from the [0] prefix and
// are not counted.
func (d *Driver) HistoryReads() uint64 {
	return d.historyReads.Load()
}

func NewLevelDBDriver(config *DriverConfig) (*Driver, error) {
	ldb, err := tmdb.NewGoLevelDB(config.Name, config.Dir)
	if err != nil {
		return nil, err
	}

	return &Driver{
		session: ldb,
		mode:    config.Mode,
	}, nil
}

func (d *Driver) newInnerIterator(requestHeight int64, pdb *tmdb.PrefixDB) (tmdb.Iterator, error) {
	if d.mode == DriverModeKeySuffixAsc {
		heightEnd := lib.UintToBigEndian(uint64(requestHeight + 1))
		return pdb.ReverseIterator(nil, heightEnd)
	} else {
		heightStart := lib.UintToBigEndian(math.MaxUint64 - uint64(requestHeight))
		return pdb.Iterator(heightStart, nil)
	}
}

func (d *Driver) Get(maxHeight int64, key []byte) ([]byte, error) {
	if maxHeight == 0 {
		return d.session.Get(prefixCurrentDataKey(key))
	}
	value, found, err := d.readHistory(maxHeight, key)
	if err != nil || !found {
		return nil, err
	}
	return value, nil
}

func (d *Driver) Has(maxHeight int64, key []byte) (bool, error) {
	if maxHeight == 0 {
		return d.session.Has(prefixCurrentDataKey(key))
	}
	_, found, err := d.readHistory(maxHeight, key)
	return found, err
}

// readHistory finds the newest history record of key at or below maxHeight.
// It reports found as false only when there is no such record or the record
// is a deletion. Every failure to read the record is an ErrHistoryRead,
// because a nil value is otherwise indistinguishable from a key that was
// never written.
func (d *Driver) readHistory(maxHeight int64, key []byte) (value []byte, found bool, err error) {
	var requestHeight = hld.Height(maxHeight).CurrentOrLatest().ToInt64()
	var requestHeightMin = hld.Height(0).CurrentOrNever().ToInt64()

	// check if requestHeightMin is
	if requestHeightMin > requestHeight {
		return nil, false, fmt.Errorf("invalid height")
	}

	d.historyReads.Add(1)

	// tmdb.Iterator.Value returns no error, so a layer beneath the driver that
	// fails to produce a value (a decoder, say) can only panic. It panics with
	// an ErrHistoryRead, which is turned back into an error here. Any other
	// panic is not ours to interpret and is raised again.
	defer func() {
		if r := recover(); r != nil {
			if rerr, ok := r.(error); ok && errors.Is(rerr, ErrHistoryRead) {
				value, found, err = nil, false, rerr
				return
			}
			panic(r)
		}
	}()

	pdb := tmdb.NewPrefixDB(d.historyDB(), prefixDataWithHeightKey(key))

	iter, err := d.newInnerIterator(requestHeight, pdb)
	if err != nil {
		return nil, false, newHistoryReadError(maxHeight, key, err)
	}
	defer iter.Close()

	// in tm-db@v0.6.4, key not found is NOT an error, but an iterator that
	// stopped because it could not read is invalid too, so only an invalid
	// iterator without an error means absence.
	if !iter.Valid() {
		if err := iter.Error(); err != nil {
			return nil, false, newHistoryReadError(maxHeight, key, err)
		}
		return nil, false, nil
	}

	record := iter.Value()
	if len(record) == 0 {
		// Every record the batch writes starts with a deletion flag, so an
		// empty record is damage, not an empty value.
		return nil, false, newHistoryReadError(maxHeight, key, errors.New("empty history record"))
	}
	if record[0] == 1 {
		return nil, false, nil
	}
	if len(record) > 1 {
		return record[1:], true, nil
	}
	return []byte{}, true, nil
}

func (d *Driver) Set(atHeight int64, key, value []byte) error {
	// should never reach here, all should be batched in tiered+hld
	panic("should never reach here")
}

func (d *Driver) SetSync(atHeight int64, key, value []byte) error {
	// should never reach here, all should be batched in tiered+hld
	panic("should never reach here")
}

func (d *Driver) Delete(atHeight int64, key []byte) error {
	// should never reach here, all should be batched in tiered+hld
	panic("should never reach here")
}

func (d *Driver) DeleteSync(atHeight int64, key []byte) error {
	return d.Delete(atHeight, key)
}

func (d *Driver) Iterator(maxHeight int64, start, end []byte) (hld.HeightLimitEnabledIterator, error) {
	if maxHeight == 0 {
		pdb := tmdb.NewPrefixDB(d.session, cCurrentDataPrefix)
		return pdb.Iterator(start, end)
	}
	return NewLevelDBIterator(d, maxHeight, start, end)
}

func (d *Driver) ReverseIterator(maxHeight int64, start, end []byte) (hld.HeightLimitEnabledIterator, error) {
	if maxHeight == 0 {
		pdb := tmdb.NewPrefixDB(d.session, cCurrentDataPrefix)
		return pdb.ReverseIterator(start, end)
	}
	return NewLevelDBReverseIterator(d, maxHeight, start, end)
}

func (d *Driver) Close() error {
	d.session.Close()
	return nil
}

func (d *Driver) NewBatch(atHeight int64) hld.HeightLimitEnabledBatch {
	return NewLevelDBBatch(atHeight, d)
}

// TODO: Implement me
func (d *Driver) Print() error {
	return nil
}

func (d *Driver) Stats() map[string]string {
	return nil
}
