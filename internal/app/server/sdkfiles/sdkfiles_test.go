package sdkfiles

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const (
	script = "/* é */ pug()"
	replay = "replay()"
)

// cdn answers in place of the CDN and keeps which paths it was asked for.
type cdn struct {
	answer func(path string) (int, io.Reader, error)

	mu    sync.Mutex
	asked []string
}

func (c *cdn) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.asked = append(c.asked, r.URL.String())
	c.mu.Unlock()
	status, body, err := c.answer(r.URL.Path)
	if err = errors.Join(err, r.Context().Err()); err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Cache-Control": {"max-age=14400"}}, Body: io.NopCloser(body), Request: r}, nil
}

func (c *cdn) took() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	asked := c.asked
	c.asked = nil
	slices.Sort(asked)
	return asked
}

// twoFiles is a CDN with one version.
func twoFiles(path string) (int, io.Reader, error) {
	switch path {
	case "/v0.1.16/pug.min.js":
		return http.StatusOK, strings.NewReader(script), nil
	case "/v0.1.16/pug-replay.min.js":
		return http.StatusOK, strings.NewReader(replay), nil
	}
	return http.StatusNotFound, strings.NewReader("<h1>Object not found</h1>"), nil
}

// serve returns the API with the files, in front of a server that answers everything with 418.
func serve(answer func(string) (int, io.Reader, error)) (*cdn, http.Handler) {
	c := &cdn{answer: answer}
	teapot := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, r.Method+" "+r.URL.Path)
	})
	return c, New("https://cdn.example.com", &http.Client{Transport: c}).Wrap(teapot)
}

func ask(h http.Handler, method, target string, header ...string) *http.Response {
	r := httptest.NewRequest(method, "http://api.example.com"+target, nil)
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result()
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFiles(t *testing.T) {
	c, h := serve(twoFiles)
	etags := map[string]string{}
	for _, tc := range []struct {
		target, want string
		fetched      []string
	}{
		{"/v0.1.16/main.js", script, []string{"https://cdn.example.com/v0.1.16/pug.min.js"}},
		{"/v0.1.16/main.js", script, nil},
		{"/v0.1.16/pug.min.js", script, nil},
		{"/v0.1.16/pug.min.js?x=1", script, nil},
		{"/v0.1.16/pug-replay.min.js", replay, []string{"https://cdn.example.com/v0.1.16/pug-replay.min.js"}},
	} {
		resp := ask(h, http.MethodGet, tc.target, "Origin", "https://www.example.com")
		if got := body(t, resp); resp.StatusCode != http.StatusOK || got != tc.want {
			t.Errorf("GET %s = %d %q, want %q", tc.target, resp.StatusCode, got, tc.want)
		}
		for name, want := range map[string]string{
			"Content-Type":                "text/javascript; charset=utf-8",
			"Cache-Control":               "public, max-age=31536000, immutable",
			"Access-Control-Allow-Origin": "*",
			"X-Content-Type-Options":      "nosniff",
			"Content-Length":              strconv.Itoa(len(tc.want)),
		} {
			if got := resp.Header.Get(name); got != want {
				t.Errorf("GET %s: %s = %q, want %q", tc.target, name, got, want)
			}
		}
		if got := c.took(); !slices.Equal(got, tc.fetched) {
			t.Errorf("GET %s fetched %q, want %q", tc.target, got, tc.fetched)
		}
		etags[tc.want] = resp.Header.Get("ETag")
	}
	if etags[script] == "" || etags[script] == etags[replay] {
		t.Errorf("ETags %v, want one for each file", etags)
	}

	if resp := ask(h, http.MethodHead, "/v0.1.16/main.js"); resp.StatusCode != http.StatusOK || body(t, resp) != "" ||
		resp.Header.Get("Content-Length") != strconv.Itoa(len(script)) {
		t.Errorf("HEAD = %d %v, want the headers alone", resp.StatusCode, resp.Header)
	}
	if resp := ask(h, http.MethodGet, "/v0.1.16/main.js", "If-None-Match", etags[script]); resp.StatusCode != http.StatusNotModified {
		t.Errorf("GET of a file that the browser has = %d, want 304", resp.StatusCode)
	}
}

func TestEverythingElseGoesOn(t *testing.T) {
	c, h := serve(twoFiles)
	for _, request := range []string{
		"GET /", "GET /healthz", "GET /readyz", "POST /mcp", "POST /sdk.events.v1.EventsService/BatchCreate", "GET /main.js",
		"POST /v0.1.16/main.js", "OPTIONS /v0.1.16/main.js", "GET /v0.1.16", "GET /v0.1.16/", "GET /v0.1.16/main.js/", "GET /v0.1.16/other.js",
		"GET /v0.1.16/MAIN.js", "GET /0.1.16/main.js", "GET /v0.1/main.js", "GET /v0.1.16-beta/main.js", "GET /v0.1.12345/main.js", "GET /latest/main.js",
		"GET /data/v0.1.16/main.js", "GET /v0.1.16/../main.js", "GET //v0.1.16/main.js", "GET /v0.1.16/main.js%0a", "GET /v0x1.16/main.js",
	} {
		method, target, _ := strings.Cut(request, " ")
		path := strings.ReplaceAll(target, "%0a", "\n")
		if resp := ask(h, method, target); resp.StatusCode != http.StatusTeapot || len(resp.Header) != 0 || body(t, resp) != method+" "+path {
			t.Errorf("%s = %d %v, want the next handler's own answer", request, resp.StatusCode, resp.Header)
		}
	}
	if got := c.took(); got != nil {
		t.Errorf("fetched %q, want nothing", got)
	}
}

// logged returns what the test logs from here on.
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return &logs
}

// Anybody can ask for a version that isn't there, so it is no failure of ours.
func TestMissingFile(t *testing.T) {
	logs := logged(t)
	c, h := serve(twoFiles)
	for range 2 { // nothing remembers it, or a version that is asked for too early would be gone for good
		resp := ask(h, http.MethodGet, "/v0.1.17/main.js")
		if got := body(t, resp); resp.StatusCode != http.StatusNotFound || got != "no such file\n" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("GET = %d %q %v, want a 404 that nobody keeps", resp.StatusCode, got, resp.Header)
		}
		if got := c.took(); len(got) != 1 {
			t.Errorf("fetched %q, want it asked for again", got)
		}
	}
	if logs.Len() > 0 {
		t.Errorf("logged %q, want nothing", logs)
	}
}

func TestCDNFails(t *testing.T) {
	for name, answer := range map[string]func(string) (int, io.Reader, error){
		"no answer":     func(string) (int, io.Reader, error) { return 0, nil, errors.New("connection refused") },
		"an error":      func(string) (int, io.Reader, error) { return 500, strings.NewReader("their words"), nil },
		"another place": func(string) (int, io.Reader, error) { return 204, strings.NewReader(""), nil },
		"a file cut off": func(string) (int, io.Reader, error) {
			return 200, io.MultiReader(strings.NewReader("half"), brokenReader{}), nil
		},
		"a file over 1 MiB": func(string) (int, io.Reader, error) {
			return 200, bytes.NewReader(make([]byte, 1<<20+1)), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := logged(t)
			c, h := serve(answer)
			for range 2 {
				resp := ask(h, http.MethodGet, "/v0.1.16/main.js")
				if got := body(t, resp); resp.StatusCode != http.StatusBadGateway || got != "the file can't be fetched right now\n" || resp.Header.Get("Cache-Control") != "no-store" {
					t.Errorf("GET = %d %q %v, want a 502 that nobody keeps", resp.StatusCode, got, resp.Header)
				}
				if got := c.took(); len(got) != 1 {
					t.Errorf("fetched %q, want it asked for again", got)
				}
			}
			if strings.Count(logs.String(), "fetch a file of the SDK failed") != 2 {
				t.Errorf("logged %q, want each failure", logs.String())
			}
		})
	}
}

type roundTrip func(*http.Request) *http.Response

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

// Customers' sites run these files, so nobody on the way may be able to change them.
func TestRedirectsStayOnHTTPS(t *testing.T) {
	for to, want := range map[string]struct{ code, asked int }{
		"https://files.example.com/pug.js":          {http.StatusOK, 2},
		"http://files.example.com/pug.js":           {http.StatusBadGateway, 1},
		"https://cdn.example.com/v0.1.16/around.js": {http.StatusBadGateway, 10},
	} {
		logged(t)
		asked := 0
		client := &http.Client{Transport: roundTrip(func(r *http.Request) *http.Response {
			asked++
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(script)), Request: r}
			if r.URL.Host == "cdn.example.com" {
				resp.StatusCode = http.StatusFound
				resp.Header.Set("Location", to)
			}
			return resp
		})}
		if code := ask(New("https://cdn.example.com", client).Wrap(http.NotFoundHandler()), http.MethodGet, "/v0.1.16/main.js").StatusCode; code != want.code || asked != want.asked {
			t.Errorf("a redirect to %s = %d after %d requests, want %d after %d", to, code, asked, want.code, want.asked)
		}
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// slow is a CDN with every version, where a file takes a second.
func slow(string) (int, io.Reader, error) {
	time.Sleep(time.Second)
	return http.StatusOK, strings.NewReader(script), nil
}

func TestOneFetchForAll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, h := serve(slow)
		gone, leave := context.WithCancel(t.Context())
		codes := make([]int, 50)
		var wg sync.WaitGroup
		for i := range codes {
			wg.Go(func() {
				ctx := t.Context()
				if i == 0 {
					ctx = gone
				}
				if i > 0 {
					time.Sleep(100 * time.Millisecond) // after the first has begun
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/v0.1.16/main.js", nil))
				codes[i] = w.Code
			})
		}
		time.Sleep(500 * time.Millisecond)
		leave()
		wg.Wait()
		if slices.ContainsFunc(codes, func(code int) bool { return code != http.StatusOK }) {
			t.Errorf("answers %v, want the file for all", codes)
		}
		if got := c.took(); len(got) != 1 {
			t.Errorf("%d fetches, want 1", len(got))
		}
	})
}

func TestFourFetchesAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, h := serve(slow)
		if code := ask(h, http.MethodGet, "/v0.1.16/main.js").StatusCode; code != http.StatusOK {
			t.Fatalf("GET = %d", code)
		}
		c.took()
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Go(func() {
				if code := ask(h, http.MethodGet, fmt.Sprintf("/v9.0.%d/main.js", i)).StatusCode; code != http.StatusOK {
					t.Errorf("fetch %d = %d, want the file", i, code)
				}
			})
		}
		time.Sleep(500 * time.Millisecond)
		start := time.Now()
		resp := ask(h, http.MethodGet, "/v9.0.4/main.js")
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "1" || resp.Header.Get("Cache-Control") != "no-store" || time.Since(start) != 0 {
			t.Errorf("a fifth = %d %v after %v, want a 503 at once", resp.StatusCode, resp.Header, time.Since(start))
		}
		if code := ask(h, http.MethodGet, "/v0.1.16/main.js").StatusCode; code != http.StatusOK || time.Since(start) != 0 {
			t.Errorf("a file in memory = %d after %v, want it at once", code, time.Since(start))
		}
		wg.Wait()
		if code := ask(h, http.MethodGet, "/v9.0.4/main.js").StatusCode; code != http.StatusOK {
			t.Errorf("the fifth, once there is room = %d, want the file", code)
		}
	})
}

func TestForgetsWhatNobodyAsksFor(t *testing.T) {
	c, h := serve(func(string) (int, io.Reader, error) { return http.StatusOK, strings.NewReader(script), nil })
	get := func(patch int) { ask(h, http.MethodGet, fmt.Sprintf("/v1.0.%d/main.js", patch)) }
	for patch := range maxFiles {
		get(patch)
	}
	get(0) // 1 is the oldest now
	c.took()
	get(maxFiles) // in place of 1
	for patch := range maxFiles + 1 {
		if patch != 1 {
			get(patch)
		}
	}
	want := []string{fmt.Sprintf("https://cdn.example.com/v1.0.%d/pug.min.js", maxFiles)}
	if got := c.took(); !slices.Equal(got, want) {
		t.Errorf("fetched %q, want only %q", got, want)
	}
	get(1)
	if got := c.took(); len(got) != 1 {
		t.Errorf("fetched %q, want the forgotten file", got)
	}
}
