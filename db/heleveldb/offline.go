package heleveldb

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/syndtr/goleveldb/leveldb/opt"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/coldenc"
)

// This file is for tools that work on a stopped database: they inspect a store
// without the driver, and never write to it.

// ErrNodeRunning means another process holds a store's LOCK. goleveldb takes
// the LOCK even for a read-only open, so a store a running node holds cannot be
// opened at all, and the only honest advice is to stop the node.
var ErrNodeRunning = errors.New("the mantlemint node must be stopped")

// OpenStoreReadOnly opens <dir>/<name>.db read-only, as raw goleveldb: values
// read back as the engine stores them, so a cold store's history reads as its
// envelopes and frames, not as written. It is for tools that measure the
// stored bytes, such as hldratio; a tool that wants history as the driver
// reads it uses OpenHistoryReadOnly. It refuses a path that holds no database
// rather than let goleveldb report it, or create one, and a store another
// process holds with ErrNodeRunning. The caller must not write to it.
func OpenStoreReadOnly(dir, name string) (*tmdb.GoLevelDB, error) {
	path := tierPath(dir, name)
	state, err := inspectColdPath(path)
	if err != nil {
		return nil, err
	}
	if state != coldPathDatabase {
		return nil, fmt.Errorf("there is no database at %s", path)
	}
	// Lean options: a read-only open writes nothing, and tm-db's
	// defaults would allocate a 64 MiB write buffer for no use. Every block
	// records its own compression, so the reader needs no compression setting.
	db, err := tmdb.NewGoLevelDBWithOpts(name, dir, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	if err != nil {
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s is locked by another process: %w (goleveldb takes the LOCK even for a read-only open)", path, ErrNodeRunning)
		}
		return nil, fmt.Errorf("cannot open %s read-only: %w", path, err)
	}
	return db, nil
}

// ReadTopology reads, read-only, the topology the warm store <dir>/<name>.db
// records. found is false for a store that records none: an empty store, or
// one written before stores recorded their topology.
func ReadTopology(dir, name string) (t Topology, found bool, err error) {
	db, err := OpenStoreReadOnly(dir, name)
	if err != nil {
		return Topology{}, false, err
	}
	defer db.Close()
	path := tierPath(dir, name)
	raw, err := db.Get(warmTopologyKey)
	if err != nil {
		return Topology{}, false, fmt.Errorf("cannot read the topology of %s: %w", path, err)
	}
	if raw == nil {
		return Topology{}, false, nil
	}
	t, err = decodeWarmTopology(raw)
	if err != nil {
		return Topology{}, false, topologyRefusal("the topology record of %s cannot be read: %v. "+
			"Run the binary that wrote it, or a later one", path, err)
	}
	return t, true, nil
}

// OpenHistoryReadOnly opens, read-only, the store at <dir>/<name>.db that
// holds a database's [2] history -- a single store, or the cold store of a
// two-store database -- and returns it as the driver reads it: a cold store
// recording the enveloped encoding is returned behind the encoding, with the
// dictionaries it holds itself (R40), so its history reads back as written.
//
// It refuses the warm store of a two-store database, which holds no history,
// naming why. Closing the returned store closes the goleveldb beneath.
func OpenHistoryReadOnly(dir, name string) (tmdb.DB, error) {
	db, err := OpenStoreReadOnly(dir, name)
	if err != nil {
		return nil, err
	}
	path := tierPath(dir, name)
	store, err := historyView(db, path)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func historyView(db *tmdb.GoLevelDB, path string) (tmdb.DB, error) {
	// A store holding the cold identity next to a warm-only record is a cold
	// store an earlier start opened as the warm store. Neither reading of it
	// -- raw, as its warm record says, or through the encoding, as its
	// identity says -- is trustworthy.
	isCold, err := db.Has(coldIdentityKey)
	if err != nil {
		return nil, fmt.Errorf("cannot read the identity of %s: %w", path, err)
	}
	if isCold {
		holds, err := warmOnlyRecord(db)
		if err != nil {
			return nil, fmt.Errorf("cannot inspect %s: %w", path, err)
		}
		if holds != "" {
			return nil, refuseDamagedCold(path, holds)
		}
	}

	raw, err := db.Get(warmTopologyKey)
	if err != nil {
		return nil, fmt.Errorf("cannot read the topology of %s: %w", path, err)
	}
	if raw != nil {
		t, err := decodeWarmTopology(raw)
		if err != nil {
			return nil, topologyRefusal("the topology record of %s cannot be read: %v", path, err)
		}
		if t.Layout == LayoutTiered {
			return nil, fmt.Errorf("%s is the warm store of a two-store database (run %s), and holds no history: "+
				"its history is in the cold store. Point at the directory %s names", path, t.Identity, coldDirVariable)
		}
		// A single store: history is stored as written.
		return db, nil
	}

	raw, err = db.Get(coldIdentityKey)
	if err != nil {
		return nil, fmt.Errorf("cannot read the identity of %s: %w", path, err)
	}
	if raw == nil {
		// Neither record: a single store written before stores recorded their
		// topology, whose history is stored as written.
		return db, nil
	}
	c, err := decodeColdIdentity(raw)
	if err != nil {
		return nil, topologyRefusal("the identity record of the cold store %s cannot be read: %v", path, err)
	}
	if err := checkKnownEncoding("cold", path, c.Encoding); err != nil {
		return nil, err
	}
	if c.Encoding != EncodingEnvelopedZstd {
		return db, nil
	}
	dicts, err := readColdDictionaries(db, path)
	if err != nil {
		return nil, err
	}
	encDicts := make([]coldenc.Dictionary, len(dicts))
	for i, d := range dicts {
		encDicts[i] = coldenc.Dictionary{ID: d.ID, Bytes: d.Bytes}
	}
	enc, err := coldenc.New(db, encDicts)
	if err != nil {
		return nil, topologyRefusal("the cold store %s cannot be decoded: %v", path, err)
	}
	return enc, nil
}

// HistoryStore is the store the driver reads and writes history in, as the
// driver sees it: for a cold store under the enveloped encoding, the encoding,
// so values read back as written. It is for tools that run on a stopped node,
// such as dictionary training, and must not be written to.
func (d *Driver) HistoryStore() tmdb.DB {
	return d.historyDB()
}
