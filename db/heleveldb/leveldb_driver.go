package heleveldb

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sync"

	"github.com/terra-money/mantlemint/lib/compat"

	"github.com/syndtr/goleveldb/leveldb/filter"
	"github.com/syndtr/goleveldb/leveldb/opt"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/coldenc"
	"github.com/terra-money/mantlemint/db/hld"
	"github.com/terra-money/mantlemint/lib"
)

type Driver struct {
	// session is the warm store: current values, the iterator index, and every
	// other prefix except history.
	session *tmdb.GoLevelDB

	// cold holds history, the [2] prefix. In a single-store deployment it is
	// session itself. It is a tmdb.DB rather than a goleveldb so a layer can
	// sit between the driver and the cold goleveldb, and so tests can put a
	// store there that fails on demand. A nil cold means session, which only
	// a Driver built by hand, in tests, has.
	cold tmdb.DB

	// tiered records whether history was configured into a store of its own.
	// It is decided from the configuration, never by comparing cold with
	// session: once a layer wraps the cold goleveldb, the two are different
	// values even when they would share one store.
	tiered bool

	// coldPath is where the cold store lives, for error messages. warmPath
	// is where the warm store lives, set only when the driver manages its
	// topology, for the same reason.
	coldPath string
	warmPath string

	// topology is what the warm store records about the database, loaded and
	// checked against the cold store when the driver opened. It is nil when
	// the driver does not manage its topology; see DriverConfig.ManageTopology.
	topologyMu sync.Mutex
	topology   *Topology

	mode   int
	binary BinaryIdentity

	// identity is the block the next batch belongs to, set by the sync loop
	// before it opens the batch. See SetFlushIdentity.
	identityMu sync.Mutex
	identity   *flushIdentity

	// historyReads counts point reads that reach the [2] history prefix, which
	// is what the split moves onto the cold device. Historical iteration
	// resolves every key through Get, so it is counted there.
	historyReads compat.Uint64
}

// flushIdentity is what the cold watermark says about the batch that writes
// it. The batch chain from SafeBatchDB down to the driver carries only a
// height, so the rest arrives here, out of band.
type flushIdentity struct {
	height    int64
	blockHash []byte
	genesis   bool
}

// historyDB is the store history is read from and written to.
func (d *Driver) historyDB() tmdb.DB {
	if d.cold != nil {
		return d.cold
	}
	return d.session
}

// HistoryReads is the number of Get and Has calls at a non-zero height since
// the driver was opened. Reads at height 0 are served from the [0] prefix and
// are not counted.
func (d *Driver) HistoryReads() uint64 {
	return d.historyReads.Load()
}

// Tiered reports whether history lives in a store of its own.
func (d *Driver) Tiered() bool {
	return d.tiered
}

// SetFlushIdentity names the block the next batch at height belongs to: its
// hash, or, for the flush of genesis state, the genesis flag and no hash. The
// sync loop calls it before opening each batch. The batch opened at height
// takes the identity and clears it, so an identity is never used twice and a
// batch at any other height never sees it.
//
// Only a tiered driver uses the identity, to write the cold watermark. A
// tiered batch that holds history but found no identity for its height
// refuses to write rather than write a watermark that names the wrong block.
func (d *Driver) SetFlushIdentity(height int64, blockHash []byte, genesis bool) {
	d.identityMu.Lock()
	defer d.identityMu.Unlock()
	d.identity = &flushIdentity{
		height:    height,
		blockHash: append([]byte(nil), blockHash...),
		genesis:   genesis,
	}
}

// takeFlushIdentity returns the identity set for height and clears whatever
// identity was set, matching or not.
func (d *Driver) takeFlushIdentity(height int64) *flushIdentity {
	d.identityMu.Lock()
	defer d.identityMu.Unlock()
	id := d.identity
	d.identity = nil
	if id == nil || id.height != height {
		return nil
	}
	return id
}

// Watermark reads the cold watermark. found is false when there is none,
// which is always the case for a single-store driver: with no cold store there
// is nothing for a watermark to reconcile.
func (d *Driver) Watermark() (w Watermark, found bool, err error) {
	if !d.tiered {
		return Watermark{}, false, nil
	}
	return ReadWatermark(d.cold)
}

// defaultTierOptions are the options tm-db's NewGoLevelDB opens with. A
// tiered store opens both tiers with them, so the split changes which device
// holds a record and nothing else about how it is stored.
func defaultTierOptions() *opt.Options {
	return &opt.Options{
		Filter:                 filter.NewBloomFilter(10),
		BlockCacheCapacity:     opt.GiB,
		WriteBuffer:            64 * opt.MiB,
		DisableBufferPool:      false,
		DisableSeeksCompaction: true,
	}
}

// durableOptions copies o, or the defaults when o is nil, with NoSync pinned
// to false. goleveldb's NoSync silently turns every WriteSync into a plain
// write, and the order the tiers commit in only protects anything if each
// commit is on disk before the next one starts.
func durableOptions(o *opt.Options) *opt.Options {
	if o == nil {
		o = defaultTierOptions()
	}
	c := *o
	c.NoSync = false
	return &c
}

func NewLevelDBDriver(config *DriverConfig) (*Driver, error) {
	if config.ColdInitDictionary != "" && !config.ManageTopology {
		// Only a driver that records its topology can register a dictionary.
		return nil, refuseInitDictionary(config, "the driver does not manage the database's topology")
	}
	var ldb *tmdb.GoLevelDB
	var err error
	if config.Options == nil && config.Cold == nil {
		// A single store opens exactly as it always has.
		ldb, err = tmdb.NewGoLevelDB(config.Name, config.Dir)
	} else {
		ldb, err = tmdb.NewGoLevelDBWithOpts(config.Name, config.Dir, durableOptions(config.Options))
	}
	if err != nil {
		return nil, err
	}

	if config.ManageTopology {
		d, err := openManaged(config, ldb)
		if err != nil {
			_ = ldb.Close()
			return nil, err
		}
		return d, nil
	}

	d := &Driver{
		session: ldb,
		cold:    ldb,
		mode:    config.Mode,
		binary:  config.Binary,
	}

	if config.Cold != nil {
		cold, err := tmdb.NewGoLevelDBWithOpts(config.Cold.Name, config.Cold.Dir, durableOptions(config.Cold.Options))
		if err != nil {
			_ = ldb.Close()
			return nil, fmt.Errorf("cannot open the cold store %s: %w", tierPath(config.Cold.Dir, config.Cold.Name), err)
		}
		d.cold = cold
		d.tiered = true
		d.coldPath = tierPath(config.Cold.Dir, config.Cold.Name)
	}

	return d, nil
}

// tierPath is where tm-db puts a goleveldb named name in dir.
func tierPath(dir, name string) string {
	return filepath.Join(dir, name+".db")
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
	// fails to produce a value can only panic. The cold encoding panics with a
	// coldenc.ErrDecode, and any other layer with an ErrHistoryRead; either is
	// turned back into an error here, and always an ErrHistoryRead, carrying
	// the key and height. Any other panic is not ours to interpret and is
	// raised again.
	defer func() {
		if r := recover(); r != nil {
			if rerr, ok := r.(error); ok && (errors.Is(rerr, ErrHistoryRead) || errors.Is(rerr, coldenc.ErrDecode)) {
				value, found, err = nil, false, newHistoryReadError(maxHeight, key, rerr)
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

// Close closes both stores, each once: a single-store driver's cold store is
// its warm one. Both are closed even when the first fails, and both errors are
// returned, because an error closing a store can be the only sign that its
// last write did not land.
func (d *Driver) Close() error {
	warmErr := d.session.Close()
	if warmErr != nil {
		warmErr = fmt.Errorf("closing the warm store: %w", warmErr)
	}
	if !d.tiered {
		return warmErr
	}
	coldErr := d.cold.Close()
	if coldErr != nil {
		coldErr = fmt.Errorf("closing the cold store %s: %w", d.coldPath, coldErr)
	}
	return compat.Join(warmErr, coldErr)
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
