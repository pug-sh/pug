package annotations

import (
	"regexp"
	"strings"
	"testing"
)

// Emoji are built from code points, so this file stays ASCII.

// TestTwemojiManifest pins nothing that a new Twemoji release changes, so a release touches only twemoji.txt.
func TestTwemojiManifest(t *testing.T) {
	stems := strings.Split(strings.TrimSuffix(twemojiManifest, "\n"), "\n")
	// Version 17 draws 4,010 already, so fewer than 4,000 mean a copy that was cut short.
	if len(stems) < 4000 {
		t.Errorf("twemoji.txt has %d stems; want at least 4000", len(stems))
	}
	stem := regexp.MustCompile(`^[0-9a-f]+(-[0-9a-f]+)*$`)
	for i, s := range stems {
		if !stem.MatchString(s) {
			t.Errorf("line %d, %q, is not a stem", i+1, s)
		}
		if i > 0 && s <= stems[i-1] {
			t.Errorf("line %d, %q, doesn't sort after %q", i+1, s, stems[i-1])
		}
	}
}

// The app's twemoji.test.ts checks its twemojiStem on the same seven emoji.
func TestTwemojiStem(t *testing.T) {
	for _, c := range []struct {
		name  string
		emoji []rune
		want  string
	}{
		{"a rocket", []rune{0x1F680}, "1f680"},
		{"a red heart", []rune{0x2764, 0xFE0F}, "2764"},
		{"a red heart without U+FE0F", []rune{0x2764}, "2764"},
		{"keycap #", []rune{0x23, 0xFE0F, 0x20E3}, "23-20e3"},
		{"the copyright sign", []rune{0xA9, 0xFE0F}, "a9"},
		{"eye in speech bubble", []rune{0x1F441, 0xFE0F, 0x200D, 0x1F5E8, 0xFE0F}, "1f441-fe0f-200d-1f5e8-fe0f"},
		{
			"a kiss with two skin tones",
			[]rune{0x1F9D1, 0x1F3FF, 0x200D, 0x2764, 0xFE0F, 0x200D, 0x1F48B, 0x200D, 0x1F9D1, 0x1F3FE},
			"1f9d1-1f3ff-200d-2764-fe0f-200d-1f48b-200d-1f9d1-1f3fe",
		},
	} {
		if got := twemojiStem(string(c.emoji)); got != c.want {
			t.Errorf("twemojiStem(%s) = %q; want %q", c.name, got, c.want)
		}
	}
}

func TestDrawable(t *testing.T) {
	for _, c := range []struct {
		name  string
		emoji string
		want  bool
	}{
		{"a rocket", string(rune(0x1F680)), true},
		{"a red heart", string([]rune{0x2764, 0xFE0F}), true},
		{"a red heart without U+FE0F", string(rune(0x2764)), true},
		{"keycap #", string([]rune{0x23, 0xFE0F, 0x20E3}), true},
		{"India's flag", string([]rune{0x1F1EE, 0x1F1F3}), true},
		{"the pirate flag", string([]rune{0x1F3F4, 0x200D, 0x2620, 0xFE0F}), true},
		{"eye in speech bubble", string([]rune{0x1F441, 0xFE0F, 0x200D, 0x1F5E8, 0xFE0F}), true},
		{"eye in speech bubble without U+FE0F", string([]rune{0x1F441, 0x200D, 0x1F5E8}), true},
		{
			"a kiss with two skin tones, 35 bytes",
			string([]rune{0x1F9D1, 0x1F3FF, 0x200D, 0x2764, 0xFE0F, 0x200D, 0x1F48B, 0x200D, 0x1F9D1, 0x1F3FE}),
			true,
		},
		{"nothing", "", false},
		{"a letter", "a", false},
		{"two rockets", string([]rune{0x1F680, 0x1F680}), false},
		{"a rocket and a space", string([]rune{0x1F680, 0x20}), false},
		{"a dog joined to a rocket", string([]rune{0x1F436, 0x200D, 0x1F680}), false},
		{"the replacement character", string(rune(0xFFFD)), false},
		{"a lone U+FE0F", string(rune(0xFE0F)), false},
		{"invalid UTF-8", string([]byte{0xFF}), false},
	} {
		if got := drawable(c.emoji); got != c.want {
			t.Errorf("drawable(%s) = %v; want %v", c.name, got, c.want)
		}
	}
}
