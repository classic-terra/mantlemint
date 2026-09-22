package heleveldb

import (
	"errors"
	"fmt"
)

// ErrHistoryRead means a read of the height-suffixed history failed: the
// store could not say which version of a key was visible at a height. It is
// distinct from absence. A key with no version at or below a height reads as
// nil with no error, and a caller must never be handed that nil for a read
// that failed, because it would look like a legitimate answer. Test for it
// with errors.Is(err, ErrHistoryRead).
var ErrHistoryRead = errors.New("history read failed")

// HistoryReadError carries the key, the height and the underlying cause of a
// failed history read. It matches ErrHistoryRead under errors.Is, and unwraps
// to its cause, so a caller can also test for the cause itself.
type HistoryReadError struct {
	Key    []byte
	Height int64
	Err    error
}

func (e *HistoryReadError) Error() string {
	return fmt.Sprintf("%v: key %x at height %d: %v", ErrHistoryRead, e.Key, e.Height, e.Err)
}

func (e *HistoryReadError) Unwrap() error {
	return e.Err
}

func (e *HistoryReadError) Is(target error) bool {
	return target == ErrHistoryRead
}

// newHistoryReadError wraps cause, unless it already reports a failed history
// read, so that an error raised further down (by a decoding layer beneath the
// driver, say) keeps its own message instead of being wrapped twice.
func newHistoryReadError(height int64, key []byte, cause error) error {
	if errors.Is(cause, ErrHistoryRead) {
		return cause
	}
	return &HistoryReadError{Key: key, Height: height, Err: cause}
}
