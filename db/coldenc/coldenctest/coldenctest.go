// Package coldenctest makes synthetic history values and zstd dictionaries
// for the tests of the cold encoding and the stores built on it. It is
// imported by tests only.
package coldenctest

import (
	"fmt"
	"math/rand"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// Value returns a deterministic value of about size bytes shaped like state:
// repeated field names and addresses with varying numbers, so that a
// dictionary trained on similar values has something to find.
func Value(seed int64, size int) []byte {
	r := rand.New(rand.NewSource(seed))
	denoms := []string{"uluna", "uusd", "ukrw", "usdr", "umnt"}
	out := make([]byte, 0, size+128)
	out = append(out, fmt.Sprintf(`{"@type":"/cosmos.bank.v1beta1.Balance","address":"terra1%038x","coins":[`, r.Uint64())...)
	for len(out) < size {
		out = append(out, fmt.Sprintf(`{"denom":"%s","amount":"%d"},`, denoms[r.Intn(len(denoms))], r.Int63n(1_000_000_000_000))...)
	}
	return out[:size]
}

// Values returns n values of about size bytes each, from seeds base..base+n-1.
func Values(base int64, n, size int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = Value(base+int64(i), size)
	}
	return out
}

var (
	dictsMu sync.Mutex
	dicts   = map[uint32][]byte{}
)

// Dictionary returns a zstd dictionary carrying id in its header, built from
// values like Value's. The same id always returns the same bytes within a
// process.
func Dictionary(id uint32) []byte {
	dictsMu.Lock()
	defer dictsMu.Unlock()
	if d, ok := dicts[id]; ok {
		return d
	}
	samples := Values(int64(id)*1_000_000, 256, 512)
	var history []byte
	for _, s := range samples[:64] {
		history = append(history, s...)
	}
	d, err := zstd.BuildDict(zstd.BuildDictOptions{
		ID:       id,
		Contents: samples,
		History:  history,
		Offsets:  [3]int{1, 4, 8},
		Level:    zstd.SpeedDefault,
	})
	if err != nil {
		panic(fmt.Sprintf("cannot build test dictionary %d: %v", id, err))
	}
	dicts[id] = d
	return d
}
