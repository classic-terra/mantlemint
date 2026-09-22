// Package coldenctest makes synthetic history values and zstd dictionaries
// for the tests of the cold encoding and the stores built on it. It is
// imported by tests only.
package coldenctest

import (
	"embed"
	"fmt"
	"math/rand"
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

// dictionaries are zstd dictionaries built, by the helper this file used to
// hold, with klauspost/compress v1.17.11 under Go 1.21: this era builds with
// Go 1.16, whose klauspost/compress (v1.15.9) cannot train dictionaries. They
// are the same bytes the tests built at run time before.
//
//go:embed testdata/*.dict
var dictionaries embed.FS

func fixture(name string) []byte {
	d, err := dictionaries.ReadFile("testdata/" + name)
	if err != nil {
		panic(fmt.Sprintf("no test dictionary %s: %v (see testdata)", name, err))
	}
	return d
}

// Dictionary returns a zstd dictionary carrying id in its header, built from
// values like Value's. Only the ids the tests use exist.
func Dictionary(id uint32) []byte {
	return fixture(fmt.Sprintf("%d.dict", id))
}

// OtherDictionary returns a valid dictionary carrying id whose bytes differ
// from Dictionary(id).
func OtherDictionary(id uint32) []byte {
	return fixture(fmt.Sprintf("other-%d.dict", id))
}
