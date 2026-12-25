package attribution

import (
	"regexp"
	"strings"
)

var (
	// labelShape is one label of a DNS name.
	labelShape = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	// portShape is the port a hostname may end in.
	portShape = regexp.MustCompile(`^[0-9]{1,5}$`)
)

// maxHostnameLen is the longest DNS name, without its trailing dot.
const maxHostnameLen = 253

// ValidHostname reports whether v has a DNS name's shape, with an optional
// trailing dot and port. A pass that stores a hostname or a referrer domain
// a client sent keeps it only when it has this shape.
func ValidHostname(v string) bool {
	if host, port, ok := strings.Cut(v, ":"); ok {
		if !portShape.MatchString(port) {
			return false
		}
		v = host
	}
	v = strings.TrimSuffix(v, ".")
	if v == "" || len(v) > maxHostnameLen {
		return false
	}
	for label := range strings.SplitSeq(v, ".") {
		if !labelShape.MatchString(label) {
			return false
		}
	}
	return true
}

// BareHost lowercases a hostname and drops one leading "www.", as ingest does
// to a referrer domain, and a trailing dot, which ingest keeps on both: a DNS
// name may end in one, so example.com. and example.com are one host.
func BareHost(host string) string {
	return strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(host), "."), "www.")
}
