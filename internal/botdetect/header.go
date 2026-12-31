package botdetect

import (
	"net/http"
	"strconv"
)

// HeaderASN carries the client's network: a Cloudflare Transform Rule sets it to
// ip.src.asnum, since a custom rule can't write cf- or x-cf- headers. Without the
// rule it is whatever the client sent.
const HeaderASN = "X-Pug-ASN"

// Cloudflare's own two marks of a bot.
const (
	HeaderBotScore    = "CF-Bot-Score"
	HeaderVerifiedBot = "CF-Verified-Bot"
)

// Describe makes h say that the client is in network asn, or nothing about its network when asn is "", and takes out what
// Cloudflare thought of whoever sent the request.
func Describe(h http.Header, asn string) {
	h.Del(HeaderBotScore)
	h.Del(HeaderVerifiedBot)
	h.Del(HeaderASN)
	if asn != "" {
		h.Set(HeaderASN, asn)
	}
}

// ASNFromHeader reads HeaderASN. ok is false when the header is absent, and err is
// a value that isn't an ASN.
func ASNFromHeader(h http.Header) (asn uint64, ok bool, err error) {
	raw := h.Get(HeaderASN)
	if raw == "" {
		return 0, false, nil
	}
	asn, err = strconv.ParseUint(raw, 10, 32)
	if err != nil {
		return 0, false, err
	}
	return asn, true, nil
}
