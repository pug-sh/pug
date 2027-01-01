package releases

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pug-sh/pug/internal/crawler"
	"github.com/pug-sh/pug/internal/httpx"
)

// web is every site a test's client can reach. It answers by URL, 404 for one it doesn't know, and keeps what it was asked.
type web struct {
	t     *testing.T
	mu    sync.Mutex
	sites map[string]reply
	asked []string
	onAsk func()
}

// reply is one answer: a status, 200 when zero, or no answer at all.
type reply struct {
	status  int
	header  map[string]string
	body    string
	offline bool
	takes   time.Duration
}

func newWeb(t *testing.T, sites map[string]reply) (*web, *siteClient) {
	w := &web{t: t, sites: sites}
	return w, newSiteClient(&http.Client{Transport: w})
}

func (w *web) RoundTrip(r *http.Request) (*http.Response, error) {
	if got := r.Header.Get("User-Agent"); got != httpx.UserAgent {
		w.t.Errorf("asked for %s as %q, want %q", r.URL, got, httpx.UserAgent)
	}
	w.mu.Lock()
	w.asked = append(w.asked, r.URL.String())
	if w.onAsk != nil {
		w.onAsk()
	}
	a, ok := w.sites[r.URL.String()]
	w.mu.Unlock()
	if !ok {
		a = reply{status: http.StatusNotFound}
	}
	if a.takes > 0 {
		select {
		case <-time.After(a.takes):
		case <-r.Context().Done():
		}
	}
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	if a.offline {
		return nil, errors.New("connection refused")
	}
	resp := &http.Response{
		StatusCode: a.status, Header: http.Header{"Content-Type": {"text/html; charset=utf-8"}},
		Body: io.NopCloser(strings.NewReader(a.body)), Request: r,
	}
	if a.status == 0 {
		resp.StatusCode = http.StatusOK
	}
	for k, v := range a.header {
		resp.Header.Set(k, v)
	}
	return resp, nil
}

func to(location string) reply {
	return reply{status: http.StatusMovedPermanently, header: map[string]string{"Location": location}}
}

const (
	home       = "https://example.com/"
	homeRobots = "https://example.com/robots.txt"
	turnedAway = "User-agent: PugBot\nDisallow: /"
	ownFiles   = `<script src="/a1.js"></script><link rel="stylesheet" href="/a1.css">`
)

func TestReadSite(t *testing.T) {
	both := []string{homeRobots, home}
	for _, tt := range []struct {
		name  string
		sites map[string]reply
		want  outcome
		files []string
		asked []string
	}{
		{"a page", map[string]reply{home: {body: ownFiles}}, outcomeRead,
			[]string{"https://example.com/a1.css", "https://example.com/a1.js"}, both},
		{"robots.txt turns PugBot away", map[string]reply{homeRobots: {body: turnedAway}, home: {body: ownFiles}}, outcomeTurnedAway, nil, both[:1]},
		{"robots.txt breaks", map[string]reply{homeRobots: {status: 503}, home: {body: ownFiles}}, outcomeUnreachable, nil, both[:1]},
		{"too many requests for robots.txt", map[string]reply{homeRobots: {status: 429}, home: {body: ownFiles}}, outcomeTurnedAway, nil, both[:1]},
		{"nothing answers", map[string]reply{homeRobots: {offline: true}}, outcomeUnreachable, nil, both[:1]},
		{"the page doesn't answer", map[string]reply{home: {offline: true}}, outcomeUnreachable, nil, both},
		{"a sign-in the browser asks for", map[string]reply{home: {status: 401}}, outcomeTurnedAway, nil, both},
		{"forbidden", map[string]reply{home: {status: 403, body: ownFiles}}, outcomeTurnedAway, nil, both},
		{"too many requests", map[string]reply{home: {status: 429}}, outcomeTurnedAway, nil, both},
		{"a challenge", map[string]reply{home: {status: 503, header: map[string]string{"Cf-Mitigated": "challenge"}}}, outcomeTurnedAway, nil, both},
		{"a challenge for robots.txt", map[string]reply{homeRobots: {status: 403, header: map[string]string{"Cf-Mitigated": "challenge"}}, home: {body: ownFiles}},
			outcomeTurnedAway, nil, both[:1]},
		{"an error", map[string]reply{home: {status: 500, body: ownFiles}}, outcomeUnreachable, nil, both},
		{"no page", map[string]reply{home: {header: map[string]string{"Content-Type": "application/json"}, body: "{}"}}, outcomeUnreachable, nil, both},
		{"a page of nobody's files", map[string]reply{home: {body: `<script src="https://tags.example.net/t.js"></script>`}}, outcomeNoFiles, nil, both},
		{"moved within the site", map[string]reply{home: to("https://www.example.com/en/"), "https://www.example.com/en/": {body: ownFiles}},
			outcomeRead, []string{"https://www.example.com/a1.css", "https://www.example.com/a1.js"},
			[]string{homeRobots, home, "https://www.example.com/robots.txt", "https://www.example.com/en/"}},
		{"moved to a host that turns PugBot away", map[string]reply{home: to("https://www.example.com/"), "https://www.example.com/robots.txt": {body: turnedAway}},
			outcomeTurnedAway, nil, []string{homeRobots, home, "https://www.example.com/robots.txt"}},
		{"moved on the same host", map[string]reply{home: to("/en/"), "https://example.com/en/": {body: ownFiles}},
			outcomeRead, []string{"https://example.com/a1.css", "https://example.com/a1.js"}, append(slices.Clone(both), "https://example.com/en/")},
		{"moved to another site", map[string]reply{home: to("https://login.example.net/"), "https://login.example.net/": {body: ownFiles}}, outcomeUnreachable, nil, both},
		{"moved off https", map[string]reply{home: to("http://example.com/en/"), "http://example.com/en/": {body: ownFiles}}, outcomeUnreachable, nil, both},
		{"moved in circles", map[string]reply{home: to(home)}, outcomeUnreachable, nil, []string{homeRobots, home, home, home, home, home, home}},
		{"robots.txt moved within the site", map[string]reply{homeRobots: to("https://www.example.com/robots.txt"), "https://www.example.com/robots.txt": {body: turnedAway}, home: {body: ownFiles}},
			outcomeTurnedAway, nil, []string{homeRobots, "https://www.example.com/robots.txt"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w, c := newWeb(t, tt.sites)
			page, got := c.read(t.Context(), "example.com")
			if got != tt.want || !slices.Equal(page.files, tt.files) {
				t.Errorf("read = %q with files %q, want %q with %q", got, page.files, tt.want, tt.files)
			}
			if !slices.Equal(w.asked, tt.asked) {
				t.Errorf("asked for %q, want %q", w.asked, tt.asked)
			}
		})
	}
}

func TestFindKeys(t *testing.T) {
	many, kept := make(map[string]reply), make(map[string]reply)
	var names, hosts strings.Builder
	for i := range maxLookScripts + 1 {
		src := fmt.Sprintf("/s%02d.js", i)
		fmt.Fprintf(&names, `<script src="%s"></script>`, src)
		many["https://example.com"+src] = reply{body: "nothing here"}
		host := fmt.Sprintf("https://s%02d.example.com", i)
		fmt.Fprintf(&hosts, `<script src="%s/a.js"></script>`, host)
		kept[host+"/robots.txt"] = reply{status: http.StatusServiceUnavailable}
	}
	many[home], kept[home] = reply{body: names.String()}, reply{body: hosts.String()}
	many[fmt.Sprintf("https://example.com/s%02d.js", maxLookScripts)] = reply{body: "pub_2f9k"}
	two := `<link rel="stylesheet" href="/a.css"><script src="/a.js"></script><script src="/b.js"></script><script src="https://cdn.example.net/c.js"></script>`
	hostsAB := `<script src="https://a.example.com/a.js"></script><script src="https://b.example.com/b.js"></script>`
	onB := reply{body: "pub_2f9k"}
	challenge := reply{status: http.StatusForbidden, header: map[string]string{"Cf-Mitigated": "challenge"}}
	var styles strings.Builder
	for i := range maxLookScripts {
		fmt.Fprintf(&styles, `<link rel="stylesheet" href="/css%02d?v=1">`, i)
	}
	one := map[string][]publicKey{"p1": {{"old", "pub_old"}, {"k1", "pub_2f9k"}}}
	both := map[string][]publicKey{"p1": {{"k1", "pub_2f9k"}}, "p2": {{"k2", "pub_7c1d"}}}

	for _, tt := range []struct {
		name  string
		sites map[string]reply
		keys  map[string][]publicKey
		want  map[string]string // the key found, by project
		asked int               // past the page and its host's robots.txt
	}{
		{"in the page", map[string]reply{home: {body: `<script src="/a.js"></script><script>init("pub_2f9k")</script>`}}, one, map[string]string{"p1": "k1"}, 0},
		{"in its second script", map[string]reply{home: {body: two}, "https://example.com/b.js": {body: `x("pub_2f9k")`}}, one, map[string]string{"p1": "k1"}, 2},
		{"in another site's script", map[string]reply{home: {body: two}, "https://cdn.example.net/c.js": {body: `x("pub_2f9k")`}}, one, nil, 2},
		{"past the scripts pug looks at", many, one, nil, maxLookScripts},
		{"on hosts whose robots.txt breaks", kept, one, nil, maxLookScripts},
		{"past the first 1 MB of a script", map[string]reply{home: {body: two}, "https://example.com/a.js": {body: strings.Repeat(" ", maxBody) + "pub_2f9k"}}, one, nil, 2},
		{"in a script robots.txt keeps", map[string]reply{homeRobots: {body: "User-agent: *\nDisallow: /b.js"}, home: {body: two}, "https://example.com/b.js": {body: "pub_2f9k"}}, one, nil, 1},
		{"past a script that says too many requests", map[string]reply{home: {body: two}, "https://example.com/a.js": {status: 429}, "https://example.com/b.js": {body: "pub_2f9k"}}, one, nil, 1},
		{"past a script that answers with a challenge", map[string]reply{home: {body: two}, "https://example.com/a.js": challenge, "https://example.com/b.js": {body: "pub_2f9k"}}, one, nil, 1},
		{"past a host whose robots.txt says too many requests", map[string]reply{home: {body: hostsAB}, "https://a.example.com/robots.txt": {status: 429}, "https://b.example.com/b.js": onB}, one, nil, 1},
		{"past a host whose robots.txt answers with a challenge", map[string]reply{home: {body: hostsAB}, "https://a.example.com/robots.txt": challenge, "https://b.example.com/b.js": onB}, one, nil, 1},
		{"past a host whose robots.txt keeps its scripts", map[string]reply{home: {body: hostsAB}, "https://a.example.com/robots.txt": {body: turnedAway}, "https://b.example.com/b.js": onB}, one, map[string]string{"p1": "k1"}, 3},
		{"past style sheets that aren't called .css", map[string]reply{home: {body: styles.String() + `<script src="/z.js"></script>`}, "https://example.com/z.js": {body: "pub_2f9k"}}, one, map[string]string{"p1": "k1"}, 1},
		{"another project's", map[string]reply{home: {body: `<script src="/a.js"></script>pub_other`}}, one, nil, 1},
		{"two projects', in the page and in a script", map[string]reply{home: {body: two + "pub_7c1d"}, "https://example.com/a.js": {body: "pub_2f9k"}}, both, map[string]string{"p1": "k1", "p2": "k2"}, 1},
		{"nobody's to look for", map[string]reply{home: {body: two}}, nil, nil, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w, c := newWeb(t, tt.sites)
			page, _ := c.read(t.Context(), "example.com")
			before := len(w.asked)
			if got := c.findKeys(t.Context(), page, tt.keys); !maps.Equal(got, tt.want) {
				t.Errorf("findKeys = %q, want %q", got, tt.want)
			}
			if got := len(w.asked) - before; got != tt.asked {
				t.Errorf("asked for %d more, want %d: %q", got, tt.asked, w.asked[before:])
			}
		})
	}
}

// A site that is slow with every answer would hold one of a pass's few places for as long as it likes. The client of this test
// has no limit for a single request.
func TestVisitTakesAMinute(t *testing.T) {
	keys := map[string][]publicKey{"p1": {{"k1", "pub_2f9k"}}, "p2": {{"k2", "pub_7c1d"}}}
	slow := map[string]reply{home: {body: `<script src="/a.js"></script><script src="/b.js"></script>`},
		"https://example.com/a.js": {body: "pub_2f9k", takes: 40 * time.Second}, "https://example.com/b.js": {body: "pub_7c1d", takes: 40 * time.Second}}
	for _, tt := range []struct {
		name  string
		sites map[string]reply
		want  outcome
		found []string
	}{
		{"the page never comes", map[string]reply{home: {body: ownFiles + "pub_2f9k", takes: time.Hour}}, outcomeUnreachable, nil},
		{"its scripts are slow", slow, outcomeRead, []string{"p1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, c := newWeb(t, tt.sites)
				start := time.Now()
				_, got, found := c.visit(t.Context(), "example.com", keys)
				if took := time.Since(start); took != time.Minute {
					t.Errorf("the visit took %s, want a minute", took)
				}
				if ids := slices.Sorted(maps.Keys(found)); got != tt.want || !slices.Equal(ids, tt.found) {
					t.Errorf("visit = %q with the keys of %q, want %q with those of %q", got, ids, tt.want, tt.found)
				}
			})
		})
	}
}

// The hosts come from events, so anyone with a public key picks them.
func TestGuarded(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	connected := make(chan struct{}, 1)
	go func() {
		// The client can't fail its handshake before this closes the connection, so it has been counted by then.
		if c, err := l.Accept(); err == nil {
			connected <- struct{}{}
			_ = c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	_, got := newSiteClient(guardedClient()).read(t.Context(), net.JoinHostPort("localhost", port))
	if got != outcomeUnreachable || len(connected) > 0 {
		t.Errorf("read of this machine = %q after %d connections, want %q after none", got, len(connected), outcomeUnreachable)
	}
}

// A customer's server reports the crawlers it knows (docs/architecture/ingestion.md), so PugBot must not be one of them.
func TestPugBotIsNoCrawler(t *testing.T) {
	if a, ok := crawler.Match(httpx.UserAgent); ok {
		t.Errorf("%q is counted as the crawler %q", httpx.UserAgent, a.Name)
	}
}
