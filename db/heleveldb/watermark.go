package heleveldb

import (
	"encoding/binary"
	"errors"
	"fmt"

	tmdb "github.com/tendermint/tm-db"
)

// The cold watermark says how far the cold store's history goes, and what
// wrote it. The cold store commits each block before the warm store does, so
// after a crash between the two it is one block ahead, and the watermark is how
// startup tells that apart from a cold store that is behind, or from a
// different run.
//
// It lives in the cold store under [5], the prefix reserved for tier topology,
// with a key of its own. The warm store's topology record and the tiers' run
// identity use other keys under the same prefix, so no record there can be
// mistaken for another. Nothing the height-limited layer writes can reach [5]:
// every application key is written under [0], [1] or [2].
var watermarkKey = append([]byte{5}, []byte("watermark")...)

// watermarkFormatV1 is the only encoding written so far. Its first byte is the
// format version, so a reader can refuse a watermark written by a later binary
// instead of misreading it.
//
//	byte 0      format version, 1
//	byte 1      kind (WatermarkKind)
//	bytes 2-9   height, big-endian
//	then three fields, each a uvarint length followed by that many bytes:
//	            block hash, binary version, binary commit
//
// A block watermark has a non-empty hash. A genesis watermark and a rolled-back
// watermark have an empty one; a rolled-back watermark also has an empty
// binary version and commit.
const watermarkFormatV1 = 1

// WatermarkKind says what a watermark's height means.
type WatermarkKind byte

const (
	// WatermarkBlock: the block with BlockHash at Height is the newest whose
	// history the cold store holds, written by the binary named.
	WatermarkBlock WatermarkKind = 1

	// WatermarkGenesis: the cold store holds genesis state, written at the
	// chain's initial height, and no block yet. Genesis state and the chain's
	// first block share that height, so the kind, not the height, is what
	// tells them apart.
	WatermarkGenesis WatermarkKind = 2

	// WatermarkRolledBack: the block at Height+1 was rolled back. Which block
	// is at Height, and which binary wrote it, is not known: the rollback is
	// written in advance, before the block it undoes is committed, and the
	// only thing it can know then is the height below it.
	WatermarkRolledBack WatermarkKind = 3
)

func (k WatermarkKind) String() string {
	switch k {
	case WatermarkBlock:
		return "block"
	case WatermarkGenesis:
		return "genesis"
	case WatermarkRolledBack:
		return "rolled back"
	default:
		return fmt.Sprintf("unknown kind %d", byte(k))
	}
}

// Watermark is the decoded cold watermark.
type Watermark struct {
	Kind      WatermarkKind
	Height    int64
	BlockHash []byte
	Binary    BinaryIdentity
}

// ErrUnknownWatermark means the watermark could not be decoded: an unknown
// format version, a malformed record, or a kind this binary does not know. It
// is never a zero Watermark, because a zero height would read as a legitimate
// answer.
var ErrUnknownWatermark = errors.New("unreadable cold watermark")

func encodeWatermark(w Watermark) ([]byte, error) {
	if err := w.validate(); err != nil {
		return nil, err
	}
	buf := make([]byte, 0, 10+3*binary.MaxVarintLen64+len(w.BlockHash)+len(w.Binary.Version)+len(w.Binary.Commit))
	buf = append(buf, watermarkFormatV1, byte(w.Kind))
	buf = binary.BigEndian.AppendUint64(buf, uint64(w.Height))
	for _, field := range [][]byte{w.BlockHash, []byte(w.Binary.Version), []byte(w.Binary.Commit)} {
		buf = binary.AppendUvarint(buf, uint64(len(field)))
		buf = append(buf, field...)
	}
	return buf, nil
}

func decodeWatermark(raw []byte) (Watermark, error) {
	if len(raw) == 0 {
		return Watermark{}, fmt.Errorf("%w: empty record", ErrUnknownWatermark)
	}
	if raw[0] != watermarkFormatV1 {
		return Watermark{}, fmt.Errorf("%w: format version %d, and this binary reads only version %d",
			ErrUnknownWatermark, raw[0], watermarkFormatV1)
	}
	if len(raw) < 10 {
		return Watermark{}, fmt.Errorf("%w: %d bytes is too short", ErrUnknownWatermark, len(raw))
	}
	w := Watermark{
		Kind:   WatermarkKind(raw[1]),
		Height: int64(binary.BigEndian.Uint64(raw[2:10])),
	}
	rest := raw[10:]
	var fields [3][]byte
	for i := range fields {
		n, size := binary.Uvarint(rest)
		if size <= 0 || n > uint64(len(rest)-size) {
			return Watermark{}, fmt.Errorf("%w: field %d is truncated", ErrUnknownWatermark, i)
		}
		rest = rest[size:]
		fields[i] = append([]byte(nil), rest[:n]...)
		rest = rest[n:]
	}
	if len(rest) != 0 {
		return Watermark{}, fmt.Errorf("%w: %d trailing bytes", ErrUnknownWatermark, len(rest))
	}
	if len(fields[0]) > 0 {
		w.BlockHash = fields[0]
	}
	w.Binary = BinaryIdentity{Version: string(fields[1]), Commit: string(fields[2])}
	if err := w.validate(); err != nil {
		return Watermark{}, fmt.Errorf("%w: %v", ErrUnknownWatermark, err)
	}
	return w, nil
}

// validate holds encode and decode to the same rules, so nothing is written
// that could not be read back.
func (w Watermark) validate() error {
	if w.Height < 0 {
		return fmt.Errorf("negative height %d", w.Height)
	}
	switch w.Kind {
	case WatermarkBlock:
		if len(w.BlockHash) == 0 {
			return fmt.Errorf("a block watermark at height %d has no block hash", w.Height)
		}
	case WatermarkGenesis:
		if len(w.BlockHash) != 0 {
			return fmt.Errorf("a genesis watermark at height %d has a block hash", w.Height)
		}
	case WatermarkRolledBack:
		if len(w.BlockHash) != 0 || w.Binary != (BinaryIdentity{}) {
			return fmt.Errorf("a rolled-back watermark at height %d names a block or a binary it cannot know", w.Height)
		}
	default:
		return fmt.Errorf("kind %d", byte(w.Kind))
	}
	return nil
}

// ReadWatermark reads the watermark from a cold store. found is false when
// the store has none. A watermark that is present but cannot be decoded is an
// error wrapping ErrUnknownWatermark.
func ReadWatermark(cold tmdb.DB) (w Watermark, found bool, err error) {
	raw, err := cold.Get(watermarkKey)
	if err != nil {
		return Watermark{}, false, fmt.Errorf("cannot read the cold watermark: %w", err)
	}
	if raw == nil {
		return Watermark{}, false, nil
	}
	w, err = decodeWatermark(raw)
	if err != nil {
		return Watermark{}, false, err
	}
	return w, true, nil
}
