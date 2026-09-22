package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/coldenc"
	"github.com/terra-money/mantlemint/db/heleveldb"
)

// synthetic describes the database writeSynthetic builds.
type synthetic struct {
	live, deleted, empty int
	values               map[string]bool // every non-empty stored value
}

// writeSynthetic builds a store with tm-db the way the driver lays out
// history: `[2] + key + height(8)` keys with `flag || value` values, plus
// records under other prefixes that must be ignored.
func writeSynthetic(t *testing.T, dir, name string, live, deleted, empty int) synthetic {
	t.Helper()
	db, err := tmdb.NewGoLevelDB(name, dir)
	require.NoError(t, err)
	defer db.Close()

	rng := rand.New(rand.NewSource(7))
	words := []string{"cosmos", "terra", "luna", "account", "balance", "uusd", "ukrw", "delegation", "validator", "reward", "\x00\x01\x02"}
	s := synthetic{live: live, deleted: deleted, empty: empty, values: map[string]bool{}}
	key := func(i int) []byte {
		k := append([]byte{historyPrefix}, []byte(fmt.Sprintf("store/key/%06d", i))...)
		h := make([]byte, 8)
		binary.BigEndian.PutUint64(h, uint64(4724001+i))
		return append(k, h...)
	}
	i := 0
	for n := 0; n < live; n++ {
		var b bytes.Buffer
		b.WriteByte(flagLive)
		size := 200 + rng.Intn(1200)
		for b.Len() < size {
			b.WriteString(words[rng.Intn(len(words))])
			b.WriteByte(byte(rng.Intn(256)))
		}
		v := b.Bytes()
		s.values[string(v)] = true
		require.NoError(t, db.Set(key(i), v))
		i++
	}
	for n := 0; n < deleted; n++ {
		require.NoError(t, db.Set(key(i), []byte{flagDeleted}))
		s.values[string([]byte{flagDeleted})] = true
		i++
	}
	for n := 0; n < empty; n++ {
		require.NoError(t, db.Set(key(i), []byte{}))
		i++
	}
	// Current values and the iterator index are not history.
	require.NoError(t, db.Set([]byte{0, 'x'}, bytes.Repeat([]byte{'a'}, 5000)))
	require.NoError(t, db.Set([]byte{1, 'x'}, []byte{}))
	require.NoError(t, db.Set([]byte{3, 'x'}, bytes.Repeat([]byte{'b'}, 5000)))
	return s
}

func openSynthetic(t *testing.T, dir, name string) *leveldb.DB {
	t.Helper()
	db, err := openReadOnly(dir, name)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db.DB()
}

func findRow(t *testing.T, rows []row, codec string, dictSize int, level string) row {
	t.Helper()
	for _, r := range rows {
		if r.codec == codec && r.dictSize == dictSize && r.level == level {
			require.NoError(t, r.err, "%s dict=%d level=%s", codec, dictSize, level)
			return r
		}
	}
	t.Fatalf("no row for %s dict=%d level=%s", codec, dictSize, level)
	return row{}
}

// directRatio encodes each live value on its own with the same options the
// tool uses and returns compressed/original.
func directRatio(t *testing.T, d []byte, lvl zstd.EncoderLevel, values [][]byte) float64 {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstdOptions(d, lvl)...)
	require.NoError(t, err)
	var orig, comp int
	for _, v := range values {
		if !isLive(v) {
			continue
		}
		orig += len(v)
		comp += len(enc.EncodeAll(v, nil))
	}
	require.NotZero(t, orig)
	return float64(comp) / float64(orig)
}

func TestReportedRatioMatchesDirectZstd(t *testing.T) {
	dir := t.TempDir()
	syn := writeSynthetic(t, dir, "mantlemint", 1500, 200, 30)
	db := openSynthetic(t, dir, "mantlemint")

	set, err := sample(db, 500, 1000, 42)
	require.NoError(t, err)

	// The sample is disjoint and drawn from the stored [2] values only.
	require.Len(t, set.train, 500)
	require.Len(t, set.eval, 1000)
	for _, v := range append(append([][]byte{}, set.train...), set.eval...) {
		require.True(t, syn.values[string(v)], "sampled a value that is not a stored [2] value")
	}
	seen := map[*byte]bool{}
	for _, v := range set.train {
		seen[&v[0]] = true
	}
	for _, v := range set.eval {
		require.False(t, seen[&v[0]], "a record is in both the training and the evaluation set")
	}

	rows := measure(set)
	var trainLive [][]byte
	for _, v := range set.train {
		if isLive(v) {
			trainLive = append(trainLive, v)
		}
	}
	for _, lvl := range levels {
		got := findRow(t, rows, "zstd", 0, lvl.name).liveRatio()
		require.InDelta(t, directRatio(t, nil, lvl.level, set.eval), got, 1e-9, "no dictionary, %s", lvl.name)

		for i, size := range dictSizes {
			d, err := trainDict(trainLive, size, uint32(dictIDBase+i+1))
			require.NoError(t, err)
			r := findRow(t, rows, "zstd", size, lvl.name)
			// dict.BuildZstdDict is not byte-for-byte deterministic even with
			// a fixed ID (its dictionary length moved by a byte between two
			// builds on the same input), so the dictionary rows are compared
			// within a tolerance; the no-dictionary rows above are exact.
			require.InDelta(t, len(d), r.dictBytes, float64(len(d))/100)
			require.InDelta(t, directRatio(t, d, lvl.level, set.eval), r.liveRatio(), 0.01, "%d KiB, %s", size>>10, lvl.name)
		}
	}

	// A trained dictionary must beat none on this repetitive data, which
	// shows the dictionary is actually applied.
	require.Less(t, findRow(t, rows, "zstd", 112<<10, "better").liveRatio(),
		findRow(t, rows, "zstd", 0, "better").liveRatio())
}

func TestDeletedMarkersAndEmptyValuesAreCountedAndExcludedFromLiveRatio(t *testing.T) {
	dir := t.TempDir()
	writeSynthetic(t, dir, "mantlemint", 500, 300, 40)
	db := openSynthetic(t, dir, "mantlemint")

	// Ask for more than there is, so every non-empty record is sampled.
	set, err := sample(db, 16000, 50000, 1)
	require.NoError(t, err)
	require.Equal(t, counts{
		records: 840, live: 500, deleted: 300, empty: 40,
		bytesAll: set.counts.bytesLive + 300, bytesLive: set.counts.bytesLive, bytesDeleted: 300,
	}, set.counts)
	require.Equal(t, 800, len(set.train)+len(set.eval), "empty values are never sampled")
	for _, v := range append(append([][]byte{}, set.train...), set.eval...) {
		require.NotEmpty(t, v)
	}

	var liveOrig, markers int64
	for _, v := range set.eval {
		if isLive(v) {
			liveOrig += int64(len(v))
		} else {
			require.Equal(t, []byte{flagDeleted}, v)
			markers++
		}
	}
	require.NotZero(t, markers, "the evaluation set should hold deleted markers for this test to mean anything")

	rows := measure(set)
	for _, r := range rows {
		require.NoError(t, r.err)
		require.Equal(t, liveOrig, r.origLive, "%s %s: live bytes include only flag-0 records", r.codec, r.level)
		require.Equal(t, liveOrig+markers, r.origAll, "%s %s: all bytes add the markers", r.codec, r.level)
		require.Greater(t, r.compAll, r.compLive)
	}
	r := findRow(t, rows, "zstd", 0, "default")
	require.InDelta(t, directRatio(t, nil, zstd.SpeedDefault, set.eval), r.liveRatio(), 1e-9)

	var out bytes.Buffer
	writeReport(&out, config{dir: dir, name: "mantlemint", regime: "synthetic", train: 16000, eval: 50000, seed: 1}, set, rows)
	require.Contains(t, out.String(), "deleted markers (exactly {1}): 300")
	require.Contains(t, out.String(), "empty values (not sampled, not in any ratio): 40")
}

func TestLockedStoreFailsFastSayingTheNodeMustBeStopped(t *testing.T) {
	dir := t.TempDir()
	writeSynthetic(t, dir, "mantlemint", 10, 0, 0)

	// A running node holds the store read-write.
	held, err := tmdb.NewGoLevelDB("mantlemint", dir)
	require.NoError(t, err)
	defer held.Close()

	_, err = openReadOnly(dir, "mantlemint")
	require.Error(t, err)
	require.True(t, errors.Is(err, heleveldb.ErrNodeRunning), "got %v", err)
	require.Contains(t, err.Error(), "node must be stopped")

	err = run(config{dir: dir, name: "mantlemint", regime: "era-1", train: 1, eval: 1, seed: 1}, io.Discard)
	require.True(t, errors.Is(err, heleveldb.ErrNodeRunning), "got %v", err)
}

func TestMissingStoreIsReported(t *testing.T) {
	_, err := openReadOnly(t.TempDir(), "mantlemint")
	require.Error(t, err)
	require.Contains(t, err.Error(), "mantlemint.db")
}

func TestNeverOffersBest(t *testing.T) {
	require.Len(t, levels, 2)
	require.Equal(t, "default", levels[0].name)
	require.Equal(t, zstd.SpeedDefault, levels[0].level)
	require.Equal(t, "better", levels[1].name)
	require.Equal(t, zstd.SpeedBetterCompression, levels[1].level)
	for _, l := range levels {
		require.NotEqual(t, zstd.SpeedBestCompression, l.level)
		require.NotContains(t, strings.ToLower(l.name), "best")
	}
	require.NotEqual(t, zstd.SpeedBestCompression, coldenc.TrainLevel)
}

func TestRegimeIsRequired(t *testing.T) {
	_, err := parseFlags([]string{"-dir", t.TempDir()}, io.Discard)
	require.ErrorIs(t, err, errNoRegime)

	_, err = parseFlags([]string{"-dir", t.TempDir(), "-regime", ""}, io.Discard)
	require.ErrorIs(t, err, errNoRegime)

	cfg, err := parseFlags([]string{"-dir", "/x", "-regime", "era-1"}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, config{dir: "/x", name: "mantlemint", regime: "era-1", train: 16000, eval: 50000, seed: 1}, cfg)
}

func TestEveryResultLineCarriesTheRegime(t *testing.T) {
	dir := t.TempDir()
	writeSynthetic(t, dir, "mantlemint", 1000, 100, 20)

	var out bytes.Buffer
	require.NoError(t, run(config{dir: dir, name: "mantlemint", regime: "synthetic-test", train: 300, eval: 700, seed: 3}, &out))
	t.Log("\n" + out.String())

	var tableRows int
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(line, "| ") && !strings.HasPrefix(line, "| regime ") {
			tableRows++
			require.True(t, strings.HasPrefix(line, "| synthetic-test |"), "result line without its regime: %q", line)
			require.NotContains(t, line, "error")
		}
	}
	require.Equal(t, 1+(1+len(dictSizes))*len(levels), tableRows, "snappy plus every dictionary size (and none) at every level")
}
