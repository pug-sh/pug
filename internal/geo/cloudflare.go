package geo

import "net/http"

// cloudflareHeaders are Cloudflare's geo headers, by the property each one holds.
// CF-IPCountry is added when IP Geolocation is enabled.
// CF-Region, CF-IPCity, and other location headers require the
// "Add visitor location headers" Managed Transform.
// https://developers.cloudflare.com/rules/transform/managed-transforms/reference/
var cloudflareHeaders = map[string]string{
	PropContinent:  "CF-IPContinent",
	PropCountry:    "CF-IPCountry",
	PropRegion:     "CF-Region",
	PropCity:       "CF-IPCity",
	PropPostalCode: "CF-Postal-Code",
	PropMetroCode:  "CF-Metro-Code",
	PropLatitude:   "CF-IPLatitude",
	PropLongitude:  "CF-IPLongitude",
	PropTimezone:   "CF-Timezone",
}

// CloudflareProvider resolves geo data from Cloudflare proxy headers.
type CloudflareProvider struct{}

func (CloudflareProvider) Locate(h http.Header) Location {
	// The visitor IP is personal data and must never be persisted (DPDP/GDPR).
	// Cloudflare resolves geo from CF-* headers, so the IP is not needed for
	// enrichment here and is deliberately omitted from the Location.
	loc := Location{}
	for prop, header := range cloudflareHeaders {
		v := h.Get(header)
		switch {
		case v == "":
		// Cloudflare returns "XX" when country is unknown and "T1" for Tor exit nodes.
		case prop == PropCountry && (v == "XX" || v == "T1"):
		// Cloudflare returns "Unknown" for region/city when location is indeterminate.
		case (prop == PropRegion || prop == PropCity) && v == "Unknown":
		default:
			loc[prop] = v
		}
	}
	return loc
}

// Describe makes h say that the visitor is at ip and loc, as Cloudflare says it, in every header this package reads.
func Describe(h http.Header, ip string, loc Location) {
	h.Del(HeaderTrueClientIP)
	h.Del(HeaderXForwardedFor)
	h.Set(HeaderCFConnectingIP, ip)
	for prop, header := range cloudflareHeaders {
		h.Del(header)
		if v := loc[prop]; v != "" {
			h.Set(header, v)
		}
	}
}
