package compat

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"testing"
)

func TestJoin(t *testing.T) {
	if Join(nil, nil) != nil {
		t.Fatal("Join of nils must be nil")
	}
	var pathErr *os.PathError
	joined := Join(io.EOF, nil, &os.PathError{Op: "open", Path: "x", Err: io.ErrUnexpectedEOF})
	if !errors.Is(joined, io.EOF) || !errors.Is(joined, io.ErrUnexpectedEOF) {
		t.Fatal("errors.Is must see every joined error")
	}
	if !errors.As(joined, &pathErr) || pathErr.Path != "x" {
		t.Fatal("errors.As must see every joined error")
	}
	if errors.Is(joined, io.ErrClosedPipe) {
		t.Fatal("errors.Is must not match an error that was not joined")
	}
	if joined.Error() != "EOF\nopen x: unexpected EOF" {
		t.Fatalf("message %q", joined.Error())
	}
}

func TestAppend(t *testing.T) {
	var want [binary.MaxVarintLen64]byte
	for _, v := range []uint64{0, 1, 127, 128, 1 << 40, ^uint64(0)} {
		n := binary.PutUvarint(want[:], v)
		if got := AppendUvarint([]byte{9}, v); string(got) != string(append([]byte{9}, want[:n]...)) {
			t.Fatalf("AppendUvarint(%d) = %x", v, got)
		}
	}
	if got := AppendUint32([]byte{9}, 0x01020304); string(got) != "\x09\x01\x02\x03\x04" {
		t.Fatalf("AppendUint32 = %x", got)
	}
	if got := AppendUint64(nil, 0x0102030405060708); string(got) != "\x01\x02\x03\x04\x05\x06\x07\x08" {
		t.Fatalf("AppendUint64 = %x", got)
	}
}
