package actor

import (
	"strings"
	"unicode/utf8"
)

// TailBytes is how much of a step's output is sent back as its log tail.
const TailBytes = 32768

// Tail is an io.Writer that keeps only the last max bytes written to it.
// Memory never grows past max plus one write.
type Tail struct {
	max int
	buf []byte
}

// NewTail returns a Tail that keeps the last max bytes.
func NewTail(max int) *Tail {
	return &Tail{max: max}
}

// Write appends p and drops the oldest bytes beyond max.
func (t *Tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		n := copy(t.buf, t.buf[len(t.buf)-t.max:])
		t.buf = t.buf[:n]
	}
	return len(p), nil
}

// String returns the kept bytes as valid UTF-8, at most max bytes long. Bytes
// that are not valid UTF-8 (a rune cut in half, binary output) are dropped, so
// the result is never longer than what was kept.
func (t *Tail) String() string {
	var sb strings.Builder
	sb.Grow(len(t.buf))
	for b := t.buf; len(b) > 0; {
		r, n := utf8.DecodeRune(b)
		if r != utf8.RuneError || n != 1 {
			sb.Write(b[:n])
		}
		b = b[n:]
	}
	return sb.String()
}
