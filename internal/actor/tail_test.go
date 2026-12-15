package actor

import (
	"bytes"
	"testing"
	"unicode/utf8"
)

func TestTailKeepsLast(t *testing.T) {
	tl := NewTail(8)
	for _, s := range []string{"0123", "456789", "abc"} {
		if n, err := tl.Write([]byte(s)); err != nil || n != len(s) {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	if got := tl.String(); got != "56789abc" {
		t.Fatalf("String() = %q, want %q", got, "56789abc")
	}
}

func TestTailValidUTF8(t *testing.T) {
	tl := NewTail(4)
	tl.Write([]byte("xé€"))
	got := tl.String()
	if !utf8.ValidString(got) {
		t.Fatalf("String() = %q is not valid UTF-8", got)
	}
	if got != "€" {
		t.Fatalf("String() = %q, want %q", got, "€")
	}
}

func TestTailBounded(t *testing.T) {
	tl := NewTail(16)
	for i := 0; i < 1000; i++ {
		tl.Write([]byte("0123456789"))
	}
	if len(tl.buf) > 16+10 {
		t.Fatalf("buffer grew to %d bytes", len(tl.buf))
	}
}

func TestTailBinaryBounded(t *testing.T) {
	tl := NewTail(8)
	tl.Write(bytes.Repeat([]byte{0xff}, 100))
	got := tl.String()
	if len(got) > 8 || !utf8.ValidString(got) {
		t.Fatalf("String() = %q (len %d)", got, len(got))
	}
}

func TestTailCutRune(t *testing.T) {
	for cut := 1; cut <= 3; cut++ {
		tl := NewTail(cut)
		tl.Write([]byte("a😀")) // 4-byte rune
		got := tl.String()
		if !utf8.ValidString(got) || len(got) > cut {
			t.Errorf("cut %d: String() = %q", cut, got)
		}
	}
}
