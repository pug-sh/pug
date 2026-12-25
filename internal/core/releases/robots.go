package releases

import (
	"encoding/hex"
	"fmt"
	"strings"
)

// robotName is PugBot's name in a robots.txt.
const robotName = "PugBot"

type robotsRule struct {
	allow   bool
	pattern string
}

// robotsAllow reports whether a robots.txt lets PugBot ask for path, as RFC 9309 has it: by the rules of every group that
// names PugBot or, when none does, of those for every robot. The longest rule that matches decides, one that allows on a
// tie. Without one, path is allowed.
func robotsAllow(robots []byte, path string) bool {
	var ours, everyones []robotsRule
	var named, inOurs, inEveryones bool
	ruled := true // whether the group being read has rules, so that a robot's name starts another
	for _, line := range strings.FieldsFunc(strings.TrimPrefix(string(robots), "\ufeff"), func(r rune) bool { return r == '\n' || r == '\r' }) {
		line, _, _ = strings.Cut(line, "#")
		key, value, _ := strings.Cut(line, ":")
		value = strings.TrimSpace(value)
		switch key = strings.ToLower(strings.TrimSpace(key)); key {
		case "user-agent":
			if ruled {
				inOurs, inEveryones, ruled = false, false, false
			}
			if strings.HasPrefix(value, "*") {
				inEveryones = true
			} else if strings.EqualFold(productToken(value), robotName) {
				inOurs, named = true, true
			}
		case "allow", "disallow":
			ruled = true
			if value == "" {
				continue // "Disallow:" keeps nothing back
			}
			rule := robotsRule{allow: key == "allow", pattern: normalized(value)}
			if inOurs {
				ours = append(ours, rule)
			}
			if inEveryones {
				everyones = append(everyones, rule)
			}
		}
	}
	rules := everyones
	if named {
		rules = ours
	}
	path = literal.Replace(normalized(path))
	allowed, longest := true, 0
	for _, r := range rules {
		if n := len(r.pattern); robotsMatch(r.pattern, path) && (n > longest || (n == longest && r.allow)) {
			allowed, longest = r.allow, n
		}
	}
	return allowed
}

// normalized is a rule's or a page's path with each character written the one way that RFC 9309 compares: a letter, a digit
// and any of -._~ as itself, a byte outside ASCII as its escape, and any other as path has it, its escape in upper case.
func normalized(path string) string {
	var out strings.Builder
	for i := 0; i < len(path); i++ {
		c, escaped := path[i], false
		if c == '%' && i+2 < len(path) {
			if b, err := hex.DecodeString(path[i+1 : i+3]); err == nil {
				c, escaped, i = b[0], true, i+2
			}
		}
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', strings.IndexByte("-._~", c) >= 0, !escaped && c < 0x80:
			out.WriteByte(c)
		default:
			fmt.Fprintf(&out, "%%%02X", c)
		}
	}
	return out.String()
}

// literal escapes the two characters that mean something else in a rule.
var literal = strings.NewReplacer("*", "%2A", "$", "%24")

// productToken is a robot's name without its version, which some files give too.
func productToken(value string) string {
	end := strings.IndexFunc(value, func(r rune) bool {
		return r != '-' && r != '_' && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
	})
	if end < 0 {
		return value
	}
	return value[:end]
}

// robotsMatch reports whether path starts with pattern, in which * stands for any characters and a $ at the end for the
// path's end.
func robotsMatch(pattern, path string) bool {
	pattern, toEnd := strings.CutSuffix(pattern, "$")
	parts := strings.Split(strings.ReplaceAll(pattern, "$", "%24"), "*")
	rest, ok := strings.CutPrefix(path, parts[0])
	if !ok {
		return false
	}
	if len(parts) == 1 {
		return !toEnd || rest == ""
	}
	last := parts[len(parts)-1]
	for _, part := range parts[1 : len(parts)-1] {
		if _, rest, ok = strings.Cut(rest, part); !ok {
			return false
		}
	}
	if toEnd {
		return strings.HasSuffix(rest, last)
	}
	return strings.Contains(rest, last)
}
