package heleveldb

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"

	"github.com/terra-money/mantlemint/lib/compat"

	"github.com/syndtr/goleveldb/leveldb/opt"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/coldenc"
)

// Tier topology says which stores a database is made of, and ties them
// together, so that a node can tell from the database itself -- not from how it
// happens to be configured today -- whether it is looking at the stores it
// wrote.
//
// The top-level prefixes of both stores are reserved as follows:
//
//	[0]  current value            (height-limited layer, warm)
//	[1]  iterator index           (height-limited layer, warm)
//	[2]  history                  (height-limited layer, cold when tiered)
//	[3]  import metadata          (modern tree only)
//	[4]  upgrade halt record      (modern tree only)
//	[5]  tier topology            (this file, and the cold watermark)
//
// Topology stays out of [0], [1] and [2], so it never shows up in reads or
// iteration of application state: tip iterators scan [0], historical iterators
// scan [1] and resolve each key through [2]. [3] and [4] are unused on this
// tree but reserved, because the modern tree writes them and a database is a
// cross-era contract. Under [5], every record has a key of its own, and none
// is a prefix of another:
//
//	warm  [5]"topology"               layout, run identity, encoding version,
//	                                  and the dictionary registry
//	cold  [5]"identity"               run identity and encoding version
//	cold  [5]"dictionary/"<id BE32>   one dictionary, in full
//	cold  [5]"watermark"              the cold watermark (watermark.go)
//
// The cold copy is complete on its own: it holds the identity, the encoding
// version and every dictionary, so the cold store can be decoded without the
// warm one. The warm store can be rebuilt from history; a dictionary lost with
// the cold device could not. The warm copy exists so that a node whose cold
// device is unreachable can still read its own topology and say why it will
// not start.
//
// Every record is written straight through the store's session with SetSync,
// never through the batched, height-limited layer. A record written in a
// block's batch would be discarded with that batch when the block is rejected,
// and a topology record that is only in the page cache is no record at all.
// Wherever a record exists in both stores, cold is written first and warm
// second, so that warm stays the commit point: a crash in between leaves cold
// holding something warm does not yet refer to, never the other way round.
var (
	cTopologyPrefix = []byte{5}

	warmTopologyKey      = append(append([]byte{}, cTopologyPrefix...), []byte("topology")...)
	coldIdentityKey      = append(append([]byte{}, cTopologyPrefix...), []byte("identity")...)
	coldDictionaryPrefix = append(append([]byte{}, cTopologyPrefix...), []byte("dictionary/")...)
)

// coldDirVariable is the setting DriverConfig.Cold.Dir comes from. The driver
// names it in its refusals because they are read by an operator who has to
// know what to change.
const coldDirVariable = "MANTLEMINT_COLD_DIR"

// homeVariable is the setting DriverConfig.Dir comes from, the directory of the
// warm store (or of the only store).
const homeVariable = "MANTLEMINT_HOME"

// coldInitDictionaryVariable is the setting DriverConfig.ColdInitDictionary
// comes from, named in its refusals for the same reason.
const coldInitDictionaryVariable = "MANTLEMINT_COLD_INIT_DICT"

// ErrTopology means the stores the driver was asked to open do not form the
// database their topology records describe, or the records cannot be read.
// The driver refuses to open rather than create, split or adopt a store. Test
// for it with errors.Is(err, ErrTopology).
var ErrTopology = errors.New("refusing to open the database")

func topologyRefusal(format string, args ...interface{}) error {
	return fmt.Errorf("%w: "+format, append([]interface{}{ErrTopology}, args...)...)
}

// topologyFormatV1 is the first byte of every topology record this binary
// writes. A record with any other first byte was written by a binary this one
// does not understand, and is refused rather than read as a zero value.
const topologyFormatV1 = 1

// Layout says where a database keeps its history.
type Layout byte

const (
	// LayoutSingle keeps history in the same store as the state.
	LayoutSingle Layout = 1
	// LayoutTiered keeps history in a cold store of its own.
	LayoutTiered Layout = 2
)

func (l Layout) String() string {
	switch l {
	case LayoutSingle:
		return "single"
	case LayoutTiered:
		return "tiered"
	default:
		return fmt.Sprintf("unknown layout %d", byte(l))
	}
}

// RunIdentity is generated once, when a database is created, and recorded in
// every store the database is made of. Two stores with different identities
// were not created together.
type RunIdentity [16]byte

func (r RunIdentity) String() string {
	return hex.EncodeToString(r[:])
}

func newRunIdentity() (RunIdentity, error) {
	var r RunIdentity
	if _, err := rand.Read(r[:]); err != nil {
		return RunIdentity{}, fmt.Errorf("cannot generate a run identity: %w", err)
	}
	return r, nil
}

// EncodingVersion says how the cold store's history values are stored.
type EncodingVersion byte

const (
	// EncodingRaw stores history values as the height-limited layer writes
	// them, with no envelope. A tiered database created before the cold
	// encoding existed records it, and keeps being read that way.
	EncodingRaw EncodingVersion = 0

	// EncodingEnvelopedZstd stores every history value behind an envelope
	// byte, compressed with the newest registered dictionary when there is
	// one (db/coldenc). Every other cold record is stored as written.
	EncodingEnvelopedZstd EncodingVersion = 1
)

// encodingForNewStores is the version a new tiered database records. A single
// store records EncodingRaw, which is what it is: its history shares the warm
// store, which the cold encoding never wraps.
//
// This era's binary has no dictionary trainer (it builds with Go 1.16, and
// the trainer needs a newer klauspost/compress), so unless
// MANTLEMINT_COLD_INIT_DICT brings one, no dictionary is registered and every
// history value is stored raw behind its envelope byte.
const encodingForNewStores = EncodingEnvelopedZstd

func (v EncodingVersion) known() bool {
	return v == EncodingRaw || v == EncodingEnvelopedZstd
}

func (v EncodingVersion) String() string {
	switch v {
	case EncodingRaw:
		return "0 (raw values)"
	case EncodingEnvelopedZstd:
		return "1 (enveloped zstd)"
	default:
		return fmt.Sprintf("%d", byte(v))
	}
}

// coldEngineCompression is the block compression the cold goleveldb uses under
// the enveloped encoding. It stays snappy, although the values it stores are
// already compressed, because a measurement on real era-1 history showed the
// engine's block compression doing most of the work: over 4.06M records from
// heights 4,724,001-4,724,021 (mostly genesis state, 74-byte values), raw
// values under snappy took 262 MB, the enveloped zstd values with compression
// off took 360 MB, and the enveloped values under snappy took 252 MB. Snappy
// over 4 KiB blocks also compresses the long, repetitive history keys, which a
// per-value encoding never sees. With compression off the encoding stored 37%
// more than no encoding at all; with snappy beneath it is never worse.
// goleveldb records the compression of every block it writes, so a store
// written under either setting reads under the other.
const coldEngineCompression = opt.SnappyCompression

// coldEngineOptions are the options the cold goleveldb opens with for a store
// recording encoding v.
func coldEngineOptions(config *DriverConfig, v EncodingVersion) *opt.Options {
	o := durableOptions(config.Cold.Options)
	if v == EncodingEnvelopedZstd {
		o.Compression = coldEngineCompression
	}
	return o
}

// Topology is what the warm store records about the database.
type Topology struct {
	Layout   Layout
	Identity RunIdentity
	Encoding EncodingVersion

	// Dictionaries is the registry of the cold encoding's dictionaries, in
	// ascending ID order. The dictionaries themselves are in the cold store.
	Dictionaries []DictionaryEntry
}

// DictionaryEntry registers one dictionary by ID and the SHA-256 of its bytes.
type DictionaryEntry struct {
	ID     uint32
	Digest [sha256.Size]byte
}

// Dictionary is one dictionary of the cold encoding.
type Dictionary struct {
	ID    uint32
	Bytes []byte
}

func (t Topology) clone() Topology {
	c := t
	c.Dictionaries = append([]DictionaryEntry(nil), t.Dictionaries...)
	return c
}

// The warm topology record:
//
//	byte 0       format version, 1
//	byte 1       layout (Layout)
//	bytes 2-17   run identity
//	byte 18      encoding version
//	then         a uvarint count, and that many dictionary entries, each a
//	             big-endian uint32 ID and a 32-byte SHA-256, in ascending ID
//	             order
const warmTopologyFixedLen = 19

func encodeWarmTopology(t Topology) ([]byte, error) {
	if err := t.validateShape(); err != nil {
		return nil, err
	}
	buf := make([]byte, 0, warmTopologyFixedLen+binary.MaxVarintLen64+len(t.Dictionaries)*(4+sha256.Size))
	buf = append(buf, topologyFormatV1, byte(t.Layout))
	buf = append(buf, t.Identity[:]...)
	buf = append(buf, byte(t.Encoding))
	buf = compat.AppendUvarint(buf, uint64(len(t.Dictionaries)))
	for _, e := range t.Dictionaries {
		buf = compat.AppendUint32(buf, e.ID)
		buf = append(buf, e.Digest[:]...)
	}
	return buf, nil
}

// decodeWarmTopology reads the warm record. It does not judge the encoding
// version: a record naming a version this binary does not know is still read,
// so the refusal can name it, and name the cold store's version beside it.
func decodeWarmTopology(raw []byte) (Topology, error) {
	if len(raw) == 0 {
		return Topology{}, errors.New("empty record")
	}
	if raw[0] != topologyFormatV1 {
		return Topology{}, fmt.Errorf("format version %d, and this binary reads only version %d", raw[0], topologyFormatV1)
	}
	if len(raw) < warmTopologyFixedLen {
		return Topology{}, fmt.Errorf("%d bytes is too short", len(raw))
	}
	t := Topology{Layout: Layout(raw[1]), Encoding: EncodingVersion(raw[18])}
	copy(t.Identity[:], raw[2:18])
	rest := raw[warmTopologyFixedLen:]
	n, size := binary.Uvarint(rest)
	if size <= 0 {
		return Topology{}, errors.New("the dictionary count is truncated")
	}
	rest = rest[size:]
	const entryLen = 4 + sha256.Size
	if n > uint64(len(rest)/entryLen) || uint64(len(rest)) != n*entryLen {
		return Topology{}, fmt.Errorf("%d dictionary entries do not fit in %d bytes", n, len(rest))
	}
	for i := uint64(0); i < n; i++ {
		var e DictionaryEntry
		e.ID = binary.BigEndian.Uint32(rest[:4])
		copy(e.Digest[:], rest[4:entryLen])
		t.Dictionaries = append(t.Dictionaries, e)
		rest = rest[entryLen:]
	}
	if err := t.validateShape(); err != nil {
		return Topology{}, err
	}
	return t, nil
}

// validateShape holds encode and decode to the same rules, so nothing is
// written that could not be read back.
func (t Topology) validateShape() error {
	switch t.Layout {
	case LayoutSingle:
		if len(t.Dictionaries) > 0 {
			return errors.New("a single-store layout registers cold dictionaries, but it has no cold store")
		}
	case LayoutTiered:
	default:
		return fmt.Errorf("layout %d, which this binary does not know", byte(t.Layout))
	}
	for i, e := range t.Dictionaries {
		if e.ID == 0 {
			return errors.New("a dictionary is registered under ID 0, which means no dictionary")
		}
		if i > 0 && e.ID <= t.Dictionaries[i-1].ID {
			return fmt.Errorf("dictionary IDs are not in ascending order at ID %d", e.ID)
		}
	}
	return nil
}

// The cold identity record:
//
//	byte 0       format version, 1
//	bytes 1-16   run identity
//	byte 17      encoding version
const coldIdentityLen = 18

type coldIdentity struct {
	Identity RunIdentity
	Encoding EncodingVersion
}

func encodeColdIdentity(c coldIdentity) []byte {
	buf := make([]byte, 0, coldIdentityLen)
	buf = append(buf, topologyFormatV1)
	buf = append(buf, c.Identity[:]...)
	return append(buf, byte(c.Encoding))
}

func decodeColdIdentity(raw []byte) (coldIdentity, error) {
	if len(raw) == 0 {
		return coldIdentity{}, errors.New("empty record")
	}
	if raw[0] != topologyFormatV1 {
		return coldIdentity{}, fmt.Errorf("format version %d, and this binary reads only version %d", raw[0], topologyFormatV1)
	}
	if len(raw) != coldIdentityLen {
		return coldIdentity{}, fmt.Errorf("%d bytes, not %d", len(raw), coldIdentityLen)
	}
	var c coldIdentity
	copy(c.Identity[:], raw[1:17])
	c.Encoding = EncodingVersion(raw[17])
	return c, nil
}

// A cold dictionary record is the format version, 1, followed by the
// dictionary's bytes, which are never empty.
func coldDictionaryKey(id uint32) []byte {
	return compat.AppendUint32(append([]byte{}, coldDictionaryPrefix...), id)
}

func encodeColdDictionary(dict []byte) []byte {
	return append([]byte{topologyFormatV1}, dict...)
}

func decodeColdDictionary(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty record")
	}
	if raw[0] != topologyFormatV1 {
		return nil, fmt.Errorf("format version %d, and this binary reads only version %d", raw[0], topologyFormatV1)
	}
	if len(raw) == 1 {
		return nil, errors.New("the dictionary is empty")
	}
	return append([]byte(nil), raw[1:]...), nil
}

// isColdDictionaryKey reports whether key is a dictionary record's key, and
// which ID it holds.
func isColdDictionaryKey(key []byte) (uint32, bool) {
	if !bytes.HasPrefix(key, coldDictionaryPrefix) || len(key) != len(coldDictionaryPrefix)+4 {
		return 0, false
	}
	return binary.BigEndian.Uint32(key[len(coldDictionaryPrefix):]), true
}

// betweenTierWrites is called after a record lands in the cold store and
// before its warm counterpart is written. It is nil outside tests, which set
// it to stand in for a crash between the two writes.
var betweenTierWrites func(stage string) error

func crashPoint(stage string) error {
	if betweenTierWrites != nil {
		return betweenTierWrites(stage)
	}
	return nil
}

// --- opening ----------------------------------------------------------------

// openManaged opens a database whose topology the driver manages, given its
// warm store, already open. It decides from the warm store alone what kind of
// database this is, and only then touches the cold path. The order matters
// twice over:
//
//   - The warm store is inspected before anything writes to it. Whether it has
//     any keys at all is what separates a new database from a legacy single
//     store (see below), and the startup genesis flush, which runs right after
//     the driver opens, would make every new database look legacy.
//
//   - Whether the cold store is expected to exist is decided before the cold
//     path is opened, because opening a goleveldb path creates it. A database
//     whose warm store records a tiered layout must never find a new, empty
//     cold store where its history should be: every historical read would
//     answer nil, and nil is a legitimate answer. So the cold path is checked
//     on disk first, and opened with ErrorIfMissing unless this is the one
//     case that is meant to create it, a new tiered database.
//
// The warm topology record is always written last. It is the commit point of
// a new database, as warm is of every block.
func openManaged(config *DriverConfig, warm *tmdb.GoLevelDB) (*Driver, error) {
	warmPath := tierPath(config.Dir, config.Name)
	d := &Driver{
		session:  warm,
		cold:     warm,
		warmPath: warmPath,
		mode:     config.Mode,
		binary:   config.Binary,
	}

	raw, err := warm.Get(warmTopologyKey)
	if err != nil {
		return nil, fmt.Errorf("cannot read the topology of the warm store %s: %w", warmPath, err)
	}

	if raw != nil {
		if config.ColdInitDictionary != "" {
			return nil, refuseInitDictionary(config, fmt.Sprintf("the warm store %s already records its topology", warmPath))
		}
		t, err := decodeWarmTopology(raw)
		if err != nil {
			return nil, topologyRefusal("the topology record of the warm store %s cannot be read: %v. "+
				"Run the binary that wrote it, or a later one", warmPath, err)
		}
		switch t.Layout {
		case LayoutSingle:
			if err := checkKnownEncoding("warm", warmPath, t.Encoding); err != nil {
				return nil, err
			}
			// A single store never holds a cold-only record. One that does is
			// a cold store an earlier start adopted as a single store, before
			// that start was refused; see refuseColdAsWarm.
			holds, err := coldOnlyRecord(warm)
			if err != nil {
				return nil, fmt.Errorf("cannot inspect the warm store %s: %w", warmPath, err)
			}
			if holds != "" {
				return nil, topologyRefusal("the store %s records a single-store layout, but it also holds %s, which only "+
					"the cold store of a two-store database holds: it is a cold store that an earlier start opened as the warm store "+
					"(%s set to the cold store's directory), and history written by that start may not be stored the way the cold "+
					"store's encoding reads it. Restore the pair from a backup taken before that start. Nothing was written to it",
					warmPath, holds, homeVariable)
			}
			if config.Cold != nil {
				return nil, refuseSplit(config, warmPath, false)
			}
			d.topology = &t
			return d, nil
		default: // LayoutTiered; decodeWarmTopology refuses any other.
			return openColdOfTiered(config, d, warmPath, t)
		}
	}

	// No topology record. Before anything is written, and before it is judged
	// new or legacy: a store holding a record that only a cold store holds is
	// a cold store opened as the warm path. Adopting it as a legacy single
	// store would write state and unenveloped history into it.
	holds, err := coldOnlyRecord(warm)
	if err != nil {
		return nil, fmt.Errorf("cannot inspect the warm store %s: %w", warmPath, err)
	}
	if holds != "" {
		return nil, refuseColdAsWarm(config, warmPath, holds)
	}

	// KTD13: "fresh" means the warm store has no keys at
	// all. A warm store that has keys but no record was written by a binary
	// that did not record topology, and that binary only ever wrote a single
	// store.
	empty, err := storeIsEmpty(warm)
	if err != nil {
		return nil, fmt.Errorf("cannot inspect the warm store %s: %w", warmPath, err)
	}
	if !empty {
		if config.ColdInitDictionary != "" {
			return nil, refuseInitDictionary(config, fmt.Sprintf("the warm store %s already holds a database", warmPath))
		}
		return adoptLegacy(config, d, warmPath)
	}
	if config.Cold == nil {
		if config.ColdInitDictionary != "" {
			return nil, refuseInitDictionary(config, fmt.Sprintf("%s is not set, so the new database is a single store, which has no cold store", coldDirVariable))
		}
		t, err := newTopology(LayoutSingle)
		if err != nil {
			return nil, err
		}
		if err := writeWarmTopology(warm, warmPath, t); err != nil {
			return nil, err
		}
		d.topology = &t
		return d, nil
	}
	return initTiered(config, d, warmPath)
}

// adoptLegacy records a warm store that has keys and no topology as the
// single store it is. This is the one write a single-store deployment makes
// that it did not make before topology existed, and it is deliberate: once
// the layout is on disk, a cold path configured later is refused, instead of
// splitting a store that holds its own history and sending every historical
// read to an empty tier. The record lives under [5], which no application read
// or iteration reaches.
func adoptLegacy(config *DriverConfig, d *Driver, warmPath string) (*Driver, error) {
	// Every single store the old binary wrote holds history: the startup
	// genesis flush writes [0], [1] and [2] together. A store with state and
	// no history is the warm half of a tiered database written before
	// topology was recorded, whose cold store cannot be verified. Recording it
	// as a single store would let it run without its history, and every
	// historical read would answer nil.
	hasHistory, err := hasKeyWithPrefix(d.session, cDataWithHeightPrefix)
	if err != nil {
		return nil, fmt.Errorf("cannot inspect the warm store %s: %w", warmPath, err)
	}
	if !hasHistory {
		return nil, topologyRefusal("the warm store %s holds state but no history and no topology record. "+
			"A single store always holds its history, so this is the warm half of a two-store database written before "+
			"stores recorded their topology, and there is no way to verify which cold store belongs to it. "+
			"Start a new database with this binary", warmPath)
	}

	t, err := newTopology(LayoutSingle)
	if err != nil {
		return nil, err
	}
	if err := writeWarmTopology(d.session, warmPath, t); err != nil {
		return nil, err
	}
	if config.Cold != nil {
		return nil, refuseSplit(config, warmPath, true)
	}
	d.topology = &t
	return d, nil
}

// refuseColdAsWarm refuses a cold store found where the warm store should be:
// MANTLEMINT_HOME pointing at the cold store's directory, with
// MANTLEMINT_COLD_DIR unset or naming another directory -- the two swapped
// among them.
func refuseColdAsWarm(config *DriverConfig, warmPath, holds string) error {
	cold := "is not set"
	if config.Cold != nil {
		cold = "is " + config.Cold.Dir
	}
	return topologyRefusal("the store %s (%s=%s) holds %s and no warm topology record: it is the cold store of a two-store "+
		"database, opened as the warm store (%s %s). Set %s to the directory that holds the warm store and %s to the one "+
		"that holds this cold store. Nothing was written to either store",
		warmPath, homeVariable, config.Dir, holds, coldDirVariable, cold, homeVariable, coldDirVariable)
}

// coldOnlyRecord names a record in db that only the cold store of a two-store
// database holds -- its identity, a dictionary, the cold watermark -- or
// returns "" when there is none. It seeks each key once; it does not scan.
func coldOnlyRecord(db tmdb.DB) (string, error) {
	if has, err := db.Has(coldIdentityKey); err != nil || has {
		return "a cold identity record", err
	}
	if has, err := hasKeyWithPrefix(db, coldDictionaryPrefix); err != nil || has {
		return "a cold dictionary", err
	}
	if has, err := db.Has(watermarkKey); err != nil || has {
		return "a cold watermark", err
	}
	return "", nil
}

// warmOnlyRecord names a record in db that a cold store never holds -- the
// warm topology record, a current value ([0]), an iterator index entry ([1])
// -- or returns "" when there is none. It seeks each key or prefix once.
func warmOnlyRecord(db tmdb.DB) (string, error) {
	if has, err := db.Has(warmTopologyKey); err != nil || has {
		return "a warm topology record", err
	}
	if has, err := hasKeyWithPrefix(db, cCurrentDataPrefix); err != nil || has {
		return "current state ([0] records)", err
	}
	if has, err := hasKeyWithPrefix(db, cKeysForIteratorPrefix); err != nil || has {
		return "an iterator index ([1] records)", err
	}
	return "", nil
}

func refuseSplit(config *DriverConfig, warmPath string, legacy bool) error {
	what := "records a single-store layout"
	if legacy {
		what = "was written by a binary that kept everything in one store, and is now recorded as a single store"
	}
	return topologyRefusal("the warm store %s %s: its history is inside it, and it cannot be split. "+
		"%s=%s would send every historical read to the cold store %s, which does not hold this database's history. "+
		"Unset %s to keep running this database, or start a new database to use two stores",
		warmPath, what, coldDirVariable, config.Cold.Dir, tierPath(config.Cold.Dir, config.Cold.Name), coldDirVariable)
}

// openColdOfTiered opens the cold store of a database whose warm store records a
// tiered layout. The cold store must already exist: nothing on the cold path
// is created, because a new cold store here would be an empty history.
func openColdOfTiered(config *DriverConfig, d *Driver, warmPath string, t Topology) (*Driver, error) {
	if config.Cold == nil {
		return nil, topologyRefusal("the warm store %s records a tiered layout (run %s): its history is in a separate cold store, "+
			"but %s is not set. Set %s to the directory that holds this database's cold store; "+
			"without it every historical read would find no history",
			warmPath, t.Identity, coldDirVariable, coldDirVariable)
	}
	coldPath := tierPath(config.Cold.Dir, config.Cold.Name)

	state, err := inspectColdPath(coldPath)
	if err != nil {
		return nil, err
	}
	if state != coldPathDatabase {
		what := "there is no cold store"
		if state == coldPathUnrecognised {
			what = "the directory holds files but no database"
		}
		return nil, topologyRefusal("the warm store %s records a tiered layout (run %s), but at %s (%s=%s) %s. "+
			"Point %s at the directory that holds this database's cold store, or restore the cold store there. "+
			"Nothing was created on the cold path",
			warmPath, t.Identity, coldPath, coldDirVariable, config.Cold.Dir, what, coldDirVariable)
	}

	// The warm record's encoding picks the engine options. If the cold store
	// records another, verifyColdAgainst refuses the pair below.
	opts := coldEngineOptions(config, t.Encoding)
	// A second guard: if the store vanished since it was inspected, fail
	// rather than create an empty one.
	opts.ErrorIfMissing = true
	cold, err := tmdb.NewGoLevelDBWithOpts(config.Cold.Name, config.Cold.Dir, opts)
	if err != nil {
		return nil, fmt.Errorf("cannot open the cold store %s: %w", coldPath, err)
	}
	d.cold, d.tiered, d.coldPath = cold, true, coldPath

	err = verifyColdAgainst(d, warmPath, &t)
	if err == nil {
		err = d.attachColdEncoding(t.Encoding)
	}
	if err != nil {
		_ = cold.Close()
		return nil, err
	}
	d.topology = &t
	return d, nil
}

// verifyColdAgainst checks that the cold store is the one the warm topology
// describes: the same run, the same encoding, the same dictionaries. The one
// difference it repairs rather than refuses is a registration a crash
// interrupted, which it completes in t and in the warm store; see
// interruptedRegistration.
func verifyColdAgainst(d *Driver, warmPath string, t *Topology) error {
	// A cold store holding a warm-only record was opened as a warm store by
	// an earlier, misconfigured start, which may have written history into it
	// that the cold encoding would misread.
	holds, err := warmOnlyRecord(d.cold)
	if err != nil {
		return fmt.Errorf("cannot inspect the cold store %s: %w", d.coldPath, err)
	}
	if holds != "" {
		return refuseDamagedCold(d.coldPath, holds)
	}

	raw, err := d.cold.Get(coldIdentityKey)
	if err != nil {
		return fmt.Errorf("cannot read the identity of the cold store %s: %w", d.coldPath, err)
	}
	if raw == nil {
		return topologyRefusal("the cold store %s holds no identity record, so it is not the cold store of run %s "+
			"that the warm store %s records. Point %s at the directory that holds this database's cold store",
			d.coldPath, t.Identity, warmPath, coldDirVariable)
	}
	c, err := decodeColdIdentity(raw)
	if err != nil {
		return topologyRefusal("the identity record of the cold store %s cannot be read: %v. "+
			"Run the binary that wrote it, or a later one", d.coldPath, err)
	}
	if c.Identity != t.Identity {
		return topologyRefusal("the cold store %s belongs to run %s, but the warm store %s belongs to run %s. "+
			"The two stores were not created together. Point %s at the directory that holds run %s's cold store",
			d.coldPath, c.Identity, warmPath, t.Identity, coldDirVariable, t.Identity)
	}
	if err := checkEncodingsAgree(warmPath, t.Encoding, d.coldPath, c.Encoding); err != nil {
		return err
	}
	dicts, err := readColdDictionaries(d.cold, d.coldPath)
	if err != nil {
		return err
	}
	if tail, ok := interruptedRegistration(warmPath, t.Dictionaries, d.coldPath, dicts); ok {
		next := t.clone()
		next.Dictionaries = append(next.Dictionaries, DictionaryEntry{ID: tail.ID, Digest: sha256.Sum256(tail.Bytes)})
		if err := writeWarmTopology(d.session, warmPath, next); err != nil {
			return fmt.Errorf("cannot complete the registration of dictionary %d: %w", tail.ID, err)
		}
		log.Printf("[topology] the cold store %s holds dictionary %d, which the warm store %s did not register: "+
			"a registration was interrupted between its cold and warm writes. No value was ever compressed with it; "+
			"it is now registered, and new history is compressed with it", d.coldPath, tail.ID, warmPath)
		*t = next
	}
	return checkRegistriesAgree(warmPath, t.Dictionaries, d.coldPath, dicts)
}

// refuseDamagedCold refuses a cold store holding a record that only a warm
// store holds.
func refuseDamagedCold(coldPath, holds string) error {
	return topologyRefusal("the cold store %s holds %s, which a cold store never holds: an earlier start opened it as "+
		"the warm store (%s set to the cold store's directory), and history written by that start may not be stored the way "+
		"the cold store's encoding reads it. Restore the pair from a backup taken before that start",
		coldPath, holds, homeVariable)
}

// interruptedRegistration finds the dictionary a crash left in the cold store
// between AddDictionary's cold write and its warm one, and reports whether
// that is the only way the two stores disagree.
//
// Completing such a registration is safe, where every other disagreement is
// not. A dictionary is used to compress only from the open after the warm
// store registers it, because the encoding loads the dictionaries the stores
// agree on when the driver opens. So a dictionary the warm store never listed
// was never loaded, and no value names it: registering it now changes nothing
// that was written, and only means new values are compressed with it, as its
// registration intended. Ignoring it instead would leave the two stores
// disagreeing for good, and refusing it would stop a node over a crash that
// lost nothing.
//
// The shape is exact. Registration adds IDs in ascending order (the newest
// dictionary has the highest ID, and it is the one the encoder uses), and one
// registration at a time, so what a crash leaves is one dictionary above every
// registered ID, that loads as a zstd dictionary carrying its own ID, next to
// cold and warm copies that otherwise agree byte for byte. A cold-only ID below
// a registered one, a second one, bytes that are not such a dictionary, or any
// other difference is not something a crash of this binary leaves behind, and
// is refused by checkRegistriesAgree.
func interruptedRegistration(warmPath string, registry []DictionaryEntry, coldPath string, dicts []Dictionary) (Dictionary, bool) {
	registered := map[uint32]bool{}
	var highest uint32
	for _, e := range registry {
		registered[e.ID] = true
		if e.ID > highest {
			highest = e.ID
		}
	}
	var tail []Dictionary
	var rest []Dictionary
	for _, dict := range dicts {
		if registered[dict.ID] {
			rest = append(rest, dict)
		} else {
			tail = append(tail, dict)
		}
	}
	if len(tail) != 1 || tail[0].ID <= highest {
		return Dictionary{}, false
	}
	// CheckLoads refuses bytes whose embedded ID is not the one they are
	// stored under, as well as bytes that are no dictionary at all.
	if coldenc.CheckLoads(tail[0].ID, tail[0].Bytes) != nil {
		return Dictionary{}, false
	}
	if checkRegistriesAgree(warmPath, registry, coldPath, rest) != nil {
		return Dictionary{}, false
	}
	return tail[0], true
}

// checkEncodingsAgree refuses two stores that disagree on the encoding before
// it refuses a version it does not know, so that a disagreement names both
// versions, whichever of them is unknown.
func checkEncodingsAgree(warmPath string, warm EncodingVersion, coldPath string, cold EncodingVersion) error {
	if warm != cold {
		return topologyRefusal("the warm store %s records cold encoding version %s, but the cold store %s records version %s. "+
			"The two stores disagree on how history is stored, and neither can be trusted to decode it; "+
			"restore the pair from the same run",
			warmPath, warm, coldPath, cold)
	}
	if err := checkKnownEncoding("warm", warmPath, warm); err != nil {
		return err
	}
	return checkKnownEncoding("cold", coldPath, cold)
}

func checkKnownEncoding(tier, path string, v EncodingVersion) error {
	if v.known() {
		return nil
	}
	return topologyRefusal("the %s store %s records cold encoding version %s, which this binary does not know "+
		"(it knows versions %s and %s). Run a binary that reads encoding version %s",
		tier, path, v, EncodingRaw, EncodingEnvelopedZstd, v)
}

// initTiered creates a new tiered database: an empty warm store and a cold
// path. It writes the cold identity first and the warm topology second. If the
// process dies in between, the next start finds an empty warm store again, and
// a cold store that holds nothing but topology, which it completes.
//
// With an initial dictionary configured, the dictionary is checked before
// anything is created, and written to the cold store after the identity and
// before the warm topology, which registers it. The warm write stays the one
// commit point of the init, so the genesis flush that follows, and every block
// after it, is compressed from the first write.
func initTiered(config *DriverConfig, d *Driver, warmPath string) (*Driver, error) {
	var initDict *Dictionary
	if config.ColdInitDictionary != "" {
		dict, err := loadInitDictionary(config.ColdInitDictionary)
		if err != nil {
			return nil, err
		}
		initDict = &dict
	}

	coldPath := tierPath(config.Cold.Dir, config.Cold.Name)
	state, err := inspectColdPath(coldPath)
	if err != nil {
		return nil, err
	}
	if state == coldPathUnrecognised {
		return nil, refuseStranger(config, warmPath, coldPath, "files but no database")
	}

	// A cold store left behind by a crashed init may record another
	// encoding than a new one would; initColdTier adopts whichever it
	// records, and only the compression of blocks written from now on
	// depends on the guess made here.
	opts := coldEngineOptions(config, encodingForNewStores)
	if state == coldPathAbsent {
		// A second guard: if a store appeared since the path was inspected,
		// it is not ours to adopt unexamined.
		opts.ErrorIfExist = true
	} else {
		opts.ErrorIfMissing = true
	}
	cold, err := tmdb.NewGoLevelDBWithOpts(config.Cold.Name, config.Cold.Dir, opts)
	if err != nil {
		return nil, fmt.Errorf("cannot open the cold store %s: %w", coldPath, err)
	}
	d.cold, d.tiered, d.coldPath = cold, true, coldPath

	t, err := initColdTier(config, d, warmPath)
	if err == nil && initDict != nil {
		err = writeInitDictionary(config, d, &t, *initDict)
	}
	if err == nil {
		err = writeWarmTopology(d.session, warmPath, t)
	}
	if err == nil {
		err = d.attachColdEncoding(t.Encoding)
	}
	if err != nil {
		_ = cold.Close()
		return nil, err
	}
	d.topology = &t
	return d, nil
}

// initColdTier makes sure the cold store holds this database's identity, and
// returns the warm topology that matches it.
//
// An existing cold store next to an empty warm store is adopted in exactly two
// cases, both of which hold nothing that could be misread:
//
//   - it holds no keys at all, the trace of an init that died after creating
//     the store and before writing to it; or
//
//   - it holds only topology records -- the identity, and dictionaries -- the
//     trace of an init that died between its cold and warm writes. Its
//     identity is adopted, and the warm record completes the init.
//
// Anything else -- history, a watermark, any other key -- means the cold store
// belongs to a database that got further than its init, which a new database
// must never adopt. Nothing is ever half-accepted: the store is either
// complete after this, or refused.
func initColdTier(config *DriverConfig, d *Driver, warmPath string) (Topology, error) {
	var hasIdentity bool
	var foreign string
	it, err := d.cold.Iterator(nil, nil)
	if err != nil {
		return Topology{}, fmt.Errorf("cannot inspect the cold store %s: %w", d.coldPath, err)
	}
scan:
	for ; it.Valid(); it.Next() {
		key := it.Key()
		if bytes.Equal(key, coldIdentityKey) {
			hasIdentity = true
			continue
		}
		if _, ok := isColdDictionaryKey(key); ok {
			continue
		}
		switch {
		case bytes.HasPrefix(key, cDataWithHeightPrefix):
			foreign = "history records"
		case bytes.Equal(key, watermarkKey):
			foreign = "a cold watermark"
		default:
			foreign = fmt.Sprintf("records that are not tier topology (the first is key %x)", key)
		}
		break scan
	}
	iterErr := it.Error()
	_ = it.Close()
	if iterErr != nil {
		return Topology{}, fmt.Errorf("cannot inspect the cold store %s: %w", d.coldPath, iterErr)
	}
	if foreign != "" {
		return Topology{}, refuseStranger(config, warmPath, d.coldPath, foreign)
	}

	dicts, err := readColdDictionaries(d.cold, d.coldPath)
	if err != nil {
		return Topology{}, err
	}

	if !hasIdentity {
		if len(dicts) > 0 {
			// An init writes the identity before any dictionary, so this is
			// not a state an init of this kind leaves behind.
			return Topology{}, refuseStranger(config, warmPath, d.coldPath, "dictionaries but no identity record")
		}
		t, err := newTopology(LayoutTiered)
		if err != nil {
			return Topology{}, err
		}
		if err := d.cold.SetSync(coldIdentityKey, encodeColdIdentity(coldIdentity{Identity: t.Identity, Encoding: t.Encoding})); err != nil {
			return Topology{}, fmt.Errorf("cannot write the identity of the cold store %s: %w", d.coldPath, err)
		}
		if err := crashPoint("init"); err != nil {
			return Topology{}, err
		}
		return t, nil
	}

	raw, err := d.cold.Get(coldIdentityKey)
	if err != nil {
		return Topology{}, fmt.Errorf("cannot read the identity of the cold store %s: %w", d.coldPath, err)
	}
	c, err := decodeColdIdentity(raw)
	if err != nil {
		return Topology{}, topologyRefusal("the identity record of the cold store %s cannot be read: %v. "+
			"Run the binary that wrote it, or a later one", d.coldPath, err)
	}
	if err := checkKnownEncoding("cold", d.coldPath, c.Encoding); err != nil {
		return Topology{}, err
	}
	t := Topology{Layout: LayoutTiered, Identity: c.Identity, Encoding: c.Encoding}
	for _, dict := range dicts {
		t.Dictionaries = append(t.Dictionaries, DictionaryEntry{ID: dict.ID, Digest: sha256.Sum256(dict.Bytes)})
	}
	return t, nil
}

func refuseStranger(config *DriverConfig, warmPath, coldPath, holds string) error {
	return topologyRefusal("the warm store %s is empty, so this is a new database, but the cold store %s (%s=%s) "+
		"already exists and holds %s. A new database never adopts another database's cold store. "+
		"Move that store aside, or point %s at an empty directory",
		warmPath, coldPath, coldDirVariable, config.Cold.Dir, holds, coldDirVariable)
}

// refuseInitDictionary refuses an initial dictionary configured for anything
// but the creation of a new two-store database. The dictionary would otherwise
// be silently ignored, and the operator would believe history is compressed
// with it.
func refuseInitDictionary(config *DriverConfig, why string) error {
	return topologyRefusal("%s=%s is set, but %s. An initial dictionary is registered only when a new two-store database "+
		"is created, before anything is written to it. Unset %s",
		coldInitDictionaryVariable, config.ColdInitDictionary, why, coldInitDictionaryVariable)
}

// loadInitDictionary reads the initial dictionary and checks that it is one:
// it loads as a zstd dictionary, and carries an ID other than 0. The ID is the
// one every frame compressed with it will name, so it is also the ID it is
// registered under.
func loadInitDictionary(path string) (Dictionary, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Dictionary{}, topologyRefusal("%s=%s cannot be read: %v", coldInitDictionaryVariable, path, err)
	}
	id, err := coldenc.DictionaryID(b)
	if err != nil {
		return Dictionary{}, topologyRefusal("%s=%s is not a zstd dictionary: %v", coldInitDictionaryVariable, path, err)
	}
	if id == 0 {
		// klauspost/compress refuses a dictionary with ID 0 itself; the rule
		// is checked here as well so that it does not rest on the library.
		return Dictionary{}, topologyRefusal("%s=%s is a zstd dictionary without an ID (ID 0). Frames compressed with it would "+
			"not say which dictionary they need; train it with a non-zero dictionary ID", coldInitDictionaryVariable, path)
	}
	return Dictionary{ID: id, Bytes: b}, nil
}

// writeInitDictionary writes the initial dictionary to the cold store and adds
// it to t, the topology the warm store is about to record. A cold store left by
// an init that crashed after writing the same dictionary already holds it, and
// nothing is written again.
func writeInitDictionary(config *DriverConfig, d *Driver, t *Topology, dict Dictionary) error {
	if t.Encoding != EncodingEnvelopedZstd {
		return topologyRefusal("%s=%s is set, but the cold store %s, left by an earlier init that did not finish, records cold "+
			"encoding version %s, which does not use dictionaries. Unset %s, or move that cold store aside to start again",
			coldInitDictionaryVariable, config.ColdInitDictionary, d.coldPath, t.Encoding, coldInitDictionaryVariable)
	}
	digest := sha256.Sum256(dict.Bytes)
	for _, e := range t.Dictionaries {
		if e.ID != dict.ID {
			continue
		}
		if e.Digest == digest {
			return nil
		}
		return topologyRefusal("%s=%s is dictionary %d, but the cold store %s, left by an earlier init that did not finish, "+
			"already holds a different dictionary %d. Move that cold store aside, or point %s at the dictionary it holds",
			coldInitDictionaryVariable, config.ColdInitDictionary, dict.ID, d.coldPath, dict.ID, coldInitDictionaryVariable)
	}
	if err := d.cold.SetSync(coldDictionaryKey(dict.ID), encodeColdDictionary(dict.Bytes)); err != nil {
		return fmt.Errorf("cannot write dictionary %d to the cold store %s: %w", dict.ID, d.coldPath, err)
	}
	if err := crashPoint("init dictionary"); err != nil {
		return err
	}
	t.Dictionaries = append(t.Dictionaries, DictionaryEntry{ID: dict.ID, Digest: digest})
	sort.Slice(t.Dictionaries, func(i, j int) bool { return t.Dictionaries[i].ID < t.Dictionaries[j].ID })
	return nil
}

// attachColdEncoding puts the cold encoding between the driver and the cold
// goleveldb when the store records the enveloped encoding. The dictionaries
// come from the cold store alone (R40), and have already been checked against
// the warm registry. The encoding's decoder holds the dictionaries registered
// at this moment, and no later ones: a dictionary registered while the driver
// is open is used from the next open on.
//
// A store recording the raw encoding is read without the layer, as it was
// written. A single store never has one: its history shares the warm store.
func (d *Driver) attachColdEncoding(v EncodingVersion) error {
	if v != EncodingEnvelopedZstd {
		return nil
	}
	dicts, err := readColdDictionaries(d.cold, d.coldPath)
	if err != nil {
		return err
	}
	encDicts := make([]coldenc.Dictionary, len(dicts))
	for i, dict := range dicts {
		encDicts[i] = coldenc.Dictionary{ID: dict.ID, Bytes: dict.Bytes}
	}
	enc, err := coldenc.New(d.cold, encDicts)
	if err != nil {
		return topologyRefusal("the cold store %s cannot be decoded: %v. Every value compressed with that dictionary "+
			"would be unreadable; restore the cold store's dictionaries from the run that wrote them", d.coldPath, err)
	}
	d.cold = enc
	return nil
}

func newTopology(layout Layout) (Topology, error) {
	id, err := newRunIdentity()
	if err != nil {
		return Topology{}, err
	}
	encoding := encodingForNewStores
	if layout == LayoutSingle {
		encoding = EncodingRaw
	}
	return Topology{Layout: layout, Identity: id, Encoding: encoding}, nil
}

func writeWarmTopology(warm tmdb.DB, warmPath string, t Topology) error {
	encoded, err := encodeWarmTopology(t)
	if err != nil {
		return fmt.Errorf("cannot encode the topology of the warm store %s: %w", warmPath, err)
	}
	if err := warm.SetSync(warmTopologyKey, encoded); err != nil {
		return fmt.Errorf("cannot write the topology of the warm store %s: %w", warmPath, err)
	}
	return nil
}

// coldPathState is what is on disk where the cold store should be.
type coldPathState int

const (
	// coldPathAbsent: no directory, an empty one, or one holding only the
	// lock and log files goleveldb creates before it reads anything.
	coldPathAbsent coldPathState = iota
	// coldPathDatabase: a goleveldb database, recognised by its CURRENT file.
	coldPathDatabase
	// coldPathUnrecognised: files, but no database.
	coldPathUnrecognised
)

// inspectColdPath looks at the cold store's directory without opening it.
// goleveldb creates the directory, a LOCK and a LOG file before it checks
// whether a database exists, even with ErrorIfMissing set, so opening the path
// is not a way to find out whether there is anything there.
func inspectColdPath(path string) (coldPathState, error) {
	fi, err := os.Stat(path)
	if os.IsNotExist(err) {
		return coldPathAbsent, nil
	}
	if err != nil {
		return 0, fmt.Errorf("cannot inspect the cold store path %s: %w", path, err)
	}
	if !fi.IsDir() {
		return 0, topologyRefusal("the cold store path %s is not a directory. Point %s at the directory that holds the cold store",
			path, coldDirVariable)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return 0, fmt.Errorf("cannot inspect the cold store path %s: %w", path, err)
	}
	state := coldPathAbsent
	for _, e := range entries {
		name := e.Name()
		switch {
		case name == "CURRENT" || strings.HasPrefix(name, "CURRENT."):
			return coldPathDatabase, nil
		case name == "LOCK" || name == "LOG":
		default:
			state = coldPathUnrecognised
		}
	}
	return state, nil
}

func storeIsEmpty(db tmdb.DB) (bool, error) {
	it, err := db.Iterator(nil, nil)
	if err != nil {
		return false, err
	}
	defer it.Close()
	empty := !it.Valid()
	return empty, it.Error()
}

func hasKeyWithPrefix(db tmdb.DB, prefix []byte) (bool, error) {
	end := append([]byte{}, prefix...)
	end[len(end)-1]++
	it, err := db.Iterator(prefix, end)
	if err != nil {
		return false, err
	}
	defer it.Close()
	found := it.Valid()
	return found, it.Error()
}

// --- dictionaries -----------------------------------------------------------

// readColdDictionaries reads every dictionary in the cold store, in ascending
// ID order. A record that cannot be read is a refusal, never a skipped entry:
// a dictionary that is silently missing makes every value compressed with it
// undecodable.
func readColdDictionaries(cold tmdb.DB, coldPath string) ([]Dictionary, error) {
	end := append([]byte{}, coldDictionaryPrefix...)
	end[len(end)-1]++
	it, err := cold.Iterator(coldDictionaryPrefix, end)
	if err != nil {
		return nil, fmt.Errorf("cannot read the dictionaries of the cold store %s: %w", coldPath, err)
	}
	defer it.Close()
	var out []Dictionary
	for ; it.Valid(); it.Next() {
		id, ok := isColdDictionaryKey(it.Key())
		if !ok || id == 0 {
			return nil, topologyRefusal("the cold store %s holds a dictionary record under key %x, which is not a valid dictionary key",
				coldPath, it.Key())
		}
		dict, err := decodeColdDictionary(it.Value())
		if err != nil {
			return nil, topologyRefusal("dictionary %d in the cold store %s cannot be read: %v. "+
				"Run the binary that wrote it, or a later one", id, coldPath, err)
		}
		out = append(out, Dictionary{ID: id, Bytes: dict})
	}
	if err := it.Error(); err != nil {
		return nil, fmt.Errorf("cannot read the dictionaries of the cold store %s: %w", coldPath, err)
	}
	return out, nil
}

// checkRegistriesAgree refuses a warm registry and a set of cold dictionaries
// that differ in any ID or any byte.
func checkRegistriesAgree(warmPath string, registry []DictionaryEntry, coldPath string, dicts []Dictionary) error {
	warm := map[uint32][sha256.Size]byte{}
	for _, e := range registry {
		warm[e.ID] = e.Digest
	}
	cold := map[uint32][sha256.Size]byte{}
	for _, d := range dicts {
		cold[d.ID] = sha256.Sum256(d.Bytes)
	}
	var onlyWarm, onlyCold, differ []uint32
	for id, digest := range warm {
		c, ok := cold[id]
		switch {
		case !ok:
			onlyWarm = append(onlyWarm, id)
		case c != digest:
			differ = append(differ, id)
		}
	}
	for id := range cold {
		if _, ok := warm[id]; !ok {
			onlyCold = append(onlyCold, id)
		}
	}
	if len(onlyWarm)+len(onlyCold)+len(differ) == 0 {
		return nil
	}
	var parts []string
	if len(onlyWarm) > 0 {
		parts = append(parts, fmt.Sprintf("registered in the warm store but missing from the cold store: %s", idList(onlyWarm)))
	}
	if len(onlyCold) > 0 {
		parts = append(parts, fmt.Sprintf("in the cold store but not registered in the warm store: %s", idList(onlyCold)))
	}
	if len(differ) > 0 {
		parts = append(parts, fmt.Sprintf("registered with different bytes in the two stores: %s", idList(differ)))
	}
	return topologyRefusal("the warm store %s and the cold store %s disagree on the cold encoding's dictionaries (%s). "+
		"A value compressed with a dictionary can only be decoded with those exact bytes; restore the pair from the same run",
		warmPath, coldPath, strings.Join(parts, "; "))
}

func idList(ids []uint32) string {
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = fmt.Sprintf("%d", id)
	}
	return "IDs " + strings.Join(s, ", ")
}

// Topology returns the database's topology, and false when the driver was
// opened without managing it.
func (d *Driver) Topology() (Topology, bool) {
	d.topologyMu.Lock()
	defer d.topologyMu.Unlock()
	if d.topology == nil {
		return Topology{}, false
	}
	return d.topology.clone(), true
}

// AddDictionary registers a dictionary for the cold encoding under id. It
// writes the dictionary to the cold store first and the registry to the warm
// store second, both with SetSync, so the warm store never registers a
// dictionary the cold store does not hold. Under the enveloped encoding the
// bytes must load as a zstd dictionary carrying id in its header; under the
// raw encoding they are stored as given.
//
// The open driver keeps encoding with the dictionaries it opened with: the
// new one is used from the next open, which is why dictionaries are registered
// on a stopped node.
//
// A crash between the two writes leaves a dictionary in the cold store that
// the warm store does not register. No value can have been compressed with
// it, and the next open completes the registration; see
// interruptedRegistration.
func (d *Driver) AddDictionary(id uint32, dict []byte) error {
	d.topologyMu.Lock()
	defer d.topologyMu.Unlock()
	if d.topology == nil {
		return errors.New("cannot register a dictionary: the driver was opened without managing its topology")
	}
	if !d.tiered {
		return fmt.Errorf("cannot register dictionary %d: this database is a single store, and dictionaries belong to a cold store", id)
	}
	if id == 0 {
		return errors.New("cannot register a dictionary under ID 0, which means no dictionary")
	}
	if len(dict) == 0 {
		return fmt.Errorf("cannot register dictionary %d: it is empty", id)
	}
	for _, e := range d.topology.Dictionaries {
		if e.ID == id {
			return fmt.Errorf("cannot register dictionary %d: a dictionary with that ID is already registered", id)
		}
	}
	existing, err := d.cold.Get(coldDictionaryKey(id))
	if err != nil {
		return fmt.Errorf("cannot read the cold store %s: %w", d.coldPath, err)
	}
	if existing != nil {
		return fmt.Errorf("cannot register dictionary %d: the cold store %s already holds a dictionary with that ID", id, d.coldPath)
	}
	if d.topology.Encoding == EncodingEnvelopedZstd {
		// A dictionary the encoding cannot load would stop the next open, and
		// one registered under another ID than its own would never be named
		// by a frame.
		embedded, err := coldenc.DictionaryID(dict)
		if err != nil {
			return fmt.Errorf("cannot register dictionary %d: it is not a zstd dictionary: %v", id, err)
		}
		if embedded != id {
			return fmt.Errorf("cannot register dictionary %d: it carries ID %d in its own header, and a dictionary is registered under its own ID", id, embedded)
		}
	}

	next := d.topology.clone()
	next.Dictionaries = append(next.Dictionaries, DictionaryEntry{ID: id, Digest: sha256.Sum256(dict)})
	sort.Slice(next.Dictionaries, func(i, j int) bool { return next.Dictionaries[i].ID < next.Dictionaries[j].ID })
	encoded, err := encodeWarmTopology(next)
	if err != nil {
		return err
	}

	if err := d.cold.SetSync(coldDictionaryKey(id), encodeColdDictionary(dict)); err != nil {
		return fmt.Errorf("cannot write dictionary %d to the cold store %s: %w", id, d.coldPath, err)
	}
	if err := crashPoint("dictionary"); err != nil {
		return err
	}
	if err := d.session.SetSync(warmTopologyKey, encoded); err != nil {
		return fmt.Errorf("dictionary %d is in the cold store %s, but registering it in the warm store failed: %w", id, d.coldPath, err)
	}
	d.topology = &next
	return nil
}

// Dictionaries returns every dictionary of the cold encoding, in ascending ID
// order, read from the cold store and checked against the warm registry.
func (d *Driver) Dictionaries() ([]Dictionary, error) {
	d.topologyMu.Lock()
	defer d.topologyMu.Unlock()
	if d.topology == nil || !d.tiered {
		return nil, nil
	}
	dicts, err := readColdDictionaries(d.cold, d.coldPath)
	if err != nil {
		return nil, err
	}
	if err := checkRegistriesAgree(d.warmPath, d.topology.Dictionaries, d.coldPath, dicts); err != nil {
		return nil, err
	}
	return dicts, nil
}
