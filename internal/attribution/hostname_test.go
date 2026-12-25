package attribution

import (
	"strings"
	"testing"
)

func TestValidHostname(t *testing.T) {
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"example.com", true},
		{"shop.example.co.uk", true},
		{"xn--bcher-kva.example", true},
		{"localhost", true},
		{"example.com.", true},
		{"example.com:8080", true},
		{"", false},
		{"example.com:", false},
		{"example.com:123456", false},
		{"-example.com", false},
		{"example..com", false},
		{"ada lovelace", false},
		{strings.Repeat("a", 64) + ".com", false},
		// 253 characters is the longest name, 254 one too many.
		{strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("a", 61), true},
		{strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("a", 62), false},
		{strings.Repeat(strings.Repeat("a", 63)+".", 4) + "com", false},
	} {
		if got := ValidHostname(tc.value); got != tc.valid {
			t.Errorf("ValidHostname(%q) = %v, want %v", tc.value, got, tc.valid)
		}
	}
}

func TestBareHost(t *testing.T) {
	for host, want := range map[string]string{
		"example.com":      "example.com",
		"WWW.Example.com.": "example.com",
		"www.www.shop.com": "www.shop.com",
		"wwwshop.com":      "wwwshop.com",
		"":                 "",
	} {
		if got := BareHost(host); got != want {
			t.Errorf("BareHost(%q) = %q, want %q", host, got, want)
		}
	}
}
