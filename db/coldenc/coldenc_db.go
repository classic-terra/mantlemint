// Package coldenc is the encoding of the cold store: a tmdb.DB that sits
// between the height-limited driver and the cold goleveldb, and stores every
// history value densely, compressed with a trained zstd dictionary, in a form
// that says on its own how to read it back.
//
// Only history is encoded. A history value is a key under the [2] prefix, and
// the value the driver above writes there -- a deletion flag and the value --
// is stored as an envelope byte followed by a payload:
//
//	0x00  the payload is the value, as the driver wrote it
//	0x01  the payload is one zstd frame, whose header names the dictionary it
//	      was compressed with
//
// Any other envelope byte is refused. The driver above never sees the
// envelope: a value it writes comes back byte for byte.
//
// Every other key passes through untouched: the tier topology under [5] -- the
// run identity, the encoding version, the dictionaries themselves -- and the
// cold watermark beside it. Those records say how to decode the store, so they
// have to be readable before any dictionary is loaded, and by a binary that
// knows nothing of this package.
//
// Every value that cannot be decoded is an error, never a guess. db/snappy has a
// compatibility mode that rewrites a value it cannot decode when the value looks
// like JSON; this package has nothing like it on purpose. In a store of history
// that mode would turn corruption into a silent format migration, and the
// answer a historical query then returns would be wrong without anyone knowing.
// A cold store is always created empty with this encoding (a single store is
// never split into one), so there are no legacy values to migrate either.
package coldenc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/klauspost/compress/zstd"
	tmdb "github.com/tendermint/tm-db"
)

const (
	// EnvelopeRaw marks a payload stored as it was written.
	EnvelopeRaw byte = 0x00
	// EnvelopeZstd marks a payload that is one zstd frame.
	EnvelopeZstd byte = 0x01
)

// HistoryPrefix is the first byte of every history key, the only keys whose
// values are enveloped. It is the driver's cDataWithHeightPrefix, declared
// here again because coldenc must not import the driver above it; a test in
// db/heleveldb holds the two equal.
const HistoryPrefix byte = 0x02

// EncoderLevel is the zstd level values are compressed at. KTD8 chose
// SpeedBetterCompression from current-era values of about a kilobyte. On era-1
// history, whose [2] values average 74 bytes, a measurement of 8.12 million
// records with a trained dictionary gave the same ratio at SpeedDefault
// (0.7473 against 0.7477) at about 1.5 times the encode speed (7.0 against
// 4.6 MB/s), so the faster level is used.
const EncoderLevel = zstd.SpeedDefault

// MaxDecodedSize bounds what one frame may decode to. The decoder refuses a
// frame that declares more before it allocates anything, so a corrupt frame
// header cannot make a read allocate gigabytes. The encoder stores anything
// larger raw, so no value this package wrote is ever refused by the bound.
const MaxDecodedSize = 8 << 20

// ErrDecode means a stored cold value cannot be turned back into the value that
// was written: its envelope is unknown, its frame is damaged, or it names a
// dictionary this process does not hold. Test for it with errors.Is.
//
// It is this package's own sentinel so that coldenc does not import the driver
// above it. The driver recognises it and reports the read as a failed history
// read; see heleveldb.ErrHistoryRead.
var ErrDecode = errors.New("cold value cannot be decoded")

// DecodeError carries the key of a value that cannot be decoded and why. It
// matches ErrDecode under errors.Is, and unwraps to its cause, which is
// zstd.ErrUnknownDictionary when the frame names a dictionary that is not
// registered.
type DecodeError struct {
	Key []byte
	Err error
}

func (e *DecodeError) Error() string {
	return fmt.Sprintf("%v: key %x: %v", ErrDecode, e.Key, e.Err)
}

func (e *DecodeError) Unwrap() error {
	return e.Err
}

func (e *DecodeError) Is(target error) bool {
	return target == ErrDecode
}

func decodeError(key []byte, err error) *DecodeError {
	return &DecodeError{Key: append([]byte(nil), key...), Err: err}
}

// Dictionary is one registered dictionary: its registry ID and its bytes, in
// zstd's dictionary format.
type Dictionary struct {
	ID    uint32
	Bytes []byte
}

// DictionaryID returns the ID a zstd dictionary carries in its own header, and
// an error when the bytes do not load as a zstd dictionary. The ID is what
// every frame compressed with the dictionary names, so it is also the ID the
// dictionary is registered under.
//
// The header is read directly: the klauspost/compress this era can build with
// Go 1.16 (v1.15.9) has no InspectDictionary. A zstd dictionary starts with the
// magic number 0xEC30A437 and its ID, both little-endian. Whether the rest
// loads is checked where the dictionary is given to the encoder and decoder.
func DictionaryID(dict []byte) (uint32, error) {
	if len(dict) < 8 || binary.LittleEndian.Uint32(dict[:4]) != zstdDictMagic {
		return 0, errors.New("not a zstd dictionary: no dictionary magic number")
	}
	return binary.LittleEndian.Uint32(dict[4:8]), nil
}

// zstdDictMagic is the magic number a zstd dictionary starts with (RFC 8878,
// section 5).
const zstdDictMagic = 0xEC30A437

// isHistory reports whether key's value is enveloped.
func isHistory(key []byte) bool {
	return len(key) > 0 && key[0] == HistoryPrefix
}

// --- the codec --------------------------------------------------------------

// codec encodes and decodes payloads. Both halves are safe for concurrent use.
type codec struct {
	// enc compresses with the newest dictionary, or is nil when no dictionary
	// is registered, and every value is stored raw.
	enc *zstd.Encoder

	// dec holds every registered dictionary. klauspost/compress v1.17.11
	// cannot add a dictionary to a decoder that exists, so the set is fixed
	// when the store opens. That is why a dictionary is registered on a
	// stopped node: the next start builds a decoder that holds it.
	dec   *zstd.Decoder
	known map[uint32]bool

	closeOnce sync.Once
}

func newCodec(dicts []Dictionary) (*codec, error) {
	sorted := append([]Dictionary(nil), dicts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })

	c := &codec{known: map[uint32]bool{}}
	all := make([][]byte, 0, len(sorted))
	for _, d := range sorted {
		// Each dictionary is loaded on its own first, so that one which will
		// not load is named, rather than failing the whole set anonymously.
		id, err := DictionaryID(d.Bytes)
		if err != nil {
			return nil, fmt.Errorf("dictionary %d cannot be loaded as a zstd dictionary: %v", d.ID, err)
		}
		if id != d.ID {
			// A frame names the ID inside the dictionary, and the decoder
			// finds dictionaries by that ID. A registry entry under any other
			// ID would describe a dictionary no frame can ever name.
			return nil, fmt.Errorf("dictionary %d carries ID %d in its own header; a dictionary must be registered under its own ID", d.ID, id)
		}
		if c.known[id] {
			return nil, fmt.Errorf("dictionary %d is registered twice", d.ID)
		}
		c.known[id] = true
		all = append(all, d.Bytes)
	}

	dec, err := zstd.NewReader(nil,
		zstd.WithDecoderDicts(all...),
		zstd.WithDecoderMaxMemory(MaxDecodedSize),
		// Historical queries decode from many goroutines at once, and each
		// DecodeAll holds one of these decoders for its duration.
		zstd.WithDecoderConcurrency(0),
	)
	if err != nil {
		return nil, fmt.Errorf("the registered dictionaries cannot be loaded into a decoder: %v", err)
	}
	c.dec = dec

	if n := len(sorted); n > 0 {
		newest := sorted[n-1]
		enc, err := zstd.NewWriter(nil,
			zstd.WithEncoderLevel(EncoderLevel),
			// The sync loop writes one block at a time from one goroutine, so
			// one encoder state is all it uses; more would only hold memory.
			zstd.WithEncoderConcurrency(1),
			// goleveldb already checksums every block it stores, so a frame
			// checksum would spend four bytes a value on the same protection.
			zstd.WithEncoderCRC(false),
			// A single-segment frame always records its content size, which
			// the decoder checks against what it decodes. Without it, EncodeAll
			// leaves the size out of frames under 256 bytes -- most of era-1's
			// history -- and writes a window size in its place, which costs the
			// same byte and tells the decoder less.
			zstd.WithSingleSegment(true),
			zstd.WithEncoderDict(newest.Bytes),
		)
		if err != nil {
			dec.Close()
			return nil, fmt.Errorf("dictionary %d cannot be loaded into an encoder: %v", newest.ID, err)
		}
		c.enc = enc
	}
	return c, nil
}

// encode returns the stored form of payload.
//
// Without a dictionary every value is stored raw: each value is a frame of its
// own, with its own header, and zstd alone barely beats raw on values of about
// a kilobyte and is worse than raw on era-1's values of about 74 bytes. With one, a frame that is not smaller than the
// payload is thrown away and the payload is stored raw instead, so no value
// ever costs more than its envelope byte. An empty payload is always raw,
// because EncodeAll encodes nothing as nothing, and nothing is not a frame. A
// payload the decoder would refuse as too large is stored raw too.
func (c *codec) encode(payload []byte) []byte {
	if c.enc != nil && len(payload) > 0 && len(payload) <= MaxDecodedSize {
		dst := make([]byte, 1, 1+len(payload))
		dst[0] = EnvelopeZstd
		framed := c.enc.EncodeAll(payload, dst)
		if len(framed)-1 < len(payload) {
			return framed
		}
	}
	stored := make([]byte, 1+len(payload))
	stored[0] = EnvelopeRaw
	copy(stored[1:], payload)
	return stored
}

// decode returns the payload stored in stored. It never returns the stored
// bytes, or part of them, for a value it could not decode.
func (c *codec) decode(stored []byte) ([]byte, error) {
	if len(stored) == 0 {
		// Every value this package writes has an envelope, so an empty one
		// is damage, not an empty value.
		return nil, errors.New("the stored value is empty and has no envelope")
	}
	switch stored[0] {
	case EnvelopeRaw:
		return stored[1:], nil
	case EnvelopeZstd:
		return c.decodeFrame(stored[1:])
	default:
		return nil, fmt.Errorf("unknown envelope byte %#02x", stored[0])
	}
}

// decodeFrame checks what the frame header declares before decoding: that the
// payload is exactly one frame, that it says how large it is, and that it names
// a dictionary this process holds. The size is checked again after decoding,
// so trailing frames, which DecodeAll would otherwise decode and append, fail
// instead of lengthening the value.
func (c *codec) decodeFrame(frame []byte) ([]byte, error) {
	var h zstd.Header
	if err := h.Decode(frame); err != nil {
		return nil, fmt.Errorf("the zstd frame header cannot be read: %w", err)
	}
	if h.Skippable {
		return nil, errors.New("the payload is a skippable zstd frame, which holds no value")
	}
	if !h.HasFCS {
		return nil, errors.New("the zstd frame does not declare its content size")
	}
	if h.FrameContentSize > MaxDecodedSize {
		return nil, fmt.Errorf("the zstd frame declares %d bytes, more than the %d a cold value may hold: %w",
			h.FrameContentSize, MaxDecodedSize, zstd.ErrDecoderSizeExceeded)
	}
	if h.DictionaryID != 0 && !c.known[h.DictionaryID] {
		return nil, fmt.Errorf("the zstd frame names dictionary %d, which this store does not hold: %w",
			h.DictionaryID, zstd.ErrUnknownDictionary)
	}
	out, err := c.dec.DecodeAll(frame, make([]byte, 0, h.FrameContentSize))
	if err != nil {
		return nil, fmt.Errorf("the zstd frame cannot be decoded: %w", err)
	}
	if uint64(len(out)) != h.FrameContentSize {
		return nil, fmt.Errorf("the zstd frame declares %d bytes but decoded to %d", h.FrameContentSize, len(out))
	}
	return out, nil
}

func (c *codec) close() {
	c.closeOnce.Do(func() {
		c.dec.Close()
		if c.enc != nil {
			_ = c.enc.Close()
		}
	})
}

// --- the store --------------------------------------------------------------

var _ tmdb.DB = (*DB)(nil)

// DB encodes history values on their way into db and decodes them on their
// way out. The engine beneath keeps its own block compression: it also
// compresses the keys, which this layer never sees, and on era-1 history that
// outweighs what the per-value encoding saves (see coldEngineCompression in
// db/heleveldb).
type DB struct {
	db    tmdb.DB
	codec *codec
}

// New wraps db, encoding with the newest of dicts and decoding with all of
// them. It refuses a dictionary that will not load, naming its ID, because a
// dictionary the decoder cannot use makes every value compressed with it
// unreadable.
func New(db tmdb.DB, dicts []Dictionary) (*DB, error) {
	c, err := newCodec(dicts)
	if err != nil {
		return nil, err
	}
	return &DB{db: db, codec: c}, nil
}

// encodeFor returns what is stored for value under key. A nil value is passed
// through, so the engine refuses it as it would without this layer.
func (s *DB) encodeFor(key, value []byte) []byte {
	if value == nil || !isHistory(key) {
		return value
	}
	return s.codec.encode(value)
}

// decodeFor returns the value stored under key, decoded when it is history.
func (s *DB) decodeFor(key, stored []byte) ([]byte, error) {
	if !isHistory(key) {
		return stored, nil
	}
	v, err := s.codec.decode(stored)
	if err != nil {
		return nil, decodeError(key, err)
	}
	return v, nil
}

// Get returns the value under key, or a *DecodeError when it is history that
// cannot be decoded. Nothing is ever rewritten on a failed read.
func (s *DB) Get(key []byte) ([]byte, error) {
	stored, err := s.db.Get(key)
	if err != nil || stored == nil {
		return stored, err
	}
	return s.decodeFor(key, stored)
}

func (s *DB) Has(key []byte) (bool, error) {
	return s.db.Has(key)
}

func (s *DB) Set(key, value []byte) error {
	return s.db.Set(key, s.encodeFor(key, value))
}

func (s *DB) SetSync(key, value []byte) error {
	return s.db.SetSync(key, s.encodeFor(key, value))
}

func (s *DB) Delete(key []byte) error {
	return s.db.Delete(key)
}

func (s *DB) DeleteSync(key []byte) error {
	return s.db.DeleteSync(key)
}

func (s *DB) Iterator(start, end []byte) (tmdb.Iterator, error) {
	it, err := s.db.Iterator(start, end)
	if err != nil {
		return nil, err
	}
	return &iterator{Iterator: it, db: s}, nil
}

func (s *DB) ReverseIterator(start, end []byte) (tmdb.Iterator, error) {
	it, err := s.db.ReverseIterator(start, end)
	if err != nil {
		return nil, err
	}
	return &iterator{Iterator: it, db: s}, nil
}

// Close closes the engine, then releases the codec. It is safe to call twice;
// the engine reports the second close as it would without this layer.
func (s *DB) Close() error {
	err := s.db.Close()
	s.codec.close()
	return err
}

func (s *DB) NewBatch() tmdb.Batch {
	return &batch{Batch: s.db.NewBatch(), db: s}
}

func (s *DB) Print() error {
	return s.db.Print()
}

func (s *DB) Stats() map[string]string {
	return s.db.Stats()
}

// Engine returns the store beneath the encoding, whose values are stored as
// they are on disk. It is for inspection only.
func (s *DB) Engine() tmdb.DB {
	return s.db
}
