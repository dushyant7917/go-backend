package utils

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateNeverSplitsACharacter(t *testing.T) {
	s := strings.Repeat("भुगतान", 100) // 3-byte characters
	for n := 1; n < 40; n++ {
		got := Truncate(s, n)
		if len(got) > n || !utf8.ValidString(got) {
			t.Fatalf("Truncate(_, %d) = %q (%d bytes, valid=%v)", n, got, len(got), utf8.ValidString(got))
		}
	}
	if Truncate("abc", 10) != "abc" || Truncate("abcdef", 3) != "abc" || Truncate("abc", 0) != "" {
		t.Fatal("plain truncation broke")
	}
}

func TestFirstNonEmpty(t *testing.T) {
	if FirstNonEmpty("", "", "x", "y") != "x" || FirstNonEmpty("", "") != "" || FirstNonEmpty() != "" {
		t.Fatal("FirstNonEmpty broke")
	}
}

func TestDeref(t *testing.T) {
	s := "x"
	if Deref(&s) != "x" || Deref(nil) != "" {
		t.Fatal("Deref broke")
	}
}

func TestE164Phone(t *testing.T) {
	for _, c := range [][3]string{
		{"91", "9876543210", "+919876543210"}, {"+91", "9876543210", "+919876543210"},
		{"91", "09876543210", "+919876543210"}, {" +91 ", " 09876543210 ", "+919876543210"},
		{"39", "0612345678", "+390612345678"},
	} {
		if got := E164Phone(c[0], c[1]); got != c[2] {
			t.Errorf("E164Phone(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}
