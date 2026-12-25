package annotations

import (
	_ "embed"
	"strconv"
	"strings"
)

// twemojiManifest holds the stem of every emoji Twemoji draws, one a line: a byte copy of the app's
// src/lib/twemoji-manifest.txt. A new Twemoji release updates this copy first, so pug never refuses an emoji the
// dashboard offers.
//
//go:embed twemoji.txt
var twemojiManifest string

var twemojiStems = func() map[string]struct{} {
	lines := strings.Split(strings.TrimSuffix(twemojiManifest, "\n"), "\n")
	stems := make(map[string]struct{}, len(lines))
	for _, stem := range lines {
		stems[stem] = struct{}{}
	}
	return stems
}()

const (
	zeroWidthJoiner     = 0x200D
	variationSelector16 = 0xFE0F
)

// twemojiStem names an emoji's file the way Twemoji does: its code points in lowercase hex, joined by "-", without
// U+FE0F unless the emoji holds a zero-width joiner.
func twemojiStem(emoji string) string {
	keepVariationSelector := strings.ContainsRune(emoji, zeroWidthJoiner)
	var b strings.Builder
	for _, r := range emoji {
		if r == variationSelector16 && !keepVariationSelector {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('-')
		}
		b.WriteString(strconv.FormatInt(int64(r), 16))
	}
	return b.String()
}

// drawable reports whether emoji is a single emoji that Twemoji draws.
func drawable(emoji string) bool {
	_, ok := twemojiStems[twemojiStem(emoji)]
	return ok
}
