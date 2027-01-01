// Package visitor reads who a visitor is from a proxy on the customer's own site, which passes the SDK's calls on to pug
// (docs/architecture/own-domain.md). Anybody can send the header, so whoever reads it first asks whether the project has
// such a proxy.
package visitor

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pug-sh/pug/internal/botdetect"
	"github.com/pug-sh/pug/internal/geo"
)

// Header is written like a URL's query: ip=203.0.113.7&country=DE&city=Berlin&asn=3320&by=cloudflare/1&at=www.example.com/data.
// Only ip is a must. It holds the visitor's address, so it never goes into a log, an error or an answer (geo.PropIP).
const Header = "X-Pug-Visitor"

const (
	maxHeaderBytes = 1024
	maxPlaceRunes  = 100
)

var (
	ErrAbsent  = errors.New("no " + Header + " header")
	ErrInvalid = errors.New("the " + Header + " header is over 1 KiB or has no address")
)

// proxyVersion is a kind of proxy and its version, as cloudflare/1.
var proxyVersion = regexp.MustCompile(`^[a-z0-9-]{1,32}/[0-9]{1,4}$`)

// placeNames are the header's names for a place, those of pug's properties without the $.
var placeNames = map[string]string{
	"continent":  geo.PropContinent,
	"country":    geo.PropCountry,
	"region":     geo.PropRegion,
	"city":       geo.PropCity,
	"postalCode": geo.PropPostalCode,
	"metroCode":  geo.PropMetroCode,
	"latitude":   geo.PropLatitude,
	"longitude":  geo.PropLongitude,
	"timezone":   geo.PropTimezone,
}

// Visitor is what a proxy says of the visitor whose request it passes on.
type Visitor struct {
	IP    string // as geo.ParseClientIP returns it
	ASN   string // the visitor's network, or ""
	Place geo.Location
	Proxy string // as cloudflare/1, or ""
	At    string // the host and path where the proxy runs, or ""
}

// FromHeader reads the first Header in h. It leaves out what it can't use, and returns ErrInvalid when that is the address.
func FromHeader(h http.Header) (Visitor, error) {
	raw := h.Get(Header)
	if raw == "" {
		return Visitor{}, ErrAbsent
	}
	if len(raw) > maxHeaderBytes {
		return Visitor{}, ErrInvalid
	}
	// Not url.ParseQuery, which gives up on every pair with a semicolon.
	values := map[string]string{}
	for pair := range strings.SplitSeq(raw, "&") {
		name, value, _ := strings.Cut(pair, "=")
		if _, twice := values[name]; twice {
			continue
		}
		if value, err := url.QueryUnescape(value); err == nil && isText(value) {
			values[name] = value
		}
	}
	ip, ok := geo.ParseClientIP(values["ip"])
	if !ok {
		return Visitor{}, ErrInvalid
	}
	v := Visitor{IP: ip, Place: geo.Location{}}
	for name, prop := range placeNames {
		if value := values[name]; isPlace(prop, value) {
			v.Place[prop] = value
		}
	}
	if asn, err := strconv.ParseUint(values["asn"], 10, 32); err == nil && asn > 0 {
		v.ASN = values["asn"]
	}
	if IsProxy(values["by"]) {
		v.Proxy = values["by"]
	}
	host, path, _ := strings.Cut(values["at"], "/")
	if v.At = strings.ToLower(host); path != "" {
		v.At += "/" + path
	}
	return v, nil
}

// IsProxy reports whether s is a kind of proxy and its version.
func IsProxy(s string) bool { return proxyVersion.MatchString(s) }

// isText reports whether an event can hold s: one that isn't UTF-8 fails its whole batch.
func isText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

func isPlace(prop, value string) bool {
	switch prop {
	case geo.PropCountry:
		return geo.IsCountryCode(value)
	case geo.PropLatitude:
		return isDegrees(value, 90)
	case geo.PropLongitude:
		return isDegrees(value, 180)
	case geo.PropRegion, geo.PropCity:
		if value == "Unknown" { // Cloudflare's word for it
			return false
		}
	}
	return value != "" && utf8.RuneCountInString(value) <= maxPlaceRunes
}

func isDegrees(value string, most float64) bool {
	degrees, err := strconv.ParseFloat(value, 64)
	return err == nil && degrees >= -most && degrees <= most // false for NaN
}

// Describe makes h say who v is wherever it said who the proxy is, and takes Header out. What v lacks stays empty: the
// proxy's own place or network is no guess at the visitor's.
func (v Visitor) Describe(h http.Header) {
	h.Del(Header)
	geo.Describe(h, v.IP, v.Place)
	botdetect.Describe(h, v.ASN)
}
