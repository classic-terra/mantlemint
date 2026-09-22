package coldenc

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/klauspost/compress/dict"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/coldenc/coldenctest"
)

// live is a history record holding value, as the driver above writes it.
func live(value []byte) []byte {
	return append([]byte{flagLive}, value...)
}

// trainingValues are live history records varied enough to train on.
func trainingValues(n int) [][]byte {
	out := make([][]byte, n)
	for i, v := range coldenctest.Values(42, n, 200) {
		out[i] = live(v)
	}
	return out
}

func TestSamplingSpreadsAcrossTheWholeHistoryKeyspace(t *testing.T) {
	db := tmdb.NewMemDB()
	// Five key ranges of 2,000 values each, told apart by the value they
	// hold. The first 500 values in key order all come from range 0: a
	// sample that took them would train on one narrow, uniform range, which
	// is what made the builder panic on real era-1 history.
	const ranges, perRange = 5, 2000
	for r := 0; r < ranges; r++ {
		for i := 0; i < perRange; i++ {
			key := []byte(fmt.Sprintf("\x02range-%d/key-%06d", r, i))
			require.NoError(t, db.Set(key, live([]byte(fmt.Sprintf("range %d value %d", r, i)))))
		}
	}
	// Records that are not live values, and keys that are not history, are
	// never sampled.
	require.NoError(t, db.Set([]byte("\x02deleted"), []byte{1}))
	require.NoError(t, db.Set([]byte("\x02empty-value"), []byte{flagLive}))
	require.NoError(t, db.Set([]byte("\x00current"), live([]byte("state"))))
	require.NoError(t, db.Set([]byte("\x05topology"), []byte{1, 2, 3}))

	s, err := SampleHistory(db, 500, 1)
	require.NoError(t, err)
	assert.Len(t, s.Values, 500)
	assert.EqualValues(t, ranges*perRange+2, s.Records)
	assert.EqualValues(t, ranges*perRange, s.Live)

	seen := map[string]int{}
	for _, v := range s.Values {
		require.Equal(t, flagLive, v[0])
		seen[string(v[1:8])]++
	}
	for r := 0; r < ranges; r++ {
		assert.Greater(t, seen[fmt.Sprintf("range %d", r)], 50, "range %d is under-represented in the sample: %v", r, seen)
	}

	again, err := SampleHistory(db, 500, 1)
	require.NoError(t, err)
	assert.Equal(t, s.Values, again.Values, "the same seed must draw the same sample")
}

func TestSamplingAStoreSmallerThanTheSampleTakesEveryLiveValue(t *testing.T) {
	db := tmdb.NewMemDB()
	for i := 0; i < 10; i++ {
		require.NoError(t, db.Set([]byte(fmt.Sprintf("\x02k%d", i)), live([]byte{byte(i), 'x'})))
	}
	s, err := SampleHistory(db, 100, 1)
	require.NoError(t, err)
	assert.Len(t, s.Values, 10)
}

func TestSamplingReadsTheValuesAsWrittenThroughTheEncoding(t *testing.T) {
	enc, engine := newStore(t, dictionary(1))
	want := map[string]bool{}
	for i, v := range trainingValues(50) {
		require.NoError(t, enc.Set(hkey(fmt.Sprintf("k%03d", i)), v))
		want[string(v)] = true
	}
	// The engine beneath holds frames, which are not what the driver wrote.
	raw, err := engine.Get(hkey("k000"))
	require.NoError(t, err)
	require.Equal(t, EnvelopeZstd, raw[0])

	s, err := SampleHistory(enc, 100, 1)
	require.NoError(t, err)
	require.Len(t, s.Values, 50)
	for _, v := range s.Values {
		assert.True(t, want[string(v)], "the sample holds %x, which was never written", v[:8])
	}
}

func TestSamplingAValueThatCannotBeDecodedIsAnError(t *testing.T) {
	enc, engine := newStore(t)
	require.NoError(t, enc.Set(hkey("a"), live([]byte("fine"))))
	require.NoError(t, engine.Set(hkey("b"), []byte{0x7f, 'x'}))

	_, err := SampleHistory(enc, 10, 1)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrDecode)
}

func TestTrainingBuildsALoadableDictionaryCarryingTheRequestedID(t *testing.T) {
	d, err := Train(trainingValues(2000), 7, DefaultMaxDictSize)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(d), DefaultMaxDictSize+1024, "the dictionary is far larger than asked for")

	id, err := DictionaryID(d)
	require.NoError(t, err)
	assert.EqualValues(t, 7, id)

	// It compresses history like the history it was trained on.
	enc, engine := newStore(t, Dictionary{ID: 7, Bytes: d})
	v := trainingValues(2001)[2000]
	require.NoError(t, enc.Set(hkey("v"), v))
	raw, err := engine.Get(hkey("v"))
	require.NoError(t, err)
	assert.EqualValues(t, 7, frameDictionaryID(t, raw))
	assert.Less(t, len(raw), len(v))
}

func TestABuilderPanicIsReturnedAsAnErrorNamingTheSampleCount(t *testing.T) {
	// Identical values make dict.BuildZstdDict (klauspost/compress v1.17.11)
	// panic inside zstd.BuildDict, the same failure real era-1 history
	// sampled from one narrow key range produced.
	identical := make([][]byte, 300)
	for i := range identical {
		identical[i] = live([]byte("the same value, again and again"))
	}
	_, err := Train(identical, 1, DefaultMaxDictSize)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "on 300 values")
	assert.Contains(t, err.Error(), "panicked")

	// And whatever the builder panics with.
	restore := buildZstdDict
	t.Cleanup(func() { buildZstdDict = restore })
	buildZstdDict = func([][]byte, dict.Options) ([]byte, error) {
		panic("slice bounds out of range [-62006:]")
	}
	_, err = Train(trainingValues(20), 1, DefaultMaxDictSize)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "training a dictionary on 20 values failed: the dictionary builder panicked: slice bounds out of range [-62006:]")
}

func TestATrainedDictionaryIsCheckedBeforeItIsReturned(t *testing.T) {
	restore := buildZstdDict
	t.Cleanup(func() { buildZstdDict = restore })

	buildZstdDict = func([][]byte, dict.Options) ([]byte, error) { return coldenctest.Dictionary(9), nil }
	_, err := Train(trainingValues(20), 3, DefaultMaxDictSize)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "carries ID 9, not the 3")

	buildZstdDict = func([][]byte, dict.Options) ([]byte, error) { return []byte("not a dictionary"), nil }
	_, err = Train(trainingValues(20), 3, DefaultMaxDictSize)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a loadable zstd dictionary")
}

func TestTrainingIsTailoredToTheBetterLevelWithTheMeasuredSettings(t *testing.T) {
	restore := buildZstdDict
	t.Cleanup(func() { buildZstdDict = restore })
	var got dict.Options
	var inputs [][]byte
	buildZstdDict = func(in [][]byte, o dict.Options) ([]byte, error) {
		got, inputs = o, in
		return restore(in, o)
	}
	huge := live(bytes.Repeat([]byte("x"), 100<<10))
	samples := append(trainingValues(500), huge)
	_, err := Train(samples, 4, 1234)
	require.NoError(t, err)

	assert.Equal(t, TrainLevel, got.ZstdLevel)
	assert.Equal(t, 6, got.HashBytes)
	assert.Equal(t, 1234, got.MaxDictSize)
	assert.EqualValues(t, 4, got.ZstdDictID)
	assert.True(t, got.ZstdDictCompat)
	assert.Len(t, inputs[len(inputs)-1], MaxTrainingValueBytes, "a training input over the cap was not cut")
}

func TestTrainingRefusesWhatCannotMakeADictionary(t *testing.T) {
	_, err := Train(trainingValues(20), 0, DefaultMaxDictSize)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ID other than 0")
	_, err = Train(nil, 1, DefaultMaxDictSize)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no values to train on")
	_, err = Train(trainingValues(20), 1, 0)
	assert.Error(t, err)
}
