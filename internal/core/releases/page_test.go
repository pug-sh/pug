package releases

import (
	"net/url"
	"slices"
	"testing"
)

func TestPageFiles(t *testing.T) {
	page := &url.URL{Scheme: "https", Host: "www.example.com", Path: "/en/"}
	for _, tt := range []struct {
		name, body string
		want       []string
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
			if got := pageFiles(page, []byte(tt.body)); !slices.Equal(got, tt.want) {
				t.Errorf("pageFiles = %q, want %q", got, tt.want)
			}
		})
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
		{"192.0.2.1", "192.0.2.1", false},
	} {
		if got := sameSite(tt.a, tt.b); got != tt.want {
			t.Errorf("sameSite(%q, %q) = %t, want %t", tt.a, tt.b, got, tt.want)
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
