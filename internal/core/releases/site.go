package releases

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/pug-sh/pug/internal/httpx"
)

const (
	// userAgent names PugBot to the sites it reads, and the page that says what it does and how to turn it away.
	userAgent = robotName + "/1.0 (+https://docs.pug.sh/reference/pugbot)"
	// requestTimeout bounds one request, its body included.
	requestTimeout = 10 * time.Second
	// visitFor bounds all that a pass asks one site for. Without it, a site that is slow with every answer could hold one of
	// the pass's few places until the pass ends.
	visitFor = time.Minute
	// maxBody is how much of an answer is read. What is past it doesn't count.
	maxBody = 1 << 20
	// maxRedirects is how many times a page may move, within its site.
	maxRedirects = 5
	// maxLookScripts is how many of a page's scripts a look for a project's keys goes through. One that a robots.txt keeps
	// counts too, since each may sit on a host of its own.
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
	url     *url.URL
	body    []byte
	files   []string
	scripts []string              // those of the files that are scripts
	robots  map[string]robotsFile // by host
}

// robotsFile is what a host's robots.txt says, or why none of the host's pages can be asked for.
type robotsFile struct {
	outcome outcome
	rules   []byte
}

// visit reads host's front page and looks for keys on it, as read and findKeys do, for visitFor at most. A page that takes
// longer is unreachable, and a look that does finds what it had found by then.
func (c *siteClient) visit(ctx context.Context, host string, keys map[string][]publicKey) (sitePage, outcome, map[string]string) {
	ctx, cancel := context.WithTimeout(ctx, visitFor)
	defer cancel()
	p, got := c.read(ctx, host)
	if got != outcomeRead {
		return p, got, nil
	}
	return p, got, c.findKeys(ctx, p, keys)
}

// read asks for host's front page, if robots.txt lets it, and follows it within its site. Only outcomeRead comes with the
// page.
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
		p.body = a.body
		if p.files, p.scripts = pageFiles(p.url, a.body); len(p.files) == 0 {
			return sitePage{}, outcomeNoFiles
		}
		return p, outcomeRead
	}
	return sitePage{}, outcomeUnreachable
}

// findKeys returns the id of a key that p holds for each project that has one there: in the page itself, or in one of the
// first maxLookScripts of the site's own scripts that it names. It stops when a script's host turns PugBot away, but not at a
// script that robots.txt keeps. keys lists what to look for, by project.
func (c *siteClient) findKeys(ctx context.Context, p sitePage, keys map[string][]publicKey) map[string]string {
	found, left := make(map[string]string), maps.Clone(keys)
	search := func(body []byte) {
		for project, all := range left {
			if i := slices.IndexFunc(all, func(k publicKey) bool { return bytes.Contains(body, []byte(k.token)) }); i >= 0 {
				found[project] = all[i].id
				delete(left, project)
			}
		}
	}
	search(p.body)
	for _, script := range p.scripts[:min(len(p.scripts), maxLookScripts)] {
		if len(left) == 0 {
			break
		}
		u, err := url.Parse(script)
		if err != nil {
			continue
		}
		if c.mayAsk(ctx, p.robots, u) != outcomeRead {
			if p.robots[u.Host].outcome == outcomeTurnedAway {
				break
			}
			continue
		}
		a, _ := c.get(ctx, u) // the zero answer when none came
		if a.challenged || a.status == http.StatusTooManyRequests {
			break
		}
		if a.status == http.StatusOK {
			search(a.body)
		}
	}
	return found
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

// robots asks for a host's robots.txt. A host without one has no rules. One that fails, sends PugBot to another site or says
// that it asks too much isn't asked for anything else.
func (c *siteClient) robots(ctx context.Context, host string) robotsFile {
	u := &url.URL{Scheme: "https", Host: host, Path: "/robots.txt"}
	for range maxRedirects + 1 {
		a, err := c.get(ctx, u)
		switch {
		case err != nil:
			return robotsFile{outcome: outcomeUnreachable}
		case a.challenged || a.status == http.StatusTooManyRequests:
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
