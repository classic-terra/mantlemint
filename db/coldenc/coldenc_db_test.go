package coldenc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tmdb "github.com/tendermint/tm-db"
	"github.com/terra-money/mantlemint/db/coldenc/coldenctest"
)

func dictionary(id uint32) Dictionary {
	return Dictionary{ID: id, Bytes: coldenctest.Dictionary(id)}
}

// newStore wraps a fresh in-memory engine. The engine is returned too, so a
// test can see what is really stored.
func newStore(t *testing.T, dicts ...Dictionary) (*DB, tmdb.DB) {
	t.Helper()
	engine := tmdb.NewMemDB()
	s, err := New(engine, dicts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s, engine
}

// reopen wraps the same engine with another set of dictionaries, the way the
// next process start would.
func reopen(t *testing.T, engine tmdb.DB, dicts ...Dictionary) *DB {
	t.Helper()
	s, err := New(engine, dicts)
	require.NoError(t, err)
	t.Cleanup(func() { s.codec.close() })
	return s
}

func hkey(s string) []byte { return append([]byte{HistoryPrefix}, s...) }

func stored(t *testing.T, engine tmdb.DB, key []byte) []byte {
	t.Helper()
	v, err := engine.Get(key)
	require.NoError(t, err)
	require.NotNil(t, v, "nothing stored under %x", key)
	return v
}

// frameDictionaryID reads the dictionary ID a stored zstd value names.
func frameDictionaryID(t *testing.T, stored []byte) uint32 {
	t.Helper()
	require.Equal(t, EnvelopeZstd, stored[0])
	var h zstd.Header
	require.NoError(t, h.Decode(stored[1:]))
	return h.DictionaryID
}

func requireDecodeError(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.ErrorIs(t, err, ErrDecode)
	var de *DecodeError
	require.True(t, errors.As(err, &de), "not a *DecodeError: %T", err)
}

// valueOf panics-safely reads an iterator's value, returning the panic.
func valueOf(it tmdb.Iterator) (v []byte, panicked error) {
	defer func() {
		if r := recover(); r != nil {
			err, ok := r.(error)
			if !ok {
				panic(r)
			}
			panicked = err
		}
	}()
	return it.Value(), nil
}

var sizes = []struct {
	name string
	size int
}{
	{"0 B", 0},
	{"1 B", 1},
	{"74 B", 74},
	{"1 KiB", 1 << 10},
	{"64 KiB", 64 << 10},
}

func TestValuesOfEverySizeRoundTripWithAndWithoutADictionary(t *testing.T) {
	for _, withDict := range []bool{false, true} {
		t.Run(fmt.Sprintf("dictionary=%v", withDict), func(t *testing.T) {
			var dicts []Dictionary
			if withDict {
				dicts = []Dictionary{dictionary(1)}
			}
			s, engine := newStore(t, dicts...)
			for i, sz := range sizes {
				value := coldenctest.Value(int64(i), sz.size)
				viaSet, viaSync, viaBatch := hkey("set/"+sz.name), hkey("sync/"+sz.name), hkey("batch/"+sz.name)
				require.NoError(t, s.Set(viaSet, value))
				require.NoError(t, s.SetSync(viaSync, value))
				b := s.NewBatch()
				require.NoError(t, b.Set(viaBatch, value))
				require.NoError(t, b.WriteSync())
				require.NoError(t, b.Close())

				for _, k := range [][]byte{viaSet, viaSync, viaBatch} {
					got, err := s.Get(k)
					require.NoError(t, err, sz.name)
					assert.Equal(t, value, got, sz.name)
					assert.NotNil(t, got, "%s: an empty value reads back as an empty slice, not nil", sz.name)

					raw := stored(t, engine, k)
					switch {
					case !withDict, sz.size == 0:
						// No dictionary means raw, and so does nothing.
						assert.Equal(t, append([]byte{EnvelopeRaw}, value...), raw, sz.name)
					case sz.size >= 1<<10:
						assert.Equal(t, uint32(1), frameDictionaryID(t, raw), sz.name)
						assert.Less(t, len(raw), len(value), sz.name)
					default:
						// Whatever was chosen, it is never larger than raw.
						assert.LessOrEqual(t, len(raw), 1+len(value), sz.name)
					}
				}
			}
		})
	}
}

func TestAFrameThatIsNotSmallerThanTheValueIsStoredRawInstead(t *testing.T) {
	s, engine := newStore(t, dictionary(1))
	// A single byte cannot be framed in less than a frame header.
	require.NoError(t, s.Set(hkey("one"), []byte{0x42}))
	assert.Equal(t, []byte{EnvelopeRaw, 0x42}, stored(t, engine, hkey("one")))
}

func TestOnlyHistoryIsEncodedAndEverythingElsePassesThroughByteForByte(t *testing.T) {
	s, engine := newStore(t, dictionary(1))
	value := coldenctest.Value(7, 1<<10)
	others := [][]byte{
		append([]byte{5}, "identity"...),
		append([]byte{5}, "dictionary/\x00\x00\x00\x01"...),
		append([]byte{5}, "watermark"...),
		append([]byte{0}, "current"...),
		append([]byte{1}, "index"...),
	}
	for _, k := range others {
		require.NoError(t, s.SetSync(k, value))
	}
	b := s.NewBatch()
	require.NoError(t, b.Set(append([]byte{5}, "batched"...), value))
	require.NoError(t, b.WriteSync())
	require.NoError(t, b.Close())
	others = append(others, append([]byte{5}, "batched"...))

	for _, k := range others {
		assert.Equal(t, value, stored(t, engine, k), "%x is stored as written", k)
		got, err := s.Get(k)
		require.NoError(t, err)
		assert.Equal(t, value, got, "%x reads the same through the encoding and beneath it", k)
	}

	// A record that is not history is readable with no dictionary at all,
	// and by a store that holds a different one.
	for _, other := range [][]Dictionary{nil, {dictionary(2)}} {
		plain := reopen(t, engine, other...)
		for _, k := range others {
			got, err := plain.Get(k)
			require.NoError(t, err)
			assert.Equal(t, value, got)
		}
	}
}

func TestIterationInBothDirectionsYieldsKeysInOrderWithDecodedValues(t *testing.T) {
	s, _ := newStore(t, dictionary(1))
	want := map[string][]byte{}
	var keys []string
	for i := 0; i < 20; i++ {
		k := fmt.Sprintf("\x02key-%02d", i)
		v := coldenctest.Value(int64(i), 64*(i+1))
		if i%5 == 0 {
			v = []byte{}
		}
		require.NoError(t, s.Set([]byte(k), v))
		want[k] = v
		keys = append(keys, k)
	}
	// Non-history keys sort around history and come back undecoded.
	require.NoError(t, s.Set([]byte("\x01before"), []byte("\x01raw")))
	require.NoError(t, s.Set([]byte("\x05after"), []byte("\x07raw")))
	want["\x01before"], want["\x05after"] = []byte("\x01raw"), []byte("\x07raw")
	all := append(append([]string{"\x01before"}, keys...), "\x05after")

	walk := func(it tmdb.Iterator, err error) []string {
		require.NoError(t, err)
		defer it.Close()
		var got []string
		for ; it.Valid(); it.Next() {
			k := string(it.Key())
			assert.Equal(t, want[k], it.Value(), "value of %q", k)
			got = append(got, k)
		}
		require.NoError(t, it.Error())
		return got
	}
	assert.Equal(t, all, walk(s.Iterator(nil, nil)))
	reversed := make([]string, len(all))
	for i, k := range all {
		reversed[len(all)-1-i] = k
	}
	assert.Equal(t, reversed, walk(s.ReverseIterator(nil, nil)))
	assert.Equal(t, keys[3:8], walk(s.Iterator([]byte(keys[3]), []byte(keys[8]))))

	// The prefixed view the driver reads history through decodes too.
	pdb := tmdb.NewPrefixDB(s, []byte("\x02key-1"))
	it, err := pdb.ReverseIterator(nil, nil)
	require.NoError(t, err)
	defer it.Close()
	require.True(t, it.Valid())
	assert.Equal(t, "9", string(it.Key()))
	assert.Equal(t, want["\x02key-19"], it.Value())
}

func TestAFrameNamingAnUnregisteredDictionaryIsATypedError(t *testing.T) {
	writer, engine := newStore(t, dictionary(2))
	value := coldenctest.Value(1, 1<<10)
	require.NoError(t, writer.Set(hkey("k"), value))
	require.Equal(t, uint32(2), frameDictionaryID(t, stored(t, engine, hkey("k"))))

	for _, dicts := range [][]Dictionary{nil, {dictionary(1)}} {
		reader := reopen(t, engine, dicts...)
		got, err := reader.Get(hkey("k"))
		requireDecodeError(t, err)
		assert.ErrorIs(t, err, zstd.ErrUnknownDictionary)
		assert.Contains(t, err.Error(), "dictionary 2")
		assert.Nil(t, got, "not the stored bytes, and not nil without an error")

		it, err := reader.Iterator(nil, nil)
		require.NoError(t, err)
		v, panicked := valueOf(it)
		require.NoError(t, it.Close())
		assert.Nil(t, v)
		requireDecodeError(t, panicked)
		assert.ErrorIs(t, panicked, zstd.ErrUnknownDictionary)
	}
}

func TestACorruptedFrameIsATypedErrorAndNothingIsRewritten(t *testing.T) {
	value := coldenctest.Value(3, 4<<10)
	corruptions := map[string]func(frame []byte) []byte{
		"truncated":         func(f []byte) []byte { return f[:len(f)/2] },
		"only the envelope": func(f []byte) []byte { return f[:1] },
		"bad magic": func(f []byte) []byte {
			f[1] ^= 0xff
			return f
		},
		"a second frame appended": func(f []byte) []byte { return append(f, f[1:]...) },
		"garbage appended":        func(f []byte) []byte { return append(f, 1, 2, 3, 4, 5, 6, 7, 8) },
		"declared size changed": func(f []byte) []byte {
			var h zstd.Header
			require.NoError(t, h.Decode(f[1:]))
			// The content size is the last field of the header, and is
			// little-endian; bump its low byte.
			f[1+h.HeaderSize-fcsFieldSize(t, f[1:])]++
			return f
		},
		"a block header destroyed": func(f []byte) []byte {
			var h zstd.Header
			require.NoError(t, h.Decode(f[1:]))
			for i := 0; i < 3; i++ {
				f[1+h.HeaderSize+i] = 0xff
			}
			return f
		},
	}
	for name, corrupt := range corruptions {
		t.Run(name, func(t *testing.T) {
			s, engine := newStore(t, dictionary(1))
			require.NoError(t, s.Set(hkey("k"), value))
			damaged := corrupt(append([]byte(nil), stored(t, engine, hkey("k"))...))
			require.NoError(t, engine.Set(hkey("k"), damaged))

			got, err := s.Get(hkey("k"))
			requireDecodeError(t, err)
			assert.Nil(t, got)

			it, err := s.ReverseIterator(nil, nil)
			require.NoError(t, err)
			v, panicked := valueOf(it)
			require.NoError(t, it.Close())
			assert.Nil(t, v)
			requireDecodeError(t, panicked)

			assert.Equal(t, damaged, stored(t, engine, hkey("k")), "a failed read never rewrites the value")
		})
	}
}

// fcsFieldSize is the width of the frame content size field, from the frame
// header descriptor.
func fcsFieldSize(t *testing.T, frame []byte) int {
	t.Helper()
	fhd := frame[4]
	switch fhd >> 6 {
	case 0:
		if fhd&(1<<5) != 0 {
			return 1
		}
		t.Fatal("the frame has no content size field")
	case 1:
		return 2
	case 2:
		return 4
	}
	return 8
}

func TestAnUnknownOrMissingEnvelopeIsATypedError(t *testing.T) {
	s, engine := newStore(t, dictionary(1))
	for _, raw := range [][]byte{{0x02, 'v'}, {0xff}, {0x7f, 0, 0}, {}} {
		require.NoError(t, engine.Set(hkey("k"), raw))
		got, err := s.Get(hkey("k"))
		requireDecodeError(t, err)
		assert.Nil(t, got)
		if len(raw) > 0 {
			assert.Contains(t, err.Error(), fmt.Sprintf("unknown envelope byte %#02x", raw[0]))
		}
	}
}

// oversizedFrame is a frame header declaring a content size of declared bytes,
// followed by one tiny raw block, as a damaged header would look.
func oversizedFrame(declared uint64) []byte {
	f := []byte{0x28, 0xb5, 0x2f, 0xfd}
	// Descriptor: an 8-byte content size, single segment, no checksum, no
	// dictionary.
	f = append(f, 0xc0|0x20)
	var size [8]byte
	binary.LittleEndian.PutUint64(size[:], declared)
	f = append(f, size[:]...)
	// A last raw block of one byte.
	f = append(f, 0x01|(0<<1)|(1<<3), 0, 0, 'x')
	return f
}

func TestAFrameDeclaringAnOversizedOutputFailsWithoutALargeAllocation(t *testing.T) {
	s, engine := newStore(t, dictionary(1))
	for _, declared := range []uint64{MaxDecodedSize + 1, 1 << 30, 1 << 40, 1<<63 - 1} {
		require.NoError(t, engine.Set(hkey("k"), append([]byte{EnvelopeZstd}, oversizedFrame(declared)...)))

		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		got, err := s.Get(hkey("k"))
		runtime.ReadMemStats(&after)

		requireDecodeError(t, err)
		assert.Nil(t, got)
		assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20), "declared %d bytes", declared)
	}

	// The decoder's own bound holds too, for a frame that got past the header
	// check: DecodeAll refuses before it allocates.
	c := s.codec
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := c.dec.DecodeAll(oversizedFrame(1<<40), nil)
	runtime.ReadMemStats(&after)
	assert.ErrorIs(t, err, zstd.ErrDecoderSizeExceeded)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20))
}

func TestAValueLargerThanTheDecodeBoundIsStoredRawSoItStaysReadable(t *testing.T) {
	s, engine := newStore(t, dictionary(1))
	value := bytes.Repeat([]byte("a"), MaxDecodedSize+1)
	require.NoError(t, s.Set(hkey("big"), value))
	assert.Equal(t, EnvelopeRaw, stored(t, engine, hkey("big"))[0])
	got, err := s.Get(hkey("big"))
	require.NoError(t, err)
	assert.Equal(t, value, got)
}

func TestValuesUnderEveryRegisteredDictionaryDecodeAndNewValuesUseTheNewest(t *testing.T) {
	first, engine := newStore(t)
	v0 := coldenctest.Value(10, 1<<10)
	require.NoError(t, first.Set(hkey("raw"), v0))

	second := reopen(t, engine, dictionary(1))
	v1 := coldenctest.Value(11, 1<<10)
	require.NoError(t, second.Set(hkey("one"), v1))

	third := reopen(t, engine, dictionary(2), dictionary(1))
	v2 := coldenctest.Value(12, 1<<10)
	require.NoError(t, third.Set(hkey("two"), v2))

	assert.Equal(t, EnvelopeRaw, stored(t, engine, hkey("raw"))[0])
	assert.Equal(t, uint32(1), frameDictionaryID(t, stored(t, engine, hkey("one"))))
	assert.Equal(t, uint32(2), frameDictionaryID(t, stored(t, engine, hkey("two"))))
	for k, want := range map[string][]byte{"raw": v0, "one": v1, "two": v2} {
		got, err := third.Get(hkey(k))
		require.NoError(t, err)
		assert.Equal(t, want, got, k)
	}
}

func TestADictionaryThatCannotBeLoadedIsRefusedNamingItsID(t *testing.T) {
	_, err := New(tmdb.NewMemDB(), []Dictionary{dictionary(1), {ID: 7, Bytes: []byte("not a dictionary")}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dictionary 7 cannot be loaded")

	_, err = New(tmdb.NewMemDB(), []Dictionary{{ID: 9, Bytes: coldenctest.Dictionary(3)}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dictionary 9 carries ID 3")

	id, err := DictionaryID(coldenctest.Dictionary(5))
	require.NoError(t, err)
	assert.Equal(t, uint32(5), id)
	_, err = DictionaryID([]byte("nope"))
	assert.Error(t, err)
}

func TestANilValueIsRefusedByTheEngineAsBefore(t *testing.T) {
	s, _ := newStore(t, dictionary(1))
	assert.Error(t, s.Set(hkey("k"), nil))
	b := s.NewBatch()
	assert.Error(t, b.Set(hkey("k"), nil))
	require.NoError(t, b.Close())
}

func TestConcurrentDecodesPassTheRaceDetector(t *testing.T) {
	s, _ := newStore(t, dictionary(1))
	const n = 64
	values := coldenctest.Values(100, n, 1<<10)
	for i, v := range values {
		require.NoError(t, s.Set(hkey(fmt.Sprintf("%03d", i)), v))
	}
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for g := 0; g < 32; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < 50; r++ {
				i := (g*7 + r) % n
				k := hkey(fmt.Sprintf("%03d", i))
				got, err := s.Get(k)
				if err == nil && !bytes.Equal(got, values[i]) {
					err = fmt.Errorf("key %d decoded wrongly", i)
				}
				if err == nil {
					it, ierr := s.Iterator(k, nil)
					if ierr != nil {
						err = ierr
					} else {
						if !bytes.Equal(it.Value(), values[i]) {
							err = fmt.Errorf("key %d iterated wrongly", i)
						}
						_ = it.Close()
					}
				}
				if err == nil && r%10 == 0 {
					// Writers encode concurrently with the readers.
					err = s.Set(hkey(fmt.Sprintf("w-%d-%d", g, r)), values[i])
				}
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestClosingTwiceIsSafe(t *testing.T) {
	s, err := New(tmdb.NewMemDB(), []Dictionary{dictionary(1)})
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_ = s.Close()
}

// --- throughput ---------------------------------------------------------------

func benchmarkEncode(b *testing.B, size int) {
	c, err := newCodec([]Dictionary{dictionary(1)})
	require.NoError(b, err)
	defer c.close()
	values := coldenctest.Values(1000, 4096, size)
	var in, out int
	b.ResetTimer()
	start := time.Now()
	for i := 0; i < b.N; i++ {
		v := values[i%len(values)]
		out += len(c.encode(v))
		in += len(v)
	}
	b.SetBytes(int64(size))
	b.ReportMetric(float64(b.N)/time.Since(start).Seconds(), "values/s")
	b.ReportMetric(float64(out)/float64(in), "stored/raw")
}

func benchmarkDecode(b *testing.B, size int) {
	c, err := newCodec([]Dictionary{dictionary(1)})
	require.NoError(b, err)
	defer c.close()
	values := coldenctest.Values(1000, 4096, size)
	encoded := make([][]byte, len(values))
	for i, v := range values {
		encoded[i] = c.encode(v)
	}
	b.ResetTimer()
	start := time.Now()
	for i := 0; i < b.N; i++ {
		if _, err := c.decode(encoded[i%len(encoded)]); err != nil {
			b.Fatal(err)
		}
	}
	b.SetBytes(int64(size))
	b.ReportMetric(float64(b.N)/time.Since(start).Seconds(), "values/s")
}

func BenchmarkEncode74B(b *testing.B)  { benchmarkEncode(b, 74) }
func BenchmarkEncode1KiB(b *testing.B) { benchmarkEncode(b, 1<<10) }
func BenchmarkDecode74B(b *testing.B)  { benchmarkDecode(b, 74) }
func BenchmarkDecode1KiB(b *testing.B) { benchmarkDecode(b, 1<<10) }

// BenchmarkGenesisFlush writes 16 MiB of history through one batch into a
// goleveldb with compression off, as the startup genesis flush does, so the
// encode cost is measured together with the write it delays.
func BenchmarkGenesisFlush(b *testing.B) {
	for _, size := range []int{74, 1 << 10} {
		b.Run(fmt.Sprintf("%dB", size), func(b *testing.B) {
			const total = 16 << 20
			n := total / size
			values := coldenctest.Values(5000, 4096, size)
			b.SetBytes(int64(n * size))
			var elapsed time.Duration
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				engine, err := tmdb.NewGoLevelDB("bench", b.TempDir())
				require.NoError(b, err)
				s, err := New(engine, []Dictionary{dictionary(1)})
				require.NoError(b, err)
				b.StartTimer()
				timed := time.Now()
				batch := s.NewBatch()
				key := make([]byte, 9)
				key[0] = HistoryPrefix
				for j := 0; j < n; j++ {
					binary.BigEndian.PutUint64(key[1:], uint64(j))
					require.NoError(b, batch.Set(key, values[j%len(values)]))
				}
				require.NoError(b, batch.WriteSync())
				elapsed += time.Since(timed)
				b.StopTimer()
				require.NoError(b, batch.Close())
				require.NoError(b, s.Close())
				b.StartTimer()
			}
			b.ReportMetric(float64(n*b.N)/elapsed.Seconds(), "values/s")
		})
	}
}
