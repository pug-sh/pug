package annotations

import (
	_ "embed"
	"strconv"
	"strings"
)

// twemojiManifest holds the stem of every emoji Twemoji 17 draws, one a line: a byte copy of the app's
// src/lib/twemoji-manifest.txt, which `bun run sync:twemoji` writes there. A new Twemoji release updates this copy
// first, so pug never refuses an emoji the dashboard offers.
//
//go:embed twemoji.txt
var twemojiManifest string

// twemojiManifestSHA256 pins the copy, as the app's manifest test pins the original.
const twemojiManifestSHA256 = "710a493ad8aa428dbf580cf29d3ac8d611dd7b42b80f5160a0a16563f20a6722"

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

// drawable reports whether emoji is a single emoji that Twemoji 17 draws.
func drawable(emoji string) bool {
	_, ok := twemojiStems[twemojiStem(emoji)]
	return ok
}
