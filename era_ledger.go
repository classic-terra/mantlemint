package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"runtime"
	"time"

	tmdb "github.com/tendermint/tm-db"
)

// The era ledger records, inside the database, which binary applied which
// heights. A genesis sync runs one binary per era, and the answer to "which
// versions have to be applied at which height" is the product of the sync as
// much as the state is: it has to travel with the database, and it has to be
// exactly as true as the state it describes.
//
// It is a chain of segments. A segment starts at the first block a binary
// applies after a different binary (or none) applied the one before; it ends
// where the next segment starts, and the head segment ends at the state's
// height. Only a segment's start is written: one record per binary change,
// not per block, so the ledger adds nothing to the history of the ~26M
// heights in between.
//
// Segment records are written through the same batch as the block that opens
// them, at that block's height. They commit with the block, and a rollback of
// the block removes them with it. The ledger cannot disagree with the state.
var (
	ledgerPrefix     = []byte("mantlemint/era-ledger/")
	ledgerHeadKey    = append(append([]byte{}, ledgerPrefix...), []byte("head")...)
	ledgerGenesisKey = append(append([]byte{}, ledgerPrefix...), []byte("genesis")...)
)

func ledgerSegmentKey(firstHeight int64) []byte {
	key := append(append([]byte{}, ledgerPrefix...), []byte("segment/")...)
	return append(key, uint64Bytes(uint64(firstHeight))...)
}

func uint64Bytes(v uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, v)
	return b
}

// ledgerBinary is what the ledger records about the binary that applied a
// segment, or that wrote genesis.
type ledgerBinary struct {
	Era     string                  `json:"era"`
	Version string                  `json:"version"`
	Commit  string                  `json:"commit"`
	Go      string                  `json:"go"`
	Modules map[string]linkedModule `json:"modules"`
}

func thisLedgerBinary() ledgerBinary {
	return ledgerBinary{
		Era:     Era,
		Version: Version,
		Commit:  Commit,
		Go:      runtime.Version(),
		Modules: linkedModules(),
	}
}

// sameBuild is whether two records describe the same binary. Version and
// commit identify the mantlemint code; the modules it was linked against and
// the Go toolchain that built it decide how blocks execute. The toolchain is
// not a detail: Go 1.19 changed sort.Sort, and with it the exchange rates the
// oracle computes before height 5,701,000.
func (b ledgerBinary) sameBuild(o ledgerBinary) bool {
	if b.Version != o.Version || b.Commit != o.Commit || b.Go != o.Go || len(b.Modules) != len(o.Modules) {
		return false
	}
	for k, v := range b.Modules {
		if o.Modules[k] != v {
			return false
		}
	}
	return true
}

// ledgerSegment is one record of the chain.
type ledgerSegment struct {
	FirstHeight int64        `json:"first_height"`
	Binary      ledgerBinary `json:"binary"`
	// Previous is the first height of the segment before this one; 0 for the
	// first segment.
	Previous int64 `json:"previous,omitempty"`
	// StartedAt is the wall-clock time the segment's first block was
	// applied. Informational only.
	StartedAt time.Time `json:"started_at"`
}

// ledgerGenesis records which binary wrote the genesis state.
type ledgerGenesis struct {
	InitialHeight int64        `json:"initial_height"`
	Binary        ledgerBinary `json:"binary"`
	WrittenAt     time.Time    `json:"written_at"`
}

// eraLedger opens segments on the database the block batch writes through.
// It remembers the head it last saw, so a run of one binary reads the ledger
// once and writes it once.
type eraLedger struct {
	db     tmdb.DB
	binary ledgerBinary
	now    func() time.Time

	// head is the head segment as last read or written; nil before the
	// first read, or on a database with no segment yet.
	head   *ledgerSegment
	loaded bool
}

func newEraLedger(db tmdb.DB) *eraLedger {
	return &eraLedger{db: db, binary: thisLedgerBinary(), now: time.Now}
}

func (l *eraLedger) loadHead() error {
	if l.loaded {
		return nil
	}
	head, err := readLedgerHead(l.db)
	if err != nil {
		return err
	}
	l.head, l.loaded = head, true
	return nil
}

// recordGenesis records the binary writing genesis, once: genesis is flushed
// again on every start, and only the first write describes who wrote it. It
// must be called while the genesis batch is open.
func (l *eraLedger) recordGenesis(initialHeight int64) error {
	existing, err := l.db.Get(ledgerGenesisKey)
	if err != nil {
		return fmt.Errorf("era ledger: reading the genesis record: %w", err)
	}
	if existing != nil {
		return nil
	}
	rec, err := json.Marshal(ledgerGenesis{InitialHeight: initialHeight, Binary: l.binary, WrittenAt: l.now().UTC()})
	if err != nil {
		return err
	}
	return l.db.Set(ledgerGenesisKey, rec)
}

// recordBlock opens a segment at height when this binary did not apply the
// block before it. It must be called while the block's batch is open, so the
// record commits and rolls back with the block. It reports whether a segment
// was opened.
func (l *eraLedger) recordBlock(height int64) (bool, error) {
	if err := l.loadHead(); err != nil {
		return false, err
	}
	if l.head != nil && l.head.Binary.sameBuild(l.binary) {
		return false, nil
	}
	seg := ledgerSegment{FirstHeight: height, Binary: l.binary, StartedAt: l.now().UTC()}
	if l.head != nil {
		if height <= l.head.FirstHeight {
			return false, fmt.Errorf("era ledger: height %d would open a segment at or below the head segment's first height %d",
				height, l.head.FirstHeight)
		}
		seg.Previous = l.head.FirstHeight
	}
	rec, err := json.Marshal(seg)
	if err != nil {
		return false, err
	}
	if err := l.db.Set(ledgerSegmentKey(height), rec); err != nil {
		return false, fmt.Errorf("era ledger: writing the segment at %d: %w", height, err)
	}
	if err := l.db.Set(ledgerHeadKey, uint64Bytes(uint64(height))); err != nil {
		return false, fmt.Errorf("era ledger: writing the head at %d: %w", height, err)
	}
	l.head = &seg
	return true, nil
}

// forget drops the remembered head. A rollback may have removed the segment
// the ledger last wrote, so the next block reads the ledger again.
func (l *eraLedger) forget() {
	l.head, l.loaded = nil, false
}

func readLedgerHead(db tmdb.DB) (*ledgerSegment, error) {
	raw, err := db.Get(ledgerHeadKey)
	if err != nil {
		return nil, fmt.Errorf("era ledger: reading the head: %w", err)
	}
	if raw == nil {
		return nil, nil
	}
	if len(raw) != 8 {
		return nil, fmt.Errorf("era ledger: the head record is %d bytes, not 8", len(raw))
	}
	return readLedgerSegment(db, int64(binary.BigEndian.Uint64(raw)))
}

func readLedgerSegment(db tmdb.DB, firstHeight int64) (*ledgerSegment, error) {
	raw, err := db.Get(ledgerSegmentKey(firstHeight))
	if err != nil {
		return nil, fmt.Errorf("era ledger: reading the segment at %d: %w", firstHeight, err)
	}
	if raw == nil {
		return nil, fmt.Errorf("era ledger: the chain names a segment at %d, which is not there", firstHeight)
	}
	var seg ledgerSegment
	if err := json.Unmarshal(raw, &seg); err != nil {
		return nil, fmt.Errorf("era ledger: the segment at %d does not decode: %w", firstHeight, err)
	}
	if seg.FirstHeight != firstHeight {
		return nil, fmt.Errorf("era ledger: the segment stored at %d says it starts at %d", firstHeight, seg.FirstHeight)
	}
	return &seg, nil
}

// readLedger returns the genesis record, if any, and every segment, oldest
// first.
func readLedger(db tmdb.DB) (*ledgerGenesis, []ledgerSegment, error) {
	var genesis *ledgerGenesis
	raw, err := db.Get(ledgerGenesisKey)
	if err != nil {
		return nil, nil, fmt.Errorf("era ledger: reading the genesis record: %w", err)
	}
	if raw != nil {
		genesis = &ledgerGenesis{}
		if err := json.Unmarshal(raw, genesis); err != nil {
			return nil, nil, fmt.Errorf("era ledger: the genesis record does not decode: %w", err)
		}
	}

	head, err := readLedgerHead(db)
	if err != nil {
		return nil, nil, err
	}
	var segments []ledgerSegment
	for seg := head; seg != nil; {
		segments = append([]ledgerSegment{*seg}, segments...)
		if seg.Previous == 0 {
			break
		}
		if seg.Previous >= seg.FirstHeight {
			return nil, nil, fmt.Errorf("era ledger: the segment at %d names %d as the one before it", seg.FirstHeight, seg.Previous)
		}
		if seg, err = readLedgerSegment(db, seg.Previous); err != nil {
			return nil, nil, err
		}
	}
	return genesis, segments, nil
}
