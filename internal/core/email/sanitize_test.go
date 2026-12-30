package email

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// A display name whose byte-length cap falls inside a multi-byte rune must be
// truncated on a rune boundary, never mid-rune (which would emit invalid UTF-8
// into the subject/body).
func TestSanitizeDisplayTruncatesOnRuneBoundary(t *testing.T) {
	in := strings.Repeat("a", 119) + "€" // 119 + 3 bytes = 122, cap is 120
	got := sanitizeDisplay(in)
	if !utf8.ValidString(got) {
		t.Fatalf("sanitizeDisplay produced invalid UTF-8: %q", got)
	}
	if len(got) > 120 {
		t.Fatalf("sanitizeDisplay exceeded 120-byte cap: %d bytes", len(got))
	}
}

func TestSanitizeDisplayStripsControlChars(t *testing.T) {
	got := sanitizeDisplay("a\nb\rc\x00d\x7fe")
	if want := "abcde"; got != want {
		t.Fatalf("sanitizeDisplay = %q, want %q", got, want)
	}
}

func TestSanitizeDisplayPreservesTab(t *testing.T) {
	got := sanitizeDisplay("a\tb")
	if want := "a\tb"; got != want {
		t.Fatalf("sanitizeDisplay = %q, want %q", got, want)
	}
}

// None of these can be seen, and each can break the line or turn the text around after a
// name.
func TestSanitizeDisplayStripsLineBreaksAndDirectionMarks(t *testing.T) {
	for _, r := range "\u0085\u009b\u2028\u2029\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069" {
		if got := sanitizeDisplay("a" + string(r) + "b"); got != "ab" {
			t.Errorf("sanitizeDisplay keeps %U: %q", r, got)
		}
	}
	// Joiners shape emoji and some scripts' letters.
	for _, name := range []string{"\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645", "\u2764\ufe0f\u200d\U0001f525"} {
		if got := sanitizeDisplay(name); got != name {
			t.Errorf("sanitizeDisplay = %q, want %q", got, name)
		}
	}
}
