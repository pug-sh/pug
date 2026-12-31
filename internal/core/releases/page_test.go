package releases

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestPageFiles(t *testing.T) {
	page := &url.URL{Scheme: "https", Host: "www.example.com", Path: "/en/"}
	for _, tt := range []struct {
		name, body string
		want       []string
		styles     []string // those of them that are no scripts
	}{
		{
			name: "the site's own scripts, stylesheets and preloads, each once",
			body: `<!doctype html><link rel="stylesheet" href="/assets/index-B1.css"><link rel="icon" href="/icon.svg">
<link rel="modulepreload" href="https://static.example.com/vendor-C2.js"><script src="app-A0.js?v=3"></script>
<script src="/assets/index-A1.js"></script><SCRIPT SRC="/assets/index-A1.js#top"></SCRIPT><script>inline()</script>
<link rel="preload" as="script" href="/assets/lazy-D4.js"><link rel="preload" as="font" href="/assets/sans.woff2">
<script src="https://tags.example.net/t.js?id=7"></script><script src="/cdn-cgi/scripts/email.js"></script>`,
			want: []string{
				"https://static.example.com/vendor-C2.js",
				"https://www.example.com/assets/index-A1.js",
				"https://www.example.com/assets/index-B1.css",
				"https://www.example.com/assets/lazy-D4.js",
				"https://www.example.com/en/app-A0.js?v=3",
			},
			styles: []string{"https://www.example.com/assets/index-B1.css"},
		},
		{
			name: "scripts and stylesheets by what loads them, whatever they are called",
			body: `<link rel="stylesheet" href="/bundle?v=1"><link rel="preload" as="style" href="/late"><link rel="preload stylesheet" as="script" href="/odd.js">
<link rel="preload" as="script" href="/theme.css"><script src="/app"></script>`,
			want: []string{
				"https://www.example.com/app", "https://www.example.com/bundle?v=1", "https://www.example.com/late",
				"https://www.example.com/odd.js", "https://www.example.com/theme.css",
			},
			styles: []string{"https://www.example.com/bundle?v=1", "https://www.example.com/late", "https://www.example.com/odd.js"},
		},
		{
			name: "from the page's base",
			body: `<base href="/static/"><script src="a.js"></script><base href="/other/"><script src="b.js"></script>`,
			want: []string{"https://www.example.com/static/a.js", "https://www.example.com/static/b.js"},
		},
		{
			name: "nothing that isn't a file on the web, or is only written about",
			body: `<script src="data:text/javascript,1"></script><script src=""></script><script src="https://%zz/"></script>
<!-- <script src="/old.js"></script> --><script>const s = '<script src="/quoted.js">'</script><link href="/no-rel.css">`,
		},
		{name: "what a page cut short names", body: `<script src="/a.js"></script><script src="/b`, want: []string{"https://www.example.com/a.js"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files, scripts := pageFiles(page, []byte(tt.body))
			if !slices.Equal(files, tt.want) {
				t.Errorf("files = %q, want %q", files, tt.want)
			}
			if want := slices.DeleteFunc(slices.Clone(tt.want), func(file string) bool { return slices.Contains(tt.styles, file) }); !slices.Equal(scripts, want) {
				t.Errorf("scripts = %q, want %q", scripts, want)
			}
		})
	}
}

func TestPageFilesLimit(t *testing.T) {
	var body strings.Builder
	for i := range maxFiles + 1 {
		fmt.Fprintf(&body, `<script src="/s%04d.js"></script>`, i)
	}
	got, _ := pageFiles(&url.URL{Scheme: "https", Host: "example.com", Path: "/"}, []byte(body.String()))
	if len(got) != maxFiles || !slices.Contains(got, "https://example.com/s0000.js") {
		t.Errorf("%d files, want the first %d", len(got), maxFiles)
	}
}

func TestFileDigests(t *testing.T) {
	www := fileDigests([]string{"https://static.example.com/a.js", "https://www.example.com/a.js", "https://www.example.com/b.js"})
	bare := fileDigests([]string{"https://example.com/a.js", "https://example.com/b.js", "https://static.example.com/a.js"})
	if !slices.Equal(www, bare) || len(www) != 3 {
		t.Errorf("a site's files are %q at its www. name and %q at the other, want the same three", www, bare)
	}
}

func TestSameSite(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"www.example.com", "static.example.com", true},
		{"example.com", "EXAMPLE.com", true},
		{"one.example.co.uk", "two.example.co.uk", true},
		{"example.co.uk", "sample.co.uk", false},
		{"example.com", "example.net", false},
		{"localhost", "localhost", false},
		{"shop.internal", "shop.internal", false},
		{"192.0.2.1", "192.0.2.1", false},
	} {
		if got := sameSite(tt.a, tt.b); got != tt.want {
			t.Errorf("sameSite(%q, %q) = %t, want %t", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestOnPublicWeb(t *testing.T) {
	for host, want := range map[string]bool{
		"shop.example.com":      true,
		"SHOP.example.co.uk":    true,
		"shop.example.com.":     true, // as a DNS name may end
		"xn--mnchen-3ya.de":     true,
		"":                      false,
		"localhost":             false,
		"shop.internal":         false,
		"shop.internal.":        false,
		"com":                   false,
		"192.0.2.1":             false,
		"::1":                   false,
		"shop.example.com:8443": false,
		"ana@example.com":       false,
		"a b.example.com":       false,
		"shop\x00.example.com":  false,
	} {
		if got := OnPublicWeb(host); got != want {
			t.Errorf("OnPublicWeb(%q) = %t, want %t", host, got, want)
		}
	}
}

func TestDigest(t *testing.T) {
	a, b := digest("/a.js", "/b.js"), digest("/a.js", "/c.js")
	if len(a) != 16 || a == b || a != digest("/a.js", "/b.js") {
		t.Errorf("digests %q and %q, want 16 digits that differ by name and repeat", a, b)
	}
	if digest("/a", "b") == digest("/ab") {
		t.Error("two names and one that joins them have one digest")
	}
}
