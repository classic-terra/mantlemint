// Command hldratio measures how densely zstd, with and without a trained
// dictionary, encodes the history records a mantlemint database already
// holds. It answers R28 of the era-1 tiered-storage plan: the cold encoding
// ratio is measured on real `[2]` values before the encoding is built, and the
// overlay's parameters (dictionary size, level) are chosen from the result.
//
// It opens a stopped database read-only, reservoir-samples the raw stored
// values under the `[2]` prefix (`flag || value`, exactly the bytes the cold
// overlay will compress), trains dictionaries of 16, 112 and 512 KiB on one
// part of the sample and measures ratio and throughput on a disjoint part, at
// the `default` and `better` levels, next to a per-value snappy proxy.
//
// Every result line carries the regime label the operator passes with
// -regime. A number without its regime is the mistake §8 of the storage
// footprint research records, so the tool refuses to run without one.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/golang/snappy"
	"github.com/klauspost/compress/dict"
	"github.com/klauspost/compress/zstd"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// historyPrefix is the first byte of every history record:
// `[2] + key + height(8)`. It matches cDataWithHeightPrefix in db/heleveldb.
const historyPrefix = 0x02

// Record flags, the first byte of a stored `[2]` value.
const (
	flagLive    = 0x00
	flagDeleted = 0x01
)

// namedLevel is one zstd encoder level the tool measures.
type namedLevel struct {
	name  string
	level zstd.EncoderLevel
}

// levels is every level the tool measures. `best` is deliberately absent:
// with a dictionary it runs at about 0.2 MB/s for no ratio gain (KTD8), so it
// is not a candidate for the overlay and must not appear as one.
var levels = []namedLevel{
	{"default", zstd.SpeedDefault},
	{"better", zstd.SpeedBetterCompression},
}

// dictSizes are the dictionary sizes the tool trains.
var dictSizes = []int{16 << 10, 112 << 10, 512 << 10}

const (
	// dictHashBytes is the builder's minimum match length; 6 is the default
	// of klauspost's own builddict command.
	dictHashBytes = 6
	// dictTrainLevel tailors every dictionary to `better`, the level KTD8
	// chooses. SpeedBestCompression makes the builder itself take minutes.
	dictTrainLevel = zstd.SpeedBetterCompression
	// dictMaxSampleBytes caps each training input, as builddict does, so one
	// very large value does not dominate the builder's index.
	dictMaxSampleBytes = 32 << 10
	// dictIDBase gives each dictionary a fixed ID of four bytes, so that the
	// frame header is the size a production dictionary's would be and the
	// results are reproducible.
	dictIDBase = 1 << 24
)

// config is the parsed command line.
type config struct {
	dir    string
	name   string
	regime string
	train  int
	eval   int
	seed   int64
}

var errNoRegime = errors.New("-regime is required: every result is labelled with the regime it was measured in (e.g. -regime era-1), and a measurement without one must not be recorded")

func parseFlags(args []string, stderr io.Writer) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("hldratio", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.dir, "dir", "", "directory that holds the store with the [2] history records: MANTLEMINT_HOME for a single store, MANTLEMINT_COLD_DIR for a two-store database")
	fs.StringVar(&cfg.name, "db", "mantlemint", "database name (MANTLEMINT_DB); the store is <dir>/<db>.db")
	fs.StringVar(&cfg.regime, "regime", "", "regime label printed on every result line, e.g. era-1 (required)")
	fs.IntVar(&cfg.train, "train", 16000, "number of sampled records used to train the dictionaries")
	fs.IntVar(&cfg.eval, "eval", 50000, "number of sampled records used to measure, disjoint from the training records")
	fs.Int64Var(&cfg.seed, "seed", 1, "seed for the reservoir sample, so a run can be repeated exactly")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: hldratio -dir <dir> [-db <name>] -regime <label> [-train N] [-eval N] [-seed S]\n\n"+
			"Measures zstd with a trained dictionary on the [2] history records of a STOPPED mantlemint database.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if fs.NArg() != 0 {
		return cfg, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if cfg.regime == "" {
		return cfg, errNoRegime
	}
	if cfg.dir == "" {
		return cfg, errors.New("-dir is required")
	}
	if cfg.name == "" {
		return cfg, errors.New("-db must not be empty")
	}
	if cfg.train < 1 || cfg.eval < 1 {
		return cfg, errors.New("-train and -eval must both be at least 1")
	}
	return cfg, nil
}

func main() {
	cfg, err := parseFlags(os.Args[1:], os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "hldratio:", err)
		os.Exit(2)
	}
	if err := run(cfg, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "hldratio:", err)
		os.Exit(1)
	}
}

func run(cfg config, w io.Writer) error {
	db, err := openReadOnly(cfg.dir, cfg.name)
	if err != nil {
		return err
	}
	defer db.Close()

	set, err := sample(db, cfg.train, cfg.eval, cfg.seed)
	if err != nil {
		return err
	}
	rows := measure(set)
	writeReport(w, cfg, set, rows)
	return nil
}

// errNodeRunning is returned when another process holds the store's LOCK.
var errNodeRunning = errors.New("the mantlemint node must be stopped")

// openReadOnly opens <dir>/<name>.db read-only. goleveldb still takes a
// shared LOCK on a read-only open, so a store a running node holds cannot be
// opened at all; that case fails at once with a message saying so.
func openReadOnly(dir, name string) (*leveldb.DB, error) {
	path := filepath.Join(dir, name+".db")
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("no store at %s: %w", path, err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a leveldb directory", path)
	}
	db, err := leveldb.OpenFile(path, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	if err != nil {
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s is locked by another process: %w before hldratio can read it (goleveldb takes the LOCK even for a read-only open)", path, errNodeRunning)
		}
		return nil, fmt.Errorf("open %s read-only: %w", path, err)
	}
	return db, nil
}

// counts describes every `[2]` record in the store, not only the sample.
type counts struct {
	records, live, deleted, empty, other          int64
	bytesAll, bytesLive, bytesDeleted, bytesOther int64
}

// sampleSet is the reservoir sample, split into disjoint training and
// evaluation records. Neither holds an empty value: zstd encodes nothing for
// empty input, the overlay keeps such values raw, and they are only counted.
type sampleSet struct {
	counts counts
	train  [][]byte
	eval   [][]byte
}

func isLive(v []byte) bool { return len(v) > 0 && v[0] == flagLive }

// sample walks every `[2]` record, counts them by kind, and reservoir-samples
// train+eval of the non-empty ones. With fewer records than that, the records
// found are split in the same proportion.
func sample(db *leveldb.DB, trainN, evalN int, seed int64) (*sampleSet, error) {
	rng := rand.New(rand.NewSource(seed))
	k := trainN + evalN
	var c counts
	reservoir := make([][]byte, 0, k)
	var seen int64

	it := db.NewIterator(util.BytesPrefix([]byte{historyPrefix}), &opt.ReadOptions{DontFillCache: true})
	for it.Next() {
		v := it.Value()
		c.records++
		c.bytesAll += int64(len(v))
		switch {
		case len(v) == 0:
			c.empty++
			continue
		case v[0] == flagLive:
			c.live++
			c.bytesLive += int64(len(v))
		case len(v) == 1 && v[0] == flagDeleted:
			c.deleted++
			c.bytesDeleted++
		default:
			c.other++
			c.bytesOther += int64(len(v))
		}
		// Algorithm R. The iterator reuses its buffer, so a kept value is copied.
		if seen < int64(k) {
			reservoir = append(reservoir, append([]byte(nil), v...))
		} else if j := rng.Int63n(seen + 1); j < int64(k) {
			reservoir[j] = append([]byte(nil), v...)
		}
		seen++
	}
	it.Release()
	if err := it.Error(); err != nil {
		return nil, fmt.Errorf("iterate [2] records: %w", err)
	}
	if len(reservoir) < 2 {
		return nil, fmt.Errorf("found %d non-empty [2] records (of %d in total); at least 2 are needed to train and measure", len(reservoir), c.records)
	}

	rng.Shuffle(len(reservoir), func(i, j int) { reservoir[i], reservoir[j] = reservoir[j], reservoir[i] })
	nTrain := trainN
	if len(reservoir) < k {
		nTrain = len(reservoir) * trainN / k
		if nTrain < 1 {
			nTrain = 1
		}
		if nTrain > len(reservoir)-1 {
			nTrain = len(reservoir) - 1
		}
	}
	return &sampleSet{counts: c, train: reservoir[:nTrain], eval: reservoir[nTrain:]}, nil
}

// row is one measured configuration.
type row struct {
	codec     string // "snappy" or "zstd"
	dictSize  int    // requested dictionary size; 0 for none
	dictBytes int    // actual dictionary length
	level     string
	err       error

	origLive, compLive int64 // live records only
	origAll, compAll   int64 // every non-empty evaluation record
	envAll             int64 // overlay estimate: 1 envelope byte + min(encoded, raw)
	encode, decode     time.Duration
}

func (r row) liveRatio() float64 { return ratio(r.compLive, r.origLive) }
func (r row) allRatio() float64  { return ratio(r.compAll, r.origAll) }
func (r row) envRatio() float64  { return ratio(r.envAll, r.origAll) }

func ratio(num, den int64) float64 {
	if den == 0 {
		return 0
	}
	return float64(num) / float64(den)
}

func mbps(n int64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return float64(n) / 1e6 / d.Seconds()
}

// codec is one way of encoding a single value independently.
type codec struct {
	encode func([]byte) []byte
	decode func([]byte) ([]byte, error)
}

// measure runs every configuration over the evaluation records.
func measure(set *sampleSet) []row {
	var trainLive [][]byte
	for _, v := range set.train {
		if isLive(v) {
			if len(v) > dictMaxSampleBytes {
				v = v[:dictMaxSampleBytes]
			}
			trainLive = append(trainLive, v)
		}
	}

	rows := []row{runCodec(row{codec: "snappy", level: "-"}, snappyCodec(), set.eval)}

	dicts := [][]byte{nil}
	sizes := []int{0}
	var dictErrs []error
	dictErrs = append(dictErrs, nil)
	for i, size := range dictSizes {
		d, err := trainDict(trainLive, size, uint32(dictIDBase+i+1))
		dicts = append(dicts, d)
		sizes = append(sizes, size)
		dictErrs = append(dictErrs, err)
	}
	for i, d := range dicts {
		for _, lvl := range levels {
			r := row{codec: "zstd", dictSize: sizes[i], dictBytes: len(d), level: lvl.name}
			if dictErrs[i] != nil {
				r.err = dictErrs[i]
				rows = append(rows, r)
				continue
			}
			c, err := zstdCodec(d, lvl.level)
			if err != nil {
				r.err = err
				rows = append(rows, r)
				continue
			}
			rows = append(rows, runCodec(r, c, set.eval))
		}
	}
	return rows
}

func trainDict(samples [][]byte, size int, id uint32) ([]byte, error) {
	if len(samples) == 0 {
		return nil, errors.New("no live records in the training sample")
	}
	d, err := dict.BuildZstdDict(samples, dict.Options{
		MaxDictSize:    size,
		HashBytes:      dictHashBytes,
		ZstdDictID:     id,
		ZstdDictCompat: true,
		ZstdLevel:      dictTrainLevel,
	})
	if err != nil {
		return nil, fmt.Errorf("train %d KiB dictionary: %w", size>>10, err)
	}
	return d, nil
}

func snappyCodec() codec {
	return codec{
		encode: func(v []byte) []byte { return snappy.Encode(nil, v) },
		decode: func(b []byte) ([]byte, error) { return snappy.Decode(nil, b) },
	}
}

// zstdOptions are the encoder options the overlay will use: one value per
// frame through EncodeAll, and no frame CRC, since goleveldb checksums its
// blocks already (KTD8).
func zstdOptions(d []byte, lvl zstd.EncoderLevel) []zstd.EOption {
	o := []zstd.EOption{
		zstd.WithEncoderLevel(lvl),
		zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderCRC(false),
	}
	if d != nil {
		o = append(o, zstd.WithEncoderDict(d))
	}
	return o
}

func zstdCodec(d []byte, lvl zstd.EncoderLevel) (codec, error) {
	enc, err := zstd.NewWriter(nil, zstdOptions(d, lvl)...)
	if err != nil {
		return codec{}, fmt.Errorf("zstd encoder: %w", err)
	}
	dopts := []zstd.DOption{zstd.WithDecoderConcurrency(1)}
	if d != nil {
		dopts = append(dopts, zstd.WithDecoderDicts(d))
	}
	dec, err := zstd.NewReader(nil, dopts...)
	if err != nil {
		return codec{}, fmt.Errorf("zstd decoder: %w", err)
	}
	return codec{
		encode: func(v []byte) []byte { return enc.EncodeAll(v, nil) },
		decode: func(b []byte) ([]byte, error) { return dec.DecodeAll(b, nil) },
	}, nil
}

// runCodec encodes every evaluation record on its own. Throughput is timed
// over the live records only; every encoded live record is decoded and
// compared with its original.
func runCodec(r row, c codec, eval [][]byte) row {
	var live [][]byte
	for _, v := range eval {
		if isLive(v) {
			live = append(live, v)
		} else {
			enc := c.encode(v)
			r.origAll += int64(len(v))
			r.compAll += int64(len(enc))
			r.envAll += 1 + int64(minInt(len(enc), len(v)))
		}
	}

	// One untimed round trip first, so the timings leave out the one-off
	// set-up of encoder and decoder state (dictionary tables included).
	if len(live) > 0 {
		if _, err := c.decode(c.encode(live[0])); err != nil {
			r.err = fmt.Errorf("decode: %w", err)
			return r
		}
	}

	frames := make([][]byte, len(live))
	start := time.Now()
	for i, v := range live {
		frames[i] = c.encode(v)
	}
	r.encode = time.Since(start)

	for i, v := range live {
		r.origLive += int64(len(v))
		r.compLive += int64(len(frames[i]))
		r.envAll += 1 + int64(minInt(len(frames[i]), len(v)))
	}
	r.origAll += r.origLive
	r.compAll += r.compLive

	decoded := make([][]byte, len(frames))
	start = time.Now()
	for i, f := range frames {
		out, err := c.decode(f)
		if err != nil {
			r.err = fmt.Errorf("decode: %w", err)
			return r
		}
		decoded[i] = out
	}
	r.decode = time.Since(start)
	for i, v := range live {
		if !bytes.Equal(decoded[i], v) {
			r.err = errors.New("a decoded value differs from its original")
			return r
		}
	}
	return r
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (r row) dictLabel() string {
	switch {
	case r.codec == "snappy":
		return "-"
	case r.dictSize == 0:
		return "none"
	default:
		return fmt.Sprintf("%d KiB (%d B)", r.dictSize>>10, r.dictBytes)
	}
}

func writeReport(w io.Writer, cfg config, set *sampleSet, rows []row) {
	c := set.counts
	var evalLive, evalLiveBytes, trainLive int
	for _, v := range set.eval {
		if isLive(v) {
			evalLive++
			evalLiveBytes += len(v)
		}
	}
	for _, v := range set.train {
		if isLive(v) {
			trainLive++
		}
	}
	avg := func(b, n int64) float64 { return ratio(b, n) }

	fmt.Fprintf(w, "# hldratio — regime: %s\n\n", cfg.regime)
	fmt.Fprintf(w, "- regime: %s\n", cfg.regime)
	fmt.Fprintf(w, "- store: %s\n", filepath.Join(cfg.dir, cfg.name+".db"))
	fmt.Fprintf(w, "- seed: %d; requested train %d, eval %d\n", cfg.seed, cfg.train, cfg.eval)
	fmt.Fprintf(w, "- [2] records in the store: %d (%d B, avg %.1f B)\n", c.records, c.bytesAll, avg(c.bytesAll, c.records))
	fmt.Fprintf(w, "  - live (flag 0): %d (avg %.1f B)\n", c.live, avg(c.bytesLive, c.live))
	fmt.Fprintf(w, "  - deleted markers (exactly {1}): %d\n", c.deleted)
	fmt.Fprintf(w, "  - empty values (not sampled, not in any ratio): %d\n", c.empty)
	fmt.Fprintf(w, "  - other (unknown flag or malformed marker): %d (avg %.1f B)\n", c.other, avg(c.bytesOther, c.other))
	fmt.Fprintf(w, "- sample: train %d records (%d live, used to train), eval %d records (%d live, avg %.1f B), disjoint\n",
		len(set.train), trainLive, len(set.eval), evalLive, avg(int64(evalLiveBytes), int64(evalLive)))
	fmt.Fprintf(w, "- dictionaries trained at level better, HashBytes %d, training inputs capped at %d KiB; zstd frames without CRC, one value per frame (EncodeAll)\n",
		dictHashBytes, dictMaxSampleBytes>>10)
	fmt.Fprintf(w, "- snappy is per value, a proxy only: goleveldb compresses whole 4 KiB blocks, whose on-disk factor the footprint research measured at ~0.774\n")
	fmt.Fprintf(w, "- replaces the research proxy 2.13 (112 KiB, better), which was measured on current-era IAVL-node values, a different regime\n\n")

	fmt.Fprintln(w, "| regime | codec | dict | level | live c/o | live o/c | all c/o | overlay c/o | encode MB/s | decode MB/s |")
	fmt.Fprintln(w, "|---|---|---|---|---|---|---|---|---|---|")
	for _, r := range rows {
		if r.err != nil {
			fmt.Fprintf(w, "| %s | %s | %s | %s | error: %v | | | | | |\n", cfg.regime, r.codec, r.dictLabel(), r.level, r.err)
			continue
		}
		oc := 0.0
		if r.compLive > 0 {
			oc = float64(r.origLive) / float64(r.compLive)
		}
		fmt.Fprintf(w, "| %s | %s | %s | %s | %.4f | %.3f | %.4f | %.4f | %.1f | %.1f |\n",
			cfg.regime, r.codec, r.dictLabel(), r.level,
			r.liveRatio(), oc, r.allRatio(), r.envRatio(),
			mbps(r.origLive, r.encode), mbps(r.origLive, r.decode))
	}
	fmt.Fprintf(w, "\nregime: %s. live = flag-0 records; all = every non-empty eval record; overlay = 1 envelope byte plus the smaller of encoded and raw, over all; MB/s over live original bytes, one core.\n", cfg.regime)
}
