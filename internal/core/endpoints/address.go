package endpoints

import (
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"

	"github.com/pug-sh/pug/internal/domainname"
)

const maxPathBytes = 100

// plainPath is a path of the characters that a URL never encodes.
var plainPath = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+$`)

// parseURL reads an address that somebody typed or pasted, with or without https://, and returns its host as a browser names
// it, without the port.
func parseURL(raw string) (_ *url.URL, host string, err error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || strings.ContainsAny(raw, "?#") {
		return nil, "", ErrAddress
	}
	host, _, _ = strings.Cut(u.Host, ":")
	// As a browser names a host such as bücher.example. Its rules for ASCII are stricter than those of browsers.
	if strings.ContainsFunc(host, func(r rune) bool { return r >= utf8.RuneSelf }) {
		if host, err = idna.Lookup.ToASCII(host); err != nil {
			return nil, "", ErrAddress
		}
	}
	if host, err = domainname.Normalize(host); err != nil {
		return nil, "", ErrAddress
	}
	return u, host, nil
}

// ParseAddress returns an address that somebody typed or pasted as host and path: www.example.com/data. It returns
// ErrAddress for one without a path, since a proxy at / would answer in place of the whole site.
func ParseAddress(raw string) (string, error) {
	u, host, err := parseURL(raw)
	if err != nil {
		return "", err
	}
	if _, digits, hasPort := strings.Cut(u.Host, ":"); hasPort {
		port, err := strconv.ParseUint(digits, 10, 16)
		if err != nil || port == 0 {
			return "", ErrAddress
		}
		if port != 443 {
			host += ":" + strconv.FormatUint(port, 10) // without the zeros that it may start with
		}
	}
	at := strings.TrimSuffix(u.EscapedPath(), "/")
	if len(at) > maxPathBytes || !plainPath.MatchString(at) || path.Clean(at) != at {
		return "", ErrAddress
	}
	return host + at, nil
}

// Match returns which of a project's proxies runs at the address that it sent itself. A site often answers with and without
// www., so that difference counts only between two that are both there. One that doesn't say where it runs is the project's
// only one, or nobody can tell.
func Match(proxies []string, at string) (string, bool) {
	if at == "" {
		if len(proxies) == 1 {
			return proxies[0], true
		}
		return "", false
	}
	at, err := ParseAddress(at)
	if err != nil {
		return "", false
	}
	if slices.Contains(proxies, at) {
		return at, true
	}
	other, had := strings.CutPrefix(at, "www.")
	if !had {
		other = "www." + at
	}
	if slices.Contains(proxies, other) {
		return other, true
	}
	return "", false
}
