package endpoints

import (
	"errors"
	"strings"
	"testing"
)

func TestParseAddress(t *testing.T) {
	long, zeros := strings.Repeat("x", 99), strings.Repeat("0", 400)
	for raw, want := range map[string]string{
		"www.example.com/data":               "www.example.com/data",
		"https://www.example.com/data":       "www.example.com/data",
		"HTTPS://WWW.Example.com/Data/":      "www.example.com/Data",
		" example.com/data\n":                "example.com/data",
		"example.com./data":                  "example.com/data",
		"example.com:443/data":               "example.com/data",
		"https://example.com:8443/data":      "example.com:8443/data",
		"example.com:0443/data":              "example.com/data",
		"example.com:" + zeros + "8443/data": "example.com:8443/data", // or it wouldn't fit into the table
		"example.com/a/b-c_d.e~f":            "example.com/a/b-c_d.e~f",
		"https://Bücher.example/daten":       "xn--bcher-kva.example/daten",
		"qa--shop.example.com/data":          "qa--shop.example.com/data",
		"example.com/" + long:                "example.com/" + long,
		"https://example.com/data.v2/pug/":   "example.com/data.v2/pug",
	} {
		if got, err := ParseAddress(raw); got != want || err != nil {
			t.Errorf("ParseAddress(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		"", " ", "/", "/data", "data", "//example.com/data",
		"example.com", "example.com/", "https://example.com", "https://example.com//", // the whole site
		"http://example.com/data", "ftp://example.com/data", "https:/example.com/data", "https://https://example.com/data",
		"example.com/data?x=1", "example.com/data#top", "me@example.com/data", "me:secret@example.com/data",
		"example.com/../data", "example.com/data/..", "example.com/./data", "example.com//data", "example.com/data//",
		"example.com/da ta", "example.com/d%61ta", "example.com/daté", "example.com/data/*", `example.com\data`, "example.com/da\x00ta",
		"example.com:0/data", "example.com:65536/data", "example.com:/data", "example.com:+1/data", "example.com:port/data",
		"localhost/data", "203.0.113.7/data", "[2001:db8::1]/data", "exa_mple.com/data", "-example.com/data",
		"example.com/x" + long,
	} {
		if got, err := ParseAddress(raw); got != "" || !errors.Is(err, ErrAddress) {
			t.Errorf("ParseAddress(%q) = %q, %v; want ErrAddress", raw, got, err)
		}
	}
}

func TestMatch(t *testing.T) {
	one := []string{"www.example.com/data"}
	bare := []string{"example.com/data"}
	two := []string{"example.com/data", "shop.example.com/data", "www.example.com/data"}
	for _, tc := range []struct {
		name    string
		proxies []string
		at      string
		want    string
	}{
		{"the same", one, "www.example.com/data", "www.example.com/data"},
		{"written another way", one, "WWW.Example.com:443/data/", "www.example.com/data"},
		{"entered with www., seen without", one, "example.com/data", "www.example.com/data"},
		{"entered without www., seen with", bare, "www.example.com/data", "example.com/data"},
		{"both entered, seen with", two, "www.example.com/data", "www.example.com/data"},
		{"both entered, seen without", two, "example.com/data", "example.com/data"},
		{"another path", one, "www.example.com/other", ""},
		{"a path in capitals", one, "www.example.com/Data", ""},
		{"another name", one, "shop.example.com/data", ""},
		{"another port", one, "www.example.com:8443/data", ""},
		{"it doesn't say, and there is one", one, "", "www.example.com/data"},
		{"it doesn't say, and there are more", two, "", ""},
		{"no address", one, "not an address", ""},
		{"none entered", nil, "www.example.com/data", ""},
		{"none entered, and it doesn't say", nil, "", ""},
	} {
		if got, ok := Match(tc.proxies, tc.at); got != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: Match = %q, %t; want %q", tc.name, got, ok, tc.want)
		}
	}
}
