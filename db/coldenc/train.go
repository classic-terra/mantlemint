package coldenc

import (
	"errors"
	"fmt"
	"math/rand"

	"github.com/klauspost/compress/dict"
	"github.com/klauspost/compress/zstd"
	tmdb "github.com/tendermint/tm-db"
)

// Training defaults. They come from era-1 measurements (docs/research,
// 2026-09-22, §6): dictionaries of 16, 112 and 512 KiB compressed era-1
// history equally well, and training never produced more than about 48 KB, so
// a larger request buys nothing. 16,000 values is the sample those
// dictionaries were trained on.
const (
	DefaultMaxDictSize = 16 << 10
	DefaultSampleSize  = 16000
)

// The settings Train builds every dictionary with. They are exported so that
// tools/hldratio trains with exactly these, through Train: its ratios then
// describe the dictionaries train-dictionary produces, and a change here
// reaches its measurements rather than leaving them describing a trainer that
// no longer exists.
const (
	// TrainLevel is the level a dictionary is tailored to. Values are
	// encoded at EncoderLevel, which is SpeedDefault; the dictionary is
	// trained at SpeedBetterCompression all the same, because that is the
	// setting every dictionary measured on era-1 data -- in hldratio and in
	// the on-disk comparison -- was built with, and the measured ratio at
	// SpeedDefault was the same whichever level the dictionary was built for.
	TrainLevel = zstd.SpeedBetterCompression

	// TrainHashBytes is the builder's minimum match length; 6 is the default
	// of klauspost's own builddict command.
	TrainHashBytes = 6

	// MaxTrainingValueBytes caps each training input, as builddict does, so
	// that one very large value does not dominate the builder's index.
	MaxTrainingValueBytes = 32 << 10
)

// flagLive is the first byte of a history record that holds a value, as the
// driver above writes it; a deletion is the single byte 1.
const flagLive byte = 0x00

// HistorySample is a sample of the live history values of a store.
type HistorySample struct {
	// Values are the sampled payloads, flag byte included: the bytes the
	// encoding compresses.
	Values [][]byte

	// Records is how many history records the store holds, and Live how many
	// of them hold a value longer than its flag byte, which is what was
	// sampled from.
	Records int64
	Live    int64
}

// SampleHistory draws up to n live history values from db, uniformly across
// the whole [2] keyspace, with a seeded reservoir, so a run repeats exactly.
// db is read as the driver above sees it: for a cold store under the enveloped
// encoding, pass the encoding (New), so the sample holds the values as they
// were written rather than the frames they are stored as.
//
// The sample must span the keyspace, and not be the first n values in key
// order. On real era-1 history, dict.BuildZstdDict panicked ("slice bounds out
// of range [-62006:]" inside zstd.BuildDict) when trained on the first 16,000
// values in key order -- one narrow, very uniform key range -- and succeeded
// on the same number of values spread across the whole keyspace. A reservoir
// over one pass is uniform over every record without knowing their number in
// advance.
func SampleHistory(db tmdb.DB, n int, seed int64) (s *HistorySample, err error) {
	if n < 1 {
		return nil, fmt.Errorf("a sample needs at least 1 value, not %d", n)
	}
	it, err := db.Iterator([]byte{HistoryPrefix}, []byte{HistoryPrefix + 1})
	if err != nil {
		return nil, fmt.Errorf("cannot iterate over the history: %w", err)
	}
	defer it.Close()

	// The encoding's iterator panics with a *DecodeError on a value it
	// cannot decode, since Value has no error return. A sample is refused
	// rather than trained on what it could read.
	defer func() {
		if r := recover(); r != nil {
			if rerr, ok := r.(error); ok && errors.Is(rerr, ErrDecode) {
				s, err = nil, rerr
				return
			}
			panic(r)
		}
	}()

	rng := rand.New(rand.NewSource(seed))
	s = &HistorySample{Values: make([][]byte, 0, n)}
	for ; it.Valid(); it.Next() {
		s.Records++
		v := it.Value()
		if len(v) <= 1 || v[0] != flagLive {
			continue
		}
		// Algorithm R. The iterator may reuse its buffer, so a kept value is
		// copied.
		if s.Live < int64(n) {
			s.Values = append(s.Values, append([]byte(nil), v...))
		} else if j := rng.Int63n(s.Live + 1); j < int64(n) {
			s.Values[j] = append([]byte(nil), v...)
		}
		s.Live++
	}
	if err := it.Error(); err != nil {
		return nil, fmt.Errorf("cannot iterate over the history: %w", err)
	}
	return s, nil
}

// buildZstdDict is the builder Train uses. It is a variable so a test can
// stand in a builder that fails on demand.
var buildZstdDict = dict.BuildZstdDict

// Train builds a zstd dictionary carrying id from samples, and checks it
// before returning it: it must carry id in its own header, since that is the
// ID every frame compressed with it names and the ID it is registered under,
// and it must load into the encoding.
//
// A panic inside the builder is returned as an error. dict.BuildZstdDict
// (klauspost/compress v1.17.11) panicked on real era-1 history sampled from
// one narrow key range, and panics on inputs as plain as many identical
// values; a tool that runs against a stopped production database must say
// that training failed, and on how many values, rather than crash.
func Train(samples [][]byte, id uint32, maxDictSize int) ([]byte, error) {
	if id == 0 {
		return nil, errors.New("a dictionary needs an ID other than 0: frames compressed with it would not say which dictionary they need")
	}
	if maxDictSize < 1 {
		return nil, fmt.Errorf("the dictionary size must be positive, not %d", maxDictSize)
	}
	if len(samples) == 0 {
		return nil, errors.New("there are no values to train on: the store holds no live history")
	}
	inputs := make([][]byte, len(samples))
	for i, v := range samples {
		if len(v) > MaxTrainingValueBytes {
			v = v[:MaxTrainingValueBytes]
		}
		inputs[i] = v
	}

	d, err := build(inputs, dict.Options{
		MaxDictSize:    maxDictSize,
		HashBytes:      TrainHashBytes,
		ZstdDictID:     id,
		ZstdDictCompat: true,
		ZstdLevel:      TrainLevel,
	})
	if err != nil {
		return nil, fmt.Errorf("training a dictionary on %d values failed: %w", len(samples), err)
	}

	got, err := DictionaryID(d)
	if err != nil {
		return nil, fmt.Errorf("the dictionary trained on %d values is not a loadable zstd dictionary: %v", len(samples), err)
	}
	if got != id {
		return nil, fmt.Errorf("the dictionary trained on %d values carries ID %d, not the %d it was trained for", len(samples), got, id)
	}
	if err := CheckLoads(id, d); err != nil {
		return nil, fmt.Errorf("the dictionary trained on %d values %v", len(samples), err)
	}
	return d, nil
}

func build(inputs [][]byte, o dict.Options) (d []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			d, err = nil, fmt.Errorf("the dictionary builder panicked: %v", r)
		}
	}()
	return buildZstdDict(inputs, o)
}

// CheckLoads reports whether dict, registered under id, loads into the
// encoding, and compresses a value that decodes back to itself.
func CheckLoads(id uint32, d []byte) error {
	enc, err := New(tmdb.NewMemDB(), []Dictionary{{ID: id, Bytes: d}})
	if err != nil {
		return fmt.Errorf("does not load into the cold encoding: %v", err)
	}
	defer enc.Close()
	key := []byte{HistoryPrefix, 'k'}
	value := append([]byte{flagLive}, []byte("a value to check that the dictionary round-trips")...)
	if err := enc.Set(key, value); err != nil {
		return fmt.Errorf("cannot be checked: %v", err)
	}
	back, err := enc.Get(key)
	if err != nil {
		return fmt.Errorf("does not decode what it encoded: %v", err)
	}
	if string(back) != string(value) {
		return errors.New("does not decode what it encoded back to the same bytes")
	}
	return nil
}
