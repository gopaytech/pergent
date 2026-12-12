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

// String returns the kept bytes as valid UTF-8. A leading rune that was cut in
// half is dropped.
func (t *Tail) String() string {
	b := t.buf
	for i := 0; i < utf8.UTFMax-1 && len(b) > 0 && !utf8.RuneStart(b[0]); i++ {
		b = b[1:]
	}
	return strings.ToValidUTF8(string(b), "�")
}
