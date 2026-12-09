package proxy_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/proxy"
)

const (
	publicKey  = "pub_0123456789abcdef0123"
	privateKey = "prv_0123456789abcdef0123"
)

// seen is what the upstream server received.
type seen struct {
	mu   sync.Mutex
	reqs []*http.Request
	body [][]byte
}

func (s *seen) add(r *http.Request, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, r)
	s.body = append(s.body, body)
}

func (s *seen) only(t *testing.T) (*http.Request, []byte) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.reqs) != 1 {
		t.Fatalf("upstream saw %d requests, want 1", len(s.reqs))
	}
	return s.reqs[0], s.body[0]
}

// start runs answer as the upstream and a proxy in front of it, for a main run, which erases
// nothing.
func start(t *testing.T, answer http.HandlerFunc) (*proxy.Proxy, *httptest.Server, *seen, string) {
	t.Helper()
	return startRun(t, false, answer)
}

// startRun is start for a run that erases, as a release or backfill run does, or doesn't.
func startRun(t *testing.T, erase bool, answer http.HandlerFunc) (*proxy.Proxy, *httptest.Server, *seen, string) {
	t.Helper()
	s := &seen{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("upstream read: %v", err)
		}
		s.add(r, body)
		answer(w, r)
	}))
	t.Cleanup(up.Close)
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	p, err := proxy.New(proxy.Config{
		Upstream: u, SDK: "sdk-go", Version: "0.1.0", ProtoCommit: "432c927e", RunID: "sdkcheck-0123456789abcdef",
		Keys:  capture.Keys{Public: publicKey, Private: privateKey},
		Erase: erase,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	front := httptest.NewServer(p)
	t.Cleanup(front.Close)
	return p, front, s, up.URL
}

func send(t *testing.T, front *httptest.Server, method, path string, header http.Header, body []byte) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, front.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	maps.Copy(req.Header, header)
	resp, err := front.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, got
}

func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func names(h http.Header) []string {
	var ns []string
	for name := range h {
		ns = append(ns, name)
	}
	slices.Sort(ns)
	return ns
}

func TestProxyRecordsExactBytes(t *testing.T) {
	reqBody := gzipBytes(t, []byte{0x0a, 0x03, 'a', 'b', 'c'})
	answer := gzipBytes(t, []byte(`{"code":"invalid_argument","message":"no events"}`))
	p, front, s, upURL := start(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Vary", "Origin")
		w.Header().Set("Connect-Accept-Encoding", "gzip")
		w.Header().Set("Server", "cloudflare")
		w.Header().Set("Set-Cookie", "__cf_bm=x")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(answer)
	})

	resp, got := send(t, front, http.MethodPost, "/sdk.events.v1.EventsService/BatchCreate", http.Header{
		"Content-Type":             {"application/proto"},
		"Content-Encoding":         {"gzip"},
		"Accept-Encoding":          {"gzip"},
		"Connect-Protocol-Version": {"1"},
		"User-Agent":               {"pug-go/0.1.0"},
	}, reqBody)
	if resp.StatusCode != http.StatusBadRequest || !bytes.Equal(got, answer) {
		t.Errorf("client got %d %x, want 400 and upstream's exact bytes", resp.StatusCode, got)
	}
	if _, body := s.only(t); !bytes.Equal(body, reqBody) {
		t.Errorf("upstream got %x, want the client's exact bytes", body)
	}

	stopped := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	c := p.Capture(stopped)
	if c.Format != 1 || c.SDK != "sdk-go" || c.Version != "0.1.0" || c.ProtoCommit != "432c927e" ||
		c.RunID != "sdkcheck-0123456789abcdef" || c.Server.URL != upURL || !c.CapturedAt.Equal(stopped) {
		t.Errorf("capture metadata = %+v", c)
	}
	if len(c.Exchanges) != 1 {
		t.Fatalf("capture has %d exchanges, want 1", len(c.Exchanges))
	}
	e := c.Exchanges[0]
	if e.Request.Method != http.MethodPost || e.Request.Path != "/sdk.events.v1.EventsService/BatchCreate" {
		t.Errorf("recorded %s %s", e.Request.Method, e.Request.Path)
	}
	if !bytes.Equal(e.Request.Body, reqBody) {
		t.Errorf("recorded request body %x, want the bytes as sent", e.Request.Body)
	}
	wantReq := []string{"Accept-Encoding", "Connect-Protocol-Version", "Content-Encoding", "Content-Type", "User-Agent"}
	if got := names(e.Request.Header); !slices.Equal(got, wantReq) {
		t.Errorf("recorded request headers %v, want %v", got, wantReq)
	}
	if e.Response.Status != http.StatusBadRequest || e.Response.Code != "invalid_argument" || !bytes.Equal(e.Response.Body, answer) {
		t.Errorf("recorded answer %d %q %x", e.Response.Status, e.Response.Code, e.Response.Body)
	}
	wantResp := []string{"Connect-Accept-Encoding", "Content-Encoding", "Content-Type", "Vary"}
	if got := names(e.Response.Header); !slices.Equal(got, wantResp) {
		t.Errorf("recorded answer headers %v, want %v", got, wantResp)
	}
}

func TestProxyRedactsKeys(t *testing.T) {
	p, front, s, _ := start(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
	})
	send(t, front, http.MethodPost, "/sdk.events.v1.EventsService/BatchCreate?api_key="+privateKey,
		http.Header{"X-Api-Key": {publicKey}, "Content-Type": {"application/proto"}}, nil)

	up, _ := s.only(t)
	if up.Header.Get("X-Api-Key") != publicKey || up.URL.Query().Get("api_key") != privateKey {
		t.Errorf("upstream saw key %q and api_key %q, want the real keys", up.Header.Get("X-Api-Key"), up.URL.Query().Get("api_key"))
	}
	req := p.Capture(time.Now()).Exchanges[0].Request
	if req.Header.Get("X-Api-Key") != "{{public_key}}" || req.Query != "api_key={{private_key}}" {
		t.Errorf("capture holds key %q and query %q, want placeholders", req.Header.Get("X-Api-Key"), req.Query)
	}
}

// A query is recorded as it was sent, and the server decodes it before it reads the key, so a
// client that escapes the key's _ still signs in. The proxy can't redact that key, and the
// directory check before a capture is kept must find it.
func TestProxyKeepsAnEncodedKeyOutOfAKeptCapture(t *testing.T) {
	p, front, s, _ := start(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
	})
	encoded := strings.Replace(privateKey, "_", "%5F", 1)
	send(t, front, http.MethodPost, "/sdk.events.v1.EventsService/BatchCreate?api_key="+encoded,
		http.Header{"Content-Type": {"application/proto"}}, nil)

	if up, _ := s.only(t); up.URL.Query().Get("api_key") != privateKey {
		t.Fatalf("upstream read api_key %q, want the key", up.URL.Query().Get("api_key"))
	}
	dir := t.TempDir()
	if err := p.Capture(time.Now()).Write(dir); err != nil {
		t.Fatal(err)
	}
	found, deleted, err := capture.Scrub(dir, capture.KeyPatterns(capture.Keys{Public: publicKey, Private: privateKey}))
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(found, capture.ErrKey) || !strings.Contains(found.Error(), "exchange 0 request query") {
		t.Errorf("Scrub found %v, want the key in exchange 0's query", found)
	}
	if !slices.Equal(deleted, []string{"capture.json"}) {
		t.Errorf("Scrub deleted %q, want capture.json", deleted)
	}
}

func TestProxyConcurrentArrivalOrder(t *testing.T) {
	const n = 20
	received := make(chan int, n)
	release := make([]chan struct{}, n)
	var once [n]sync.Once
	for i := range release {
		release[i] = make(chan struct{})
	}
	answer := func(i int) { once[i].Do(func() { close(release[i]) }) }
	p, front, _, _ := start(t, func(w http.ResponseWriter, r *http.Request) {
		i, err := strconv.Atoi(r.URL.Query().Get("i"))
		if err != nil {
			t.Errorf("upstream: %v", err)
			return
		}
		received <- i
		<-release[i]
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("answer " + strconv.Itoa(i)))
	})
	// Runs before the servers close, which waits for every handler still holding an answer.
	t.Cleanup(func() {
		for i := range n {
			answer(i)
		}
	})

	done := make([]chan struct{}, n)
	for i := range n {
		done[i] = make(chan struct{})
		go func() {
			defer close(done[i])
			resp, err := front.Client().Post(front.URL+"/s.v1.S/M?i="+strconv.Itoa(i), "text/plain",
				strings.NewReader("request "+strconv.Itoa(i)))
			if err != nil {
				t.Errorf("request %d: %v", i, err)
				return
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || string(body) != "answer "+strconv.Itoa(i) {
				t.Errorf("request %d got %d %q (%v)", i, resp.StatusCode, body, err)
			}
		}()
		select { // the next request leaves only once this one arrived
		case got := <-received:
			if got != i {
				t.Fatalf("upstream received %d, want %d", got, i)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("request %d never reached upstream", i)
		}
	}
	for i := n - 1; i >= 0; i-- { // answer the last arrival first
		answer(i)
		<-done[i]
	}

	c := p.Capture(time.Now())
	if len(c.Exchanges) != n {
		t.Fatalf("capture has %d exchanges, want %d", len(c.Exchanges), n)
	}
	for i, e := range c.Exchanges {
		if string(e.Request.Body) != "request "+strconv.Itoa(i) || string(e.Response.Body) != "answer "+strconv.Itoa(i) {
			t.Errorf("exchange %d holds %q answered by %q", i, e.Request.Body, e.Response.Body)
		}
	}
}

func TestProxyAddsNoForwardingHeaders(t *testing.T) {
	_, front, s, upURL := start(t, func(http.ResponseWriter, *http.Request) {})
	send(t, front, http.MethodPost, "/s.v1.S/M", http.Header{
		"User-Agent":      {"pug-swift/0.3.0 (iOS 17.5)"},
		"Origin":          {"http://localhost:5173"},
		"Accept-Encoding": {"br, gzip"},
	}, nil)

	up, _ := s.only(t)
	for name := range up.Header {
		if strings.HasPrefix(name, "X-Forwarded-") || name == "Forwarded" || name == "Via" {
			t.Errorf("upstream saw %s: %q", name, up.Header.Get(name))
		}
	}
	for name, want := range map[string]string{
		"User-Agent":      "pug-swift/0.3.0 (iOS 17.5)",
		"Origin":          "http://localhost:5173",
		"Accept-Encoding": "br, gzip",
	} {
		if got := up.Header.Get(name); got != want {
			t.Errorf("upstream saw %s %q, want %q", name, got, want)
		}
	}
	if want := strings.TrimPrefix(upURL, "http://"); up.Host != want {
		t.Errorf("upstream saw Host %q, want its own %q", up.Host, want)
	}
}

// An SDK that offers no compression must get none: left to itself, Go would offer gzip for it
// and record the answer already decompressed.
func TestProxyAddsNoAcceptEncoding(t *testing.T) {
	answer := gzipBytes(t, []byte("compressed anyway"))
	p, front, s, _ := start(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "" {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(answer)
		}
	})
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(client.CloseIdleConnections)
	resp, err := client.Post(front.URL+"/s.v1.S/M", "application/proto", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if up, _ := s.only(t); up.Header.Get("Accept-Encoding") != "" {
		t.Errorf("upstream saw Accept-Encoding %q, which the SDK never sent", up.Header.Get("Accept-Encoding"))
	}
	if e := p.Capture(time.Now()).Exchanges[0]; len(e.Response.Body) != 0 {
		t.Errorf("capture recorded an answer to an Accept-Encoding the SDK never sent: %q", e.Response.Body)
	}
}

func TestProxyDropsCookies(t *testing.T) {
	p, front, s, _ := start(t, func(http.ResponseWriter, *http.Request) {})
	send(t, front, http.MethodPost, "/s.v1.S/M", http.Header{"Cookie": {"__cf_bm=abc; session=xyz"}}, nil)

	if up, _ := s.only(t); up.Header.Get("Cookie") != "" {
		t.Errorf("upstream got Cookie %q", up.Header.Get("Cookie"))
	}
	if h := p.Capture(time.Now()).Exchanges[0].Request.Header; h.Get("Cookie") != "" {
		t.Errorf("capture recorded Cookie %q", h.Get("Cookie"))
	}
}

func TestProxyRecordsPreflight(t *testing.T) {
	p, front, _, _ := start(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, GET")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Api-Key, Connect-Protocol-Version")
		w.Header().Set("Access-Control-Max-Age", "7200")
		w.Header().Set("Vary", "Origin")
		w.WriteHeader(http.StatusNoContent)
	})
	send(t, front, http.MethodOptions, "/sdk.events.v1.EventsService/BatchCreate", http.Header{
		"Origin":                         {"http://localhost:5173"},
		"Access-Control-Request-Method":  {"POST"},
		"Access-Control-Request-Headers": {"content-type,x-api-key"},
	}, nil)

	c := p.Capture(time.Now())
	if len(c.Exchanges) != 1 {
		t.Fatalf("capture has %d exchanges, want the preflight", len(c.Exchanges))
	}
	e := c.Exchanges[0]
	if e.Request.Method != http.MethodOptions || e.Request.Header.Get("Access-Control-Request-Headers") != "content-type,x-api-key" {
		t.Errorf("recorded request %s %v", e.Request.Method, e.Request.Header)
	}
	if e.Response.Status != http.StatusNoContent || e.Response.Code != "" {
		t.Errorf("recorded answer %d %q, want 204 and no code", e.Response.Status, e.Response.Code)
	}
	want := []string{"Access-Control-Allow-Headers", "Access-Control-Allow-Methods", "Access-Control-Allow-Origin", "Access-Control-Max-Age", "Vary"}
	if got := names(e.Response.Header); !slices.Equal(got, want) {
		t.Errorf("recorded answer headers %v, want %v", got, want)
	}
}

// The SDK saw a 502 when upstream was down, so the capture says so instead of losing the request.
func TestProxyRecordsAnUnreachableUpstream(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	up.Close()
	p, err := proxy.New(proxy.Config{Upstream: u, SDK: "sdk-go", Version: "0.1.0", RunID: "sdkcheck-0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(p)
	defer front.Close()

	resp, _ := send(t, front, http.MethodPost, "/s.v1.S/M", nil, []byte("x"))
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("client got %d, want 502", resp.StatusCode)
	}
	c := p.Capture(time.Now())
	if len(c.Exchanges) != 1 || c.Exchanges[0].Response.Status != http.StatusBadGateway || c.Exchanges[0].Response.Code != "unavailable" {
		t.Fatalf("capture = %+v, want one exchange answered 502 unavailable", c.Exchanges)
	}
}

// logBuffer is a log the proxy's server goroutine writes while the test reads it.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// logged collects what the proxy logs until the test ends. The proxy logs through slog's
// default logger, as sdkcheck's main sets it.
func logged(t *testing.T) *logBuffer {
	t.Helper()
	l := &logBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(l, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return l
}

// unreachable is an upstream nothing listens on.
func unreachable(t *testing.T) *url.URL {
	t.Helper()
	up := httptest.NewServer(http.NotFoundHandler())
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	up.Close()
	return u
}

// echoing is an upstream that answers a request with its own bytes, as a server that doesn't
// speak HTTP might: Go's transport quotes the start of such an answer in its error.
func echoing(t *testing.T) *url.URL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				buf := make([]byte, 64<<10)
				n, _ := c.Read(buf)
				_, _ = c.Write(buf[:n])
			}()
		}
	}()
	return &url.URL{Scheme: "http", Host: ln.Addr().String()}
}

// The finish action prints the proxy's log into the job's, which masks only the secrets a
// workflow registered. When upstream fails, the log names the request without a key a
// misbehaving SDK put in it: the run's own keys, whatever their shape, and anything shaped like
// a key, in what the log says of the request and in the error, which may quote the request as
// sent, a percent-encoded key with it.
func TestProxyKeepsKeysOutOfAnUpstreamFailureLog(t *testing.T) {
	const devKey = "prv_minted-by-a-dev-stack" // a run's key, though not shaped like one pug issues
	const other = "prv_fedcba9876543210fedc"   // another project's, which only its shape gives away
	const method = "pub_00112233445566778899"  // a key as the method: Go's server takes any token
	encoded := strings.Replace(publicKey, "_", "%5F", 1)
	for _, tc := range []struct {
		name     string
		upstream func(*testing.T) *url.URL
		failure  string // what the error says
	}{
		{"unreachable", unreachable, "connection refused"},
		{"not speaking HTTP", echoing, "malformed HTTP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := logged(t)
			p, err := proxy.New(proxy.Config{Upstream: tc.upstream(t), Keys: capture.Keys{Public: publicKey, Private: devKey}})
			if err != nil {
				t.Fatal(err)
			}
			front := httptest.NewServer(p)
			defer front.Close()

			resp, _ := send(t, front, method, "/v1/"+devKey+"/"+other+"?api_key="+encoded, nil, []byte("x"))
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("client got %d, want 502", resp.StatusCode)
			}
			got := log.String()
			for _, key := range []string{publicKey, encoded, devKey, other, method} {
				if strings.Contains(got, key) {
					t.Errorf("the log holds the key %s:\n%s", key, got)
				}
			}
			for _, part := range []string{"upstream request failed", "exchange=0", `method="[API key]"`, "/v1/[API key]/[API key]", tc.failure} {
				if !strings.Contains(got, part) {
					t.Errorf("the log doesn't say %q:\n%s", part, got)
				}
			}
		})
	}
}

func upstreamCount(s *seen) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reqs)
}

// Each erasure runs mutations on hosted's ClickHouse, and a main run reruns on every push, so in
// a main run the proxy answers the two erasure procedures itself, with the Connect error the SDK
// then sees, and records that answer as the exchange.
func TestProxyRefusesErasureInAMainRun(t *testing.T) {
	for _, path := range []string{
		"/shared.profiles.v1.ProfilesService/Delete",
		"/shared.profiles.v1.ProfilesService/DeleteDataSubject",
	} {
		t.Run(path, func(t *testing.T) {
			p, front, s, _ := start(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			body := []byte(`{"externalId":"sdkcheck-0123456789abcdef-erase"}`)
			resp, got := send(t, front, http.MethodPost, path,
				http.Header{"Content-Type": {"application/json"}, "X-Api-Key": {privateKey}}, body)
			if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Content-Type") != "application/json" {
				t.Errorf("client got %d %s, want 403 application/json", resp.StatusCode, resp.Header.Get("Content-Type"))
			}
			var e struct{ Code, Message string }
			if err := json.Unmarshal(got, &e); err != nil || e.Code != "permission_denied" || !strings.Contains(e.Message, "release and backfill") {
				t.Errorf("client got %s, want a Connect permission_denied that names release and backfill runs", got)
			}
			if n := upstreamCount(s); n != 0 {
				t.Errorf("upstream saw %d requests, want none", n)
			}
			c := p.Capture(time.Now())
			if len(c.Exchanges) != 1 {
				t.Fatalf("captured %d exchanges, want 1", len(c.Exchanges))
			}
			ex := c.Exchanges[0]
			if ex.Request.Path != path || !bytes.Equal(ex.Request.Body, body) {
				t.Errorf("captured request %s %q, want %s %q", ex.Request.Path, ex.Request.Body, path, body)
			}
			if ex.Response.Status != http.StatusForbidden || ex.Response.Code != "permission_denied" || !bytes.Equal(ex.Response.Body, got) {
				t.Errorf("captured answer %d %s %q, want the 403 permission_denied the client got", ex.Response.Status, ex.Response.Code, ex.Response.Body)
			}
		})
	}
}

func TestProxyForwardsErasureInAReleaseRun(t *testing.T) {
	const path = "/shared.profiles.v1.ProfilesService/DeleteDataSubject"
	_, front, s, _ := startRun(t, true, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"requestId":"r1"}`)
	})
	resp, _ := send(t, front, http.MethodPost, path, http.Header{"Content-Type": {"application/json"}}, []byte(`{"externalId":"x"}`))
	if resp.StatusCode != http.StatusOK {
		t.Errorf("client got %d, want upstream's 200", resp.StatusCode)
	}
	if r, _ := s.only(t); r.URL.Path != path {
		t.Errorf("upstream saw %s, want %s", r.URL.Path, path)
	}
}

// Only those two procedures, matched whole: another service's Delete goes upstream in a main run.
func TestProxyForwardsOtherDeletesInAMainRun(t *testing.T) {
	for _, path := range []string{
		"/dashboard.projects.v1.ProjectsService/Delete",
		"/shared.profiles.v1.ProfilesService/GetDeletionRequest",
	} {
		t.Run(path, func(t *testing.T) {
			_, front, s, _ := start(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			resp, _ := send(t, front, http.MethodPost, path, http.Header{"Content-Type": {"application/json"}}, []byte(`{}`))
			if resp.StatusCode != http.StatusOK {
				t.Errorf("client got %d, want upstream's 200", resp.StatusCode)
			}
			if r, _ := s.only(t); r.URL.Path != path {
				t.Errorf("upstream saw %s, want %s", r.URL.Path, path)
			}
		})
	}
}

func TestNewRefusesABadUpstream(t *testing.T) {
	for _, raw := range []string{"", "api.pugs.dev", "ftp://api.pugs.dev"} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := proxy.New(proxy.Config{Upstream: u}); err == nil {
			t.Errorf("New accepted upstream %q", raw)
		}
	}
	if _, err := proxy.New(proxy.Config{}); err == nil {
		t.Error("New accepted no upstream")
	}
}
