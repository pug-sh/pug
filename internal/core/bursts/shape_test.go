package bursts

import (
	"strings"
	"testing"
)

func TestSetupFieldShapes(t *testing.T) {
	for _, tc := range []struct {
		field string
		check func(string) *string
		value string
		want  string // "" for a field left out
	}{
		{"browser", storedName, "", ""},
		{"browser", storedName, "Firefox", "Firefox"},
		{"browser", storedName, "Chrome Mobile WebView", "Chrome Mobile WebView"},
		{"browser", storedName, "Samsung Internet", "Samsung Internet"},
		{"os", storedName, "Mac OS X", "Mac OS X"},
		{"os", storedName, "Fire\x00fox", "Firefox"},
		{"browser", storedName, strings.Repeat("a", 40), strings.Repeat("a", 40)},
		{"browser", storedName, strings.Repeat("a", 41), ""},
		{"browser", storedName, "ada@example.com", ""},
		{"browser", storedName, "Ada Lovelace's phone", ""},
		{"version", storedVersion, "", ""},
		{"version", storedVersion, "17.4.1", "17.4.1"},
		{"version", storedVersion, "140.0.7339.80", "140.0.7339.80"},
		{"version", storedVersion, "10_15_7", "10_15_7"},
		{"version", storedVersion, "1.0-beta", "1.0-beta"},
		{"version", storedVersion, strings.Repeat("1", 32), strings.Repeat("1", 32)},
		{"version", storedVersion, strings.Repeat("1", 33), ""},
		{"version", storedVersion, "17 4", ""},
		{"screen", storedScreen, "1920x1080", "1920x1080"},
		{"screen", storedScreen, "", ""},
		{"screen", storedScreen, "1920 x 1080", ""},
		{"screen", storedScreen, "1920x", ""},
		{"screen", storedScreen, "123456x1", ""},
		{"time zone", storedTimeZone, "America/Argentina/Buenos_Aires", "America/Argentina/Buenos_Aires"},
		{"time zone", storedTimeZone, "Europe/Berlin", "Europe/Berlin"},
		{"time zone", storedTimeZone, "UTC", "UTC"},
		{"time zone", storedTimeZone, "", ""},
		{"time zone", storedTimeZone, "Local", ""},
		{"time zone", storedTimeZone, "Mars/Olympus_Mons", ""},
		{"time zone", storedTimeZone, "ada@example.com", ""},
		{"hostname", storedHostname, "example.com", "example.com"},
		{"hostname", storedHostname, "shop.example.co.uk", "shop.example.co.uk"},
		{"hostname", storedHostname, "xn--bcher-kva.example", "xn--bcher-kva.example"},
		{"hostname", storedHostname, "localhost", "localhost"},
		{"hostname", storedHostname, "example.com.", "example.com."},
		{"hostname", storedHostname, "example.com:8080", "example.com:8080"},
		{"hostname", storedHostname, "", ""},
		{"hostname", storedHostname, "example.com:", ""},
		{"hostname", storedHostname, "example.com:123456", ""},
		{"hostname", storedHostname, "-example.com", ""},
		{"hostname", storedHostname, "example..com", ""},
		{"hostname", storedHostname, "ada lovelace", ""},
		{"hostname", storedHostname, strings.Repeat("a", 64) + ".com", ""},
		{"hostname", storedHostname, strings.Repeat(strings.Repeat("a", 63)+".", 4) + "com", ""},
	} {
		got := ""
		if p := tc.check(tc.value); p != nil {
			got = *p
			if got == "" {
				t.Errorf("%s %q: kept as an empty string, want it left out", tc.field, tc.value)
			}
		}
		if got != tc.want {
			t.Errorf("%s %q = %q, want %q", tc.field, tc.value, got, tc.want)
		}
	}
}
