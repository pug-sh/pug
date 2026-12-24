package releases

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/pug-sh/pug/internal/httpx"
)

const (
	// userAgent names PugBot to the sites it reads, and the page that says what it does and how to turn it away.
	userAgent = robotName + "/1.0 (+https://docs.pug.sh/reference/pugbot)"
	// requestTimeout bounds one request, its body included.
	requestTimeout = 10 * time.Second
	// maxBody is how much of an answer is read. What is past it doesn't count.
	maxBody = 1 << 20
	// maxRedirects is how many times a page may move, within its site.
	maxRedirects = 5
	// maxLookScripts is how many of a page's scripts a look for the project's key asks for.
	maxLookScripts = 20
)

// outcome is what came of asking a site for its front page, as the pass's log names it.
type outcome string

const (
	outcomeRead        outcome = "read"
	outcomeTurnedAway  outcome = "turned_away" // by robots.txt, or by the site's answer
	outcomeUnreachable outcome = "unreachable" // no answer, an error, no page, or one that is another site's
	outcomeNoFiles     outcome = "no_files"    // a page that names none of the site's own files
)

// siteClient asks sites for pages as PugBot, over https only.
type siteClient struct{ http *http.Client }

// newSiteClient asks through c, but follows no redirect by itself: each host a page moves to has a robots.txt of its own.
func newSiteClient(c *http.Client) *siteClient {
	own := *c
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &siteClient{http: &own}
}

// guardedClient refuses private addresses, since a site's name comes from events, which anyone can send.
func guardedClient() *http.Client { return httpx.NewGuardedClient(requestTimeout, false) }

// sitePage is a site's front page: where it is, what it says, and which of the site's own files it names.
type sitePage struct {
	url    *url.URL
	body   []byte
	files  []string
	robots map[string]robotsFile // by host
}

// robotsFile is what a host's robots.txt says, or why none of the host's pages can be asked for.
type robotsFile struct {
	outcome outcome
	rules   []byte
}

// read asks for host's front page, if robots.txt lets it, and follows it within its site. The page comes with every
// outcome that has one.
func (c *siteClient) read(ctx context.Context, host string) (sitePage, outcome) {
	p := sitePage{url: &url.URL{Scheme: "https", Host: host, Path: "/"}, robots: make(map[string]robotsFile)}
	for range maxRedirects + 1 {
		if may := c.mayAsk(ctx, p.robots, p.url); may != outcomeRead {
			return sitePage{}, may
		}
		a, err := c.get(ctx, p.url)
		switch {
		case err != nil:
			return sitePage{}, outcomeUnreachable
		case a.challenged || a.status == http.StatusUnauthorized || a.status == http.StatusForbidden || a.status == http.StatusTooManyRequests:
			return sitePage{}, outcomeTurnedAway
		case a.movedTo != nil && staysOn(p.url, a.movedTo):
			p.url = a.movedTo
			continue
		case a.status != http.StatusOK || !a.html:
			return sitePage{}, outcomeUnreachable
		}
		p.body, p.files = a.body, pageFiles(p.url, a.body)
		if len(p.files) == 0 {
			return p, outcomeNoFiles
		}
		return p, outcomeRead
	}
	return sitePage{}, outcomeUnreachable
}

// hasKey reports whether p holds one of keys, or one of the first maxLookScripts of the site's own scripts it names does.
func (c *siteClient) hasKey(ctx context.Context, p sitePage, keys []string) bool {
	if len(keys) == 0 {
		return false
	}
	holds := func(b []byte) bool {
		return slices.ContainsFunc(keys, func(key string) bool { return bytes.Contains(b, []byte(key)) })
	}
	if holds(p.body) {
		return true
	}
	asked := 0
	for _, file := range p.files {
		u, err := url.Parse(file)
		if err != nil || strings.HasSuffix(u.Path, ".css") {
			continue
		}
		if asked == maxLookScripts {
			return false
		}
		if c.mayAsk(ctx, p.robots, u) != outcomeRead {
			continue
		}
		asked++
		if a, err := c.get(ctx, u); err == nil && a.status == http.StatusOK && holds(a.body) {
			return true
		}
	}
	return false
}

// mayAsk returns outcomeRead when the robots.txt of u's host lets PugBot ask for u, and otherwise why not. It asks each
// host for its robots.txt once, and keeps it in files.
func (c *siteClient) mayAsk(ctx context.Context, files map[string]robotsFile, u *url.URL) outcome {
	f, ok := files[u.Host]
	if !ok {
		f = c.robots(ctx, u.Host)
		files[u.Host] = f
	}
	if f.outcome == outcomeRead && !robotsAllow(f.rules, u.RequestURI()) {
		return outcomeTurnedAway
	}
	return f.outcome
}

// robots asks for a host's robots.txt. A host without one has no rules. One that can't say, since it fails or sends PugBot
// to another site, isn't asked for anything else.
func (c *siteClient) robots(ctx context.Context, host string) robotsFile {
	u := &url.URL{Scheme: "https", Host: host, Path: "/robots.txt"}
	for range maxRedirects + 1 {
		a, err := c.get(ctx, u)
		switch {
		case err != nil:
			return robotsFile{outcome: outcomeUnreachable}
		case a.challenged:
			return robotsFile{outcome: outcomeTurnedAway}
		case a.movedTo != nil && staysOn(u, a.movedTo):
			u = a.movedTo
		case a.status == http.StatusOK:
			return robotsFile{outcome: outcomeRead, rules: a.body}
		case a.status >= 400 && a.status < 500:
			return robotsFile{outcome: outcomeRead}
		default:
			return robotsFile{outcome: outcomeUnreachable}
		}
	}
	return robotsFile{outcome: outcomeUnreachable}
}

// staysOn reports whether a page may move from one address to another: on its own host, or to another of its site.
func staysOn(from, to *url.URL) bool {
	return to.Scheme == "https" && (to.Host == from.Host || sameSite(to.Hostname(), from.Hostname()))
}

// siteAnswer is one answer of a site.
type siteAnswer struct {
	status     int
	challenged bool // Cloudflare's bot protection answered in the site's place
	movedTo    *url.URL
	html       bool
	body       []byte
}

// get asks for u once.
func (c *siteClient) get(ctx context.Context, u *url.URL) (siteAnswer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return siteAnswer{}, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return siteAnswer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return siteAnswer{}, fmt.Errorf("read the body: %w", err)
	}
	a := siteAnswer{status: resp.StatusCode, challenged: resp.Header.Get("Cf-Mitigated") != "", body: body}
	if a.status >= 300 && a.status < 400 {
		// Without a Location, or with one that is no URL, it moves nowhere.
		a.movedTo, _ = resp.Location()
	}
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	a.html = kind == "text/html" || kind == "application/xhtml+xml"
	return a, nil
}
