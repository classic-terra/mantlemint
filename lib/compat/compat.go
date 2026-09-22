// Package compat provides the few standard library functions this code uses
// that are newer than Go 1.16, the toolchain terra core v0.5.5-oracle was
// built with and this era is built with. The toolchain is part of what decides
// how blocks execute (Go 1.19 changed sort.Sort, which the oracle's tally
// depends on before height 5,701,000), so the era is built with the old one
// rather than the code with a new one.
package compat

import (
	"encoding/binary"
	"errors"
	"strings"
	"sync/atomic"
)

// Join is errors.Join (Go 1.20): nil when every error is nil, otherwise an
// error whose message is the non-nil messages on separate lines and which
// errors.Is and errors.As see through to each of them. Go 1.16's errors has
// no multi-error unwrapping, so the joined error implements Is and As itself.
func Join(errs ...error) error {
	var kept []error
	for _, err := range errs {
		if err != nil {
			kept = append(kept, err)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return &joinError{errs: kept}
}

type joinError struct {
	errs []error
}

func (e *joinError) Error() string {
	msgs := make([]string, len(e.errs))
	for i, err := range e.errs {
		msgs[i] = err.Error()
	}
	return strings.Join(msgs, "\n")
}

func (e *joinError) Is(target error) bool {
	for _, err := range e.errs {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (e *joinError) As(target interface{}) bool {
	for _, err := range e.errs {
		if errors.As(err, target) {
			return true
		}
	}
	return false
}

// Unwrap returns the joined errors, as errors.Join's does.
func (e *joinError) Unwrap() []error { return e.errs }

// AppendUvarint is binary.AppendUvarint (Go 1.19).
func AppendUvarint(b []byte, v uint64) []byte {
	var buf [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(buf[:], v)
	return append(b, buf[:n]...)
}

// AppendUint32 is binary.BigEndian.AppendUint32 (Go 1.19).
func AppendUint32(b []byte, v uint32) []byte {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], v)
	return append(b, buf[:]...)
}

// AppendUint64 is binary.BigEndian.AppendUint64 (Go 1.19).
func AppendUint64(b []byte, v uint64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	return append(b, buf[:]...)
}

// Uint64 is atomic.Uint64 (Go 1.19), with the methods this code uses. The
// value is the first field, so it is 64-bit aligned wherever the struct is.
type Uint64 struct{ v uint64 }

func (x *Uint64) Load() uint64            { return atomic.LoadUint64(&x.v) }
func (x *Uint64) Store(v uint64)          { atomic.StoreUint64(&x.v, v) }
func (x *Uint64) Add(delta uint64) uint64 { return atomic.AddUint64(&x.v, delta) }

// Int64 is atomic.Int64 (Go 1.19), with the methods this code uses.
type Int64 struct{ v int64 }

func (x *Int64) Load() int64           { return atomic.LoadInt64(&x.v) }
func (x *Int64) Store(v int64)         { atomic.StoreInt64(&x.v, v) }
func (x *Int64) Add(delta int64) int64 { return atomic.AddInt64(&x.v, delta) }
