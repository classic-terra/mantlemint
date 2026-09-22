package coldenc

import (
	"errors"
	"fmt"

	tmdb "github.com/tendermint/tm-db"
)

// flagLive is the first byte of a history record that holds a value, as the
// driver above writes it; a deletion is the single byte 1.
const flagLive byte = 0x00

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
