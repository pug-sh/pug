// Package proxy records an SDK's traffic to pug. It forwards every request untouched, so the
// server answers the SDK exactly as it would without it, and keeps each request and its answer
// as a capture.
package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/slogx"
)

// Config says where the proxy forwards to and what the capture records about the run.
type Config struct {
	Upstream                         *url.URL
	SDK, Version, ProtoCommit, RunID string
	// Keys are the keys the SDK sends; the capture holds placeholders for them.
	Keys capture.Keys
	// Erase lets the SDK's erasures through, as a release or backfill run does. Otherwise the
	// proxy answers each one itself and records that answer, since each erasure runs mutations
	// on the server's ClickHouse and a main run reruns on every push.
	Erase bool
}

// Proxy is an http.Handler that forwards to Config.Upstream and records what passes through.
type Proxy struct {
	cfg Config
	rp  *httputil.ReverseProxy
	// logKeys match what the proxy may not log: the run's keys, and anything shaped like a key.
	// The finish action prints the proxy's log into the job's, which masks only the secrets a
	// workflow registered.
	logKeys []*regexp.Regexp

	mu        sync.Mutex
	exchanges []capture.Exchange
}

type exchangeKey struct{}

func New(cfg Config) (*Proxy, error) {
	u := cfg.Upstream
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("upstream %v is not an http or https URL", u)
	}
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("http.DefaultTransport is not an *http.Transport")
	}
	transport := t.Clone()
	// Go would otherwise add its own Accept-Encoding and decompress the answer itself.
	transport.DisableCompression = true

	p := &Proxy{cfg: cfg, logKeys: append(capture.KeyPatterns(cfg.Keys), capture.KeyShape)}
	p.rp = &httputil.ReverseProxy{
		// Rewrite, unlike Director, adds no X-Forwarded-* headers and strips any that came in.
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u)
			pr.Out.Host = u.Host
		},
		Transport:      transport,
		ModifyResponse: p.recordAnswer,
		ErrorHandler:   p.upstreamFailed,
	}
	return p, nil
}

// ServeHTTP numbers the request as it arrives, records it, and forwards it.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.Header.Del("Cookie")
	i := p.arrive(r)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		p.answered(i, http.StatusBadRequest, http.Header{}, nil)
		http.Error(w, "read request body", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	p.exchanges[i].Request.Body = body
	p.mu.Unlock()

	if !p.cfg.Erase && capture.IsErasure(r.URL.Path) {
		slog.WarnContext(r.Context(), "sdkcheck proxy: answered an erasure itself, since this run doesn't erase",
			slog.String("path", r.URL.Path))
		p.answer(w, i, http.StatusForbidden, http.Header{"Content-Type": {"application/json"}}, erasureRefused)
		return
	}

	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	p.rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), exchangeKey{}, i)))
}

// arrive records the request line and headers and returns the exchange's index.
func (p *Proxy) arrive(r *http.Request) int {
	req := capture.Request{
		Method: r.Method,
		Path:   r.URL.Path,
		Query:  r.URL.RawQuery,
		Header: requestHeader(r.Header),
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.exchanges = append(p.exchanges, capture.Exchange{Request: req})
	return len(p.exchanges) - 1
}

// recordAnswer reads upstream's answer whole, records it, and hands the same bytes on.
func (p *Proxy) recordAnswer(resp *http.Response) error {
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return fmt.Errorf("read upstream answer: %w", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	i, _ := resp.Request.Context().Value(exchangeKey{}).(int)
	p.answered(i, resp.StatusCode, answerHeader(resp.Header), body)
	return nil
}

// upstreamFailed answers 502, as ReverseProxy does by default, and records that answer: it is
// what the SDK saw. The log names the request with its keys replaced, in the method too, since
// Go's server takes any token as one, and in the error, since Go's transport may quote the
// request as sent.
func (p *Proxy) upstreamFailed(w http.ResponseWriter, r *http.Request, err error) {
	i, _ := r.Context().Value(exchangeKey{}).(int)
	slog.WarnContext(r.Context(), "sdkcheck proxy: upstream request failed", slog.Int("exchange", i),
		slog.String("method", capture.RedactKeys(r.Method, p.logKeys)),
		slog.String("path", capture.RedactKeys(r.URL.Path, p.logKeys)),
		slogx.Error(errors.New(capture.RedactKeys(err.Error(), p.logKeys))))
	p.answered(i, http.StatusBadGateway, http.Header{}, nil)
	w.WriteHeader(http.StatusBadGateway)
}

// erasureRefused is the Connect error an erasure gets in a run that doesn't erase. Connect
// clients read the code from it; gRPC-web clients take the same code from the 403.
var erasureRefused = []byte(`{"code":"permission_denied","message":"sdkcheck: only release and backfill runs erase, ` +
	`since each erasure runs mutations on the server's ClickHouse, so the capture proxy answered in the server's place"}`)

// answer answers the SDK in upstream's place and records that answer.
func (p *Proxy) answer(w http.ResponseWriter, i, status int, h http.Header, body []byte) {
	p.answered(i, status, h, body)
	maps.Copy(w.Header(), h)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (p *Proxy) answered(i, status int, h http.Header, body []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.exchanges[i].Response = capture.Response{
		Status: status,
		Code:   capture.Code(status, h, body),
		Header: h,
		Body:   body,
	}
}

// Capture returns what the proxy recorded, in arrival order, with the keys redacted. Call it
// once the SDK's requests have all been answered, such as after the server shut down.
func (p *Proxy) Capture(stoppedAt time.Time) *capture.Capture {
	p.mu.Lock()
	exchanges := make([]capture.Exchange, len(p.exchanges))
	copy(exchanges, p.exchanges)
	p.mu.Unlock()

	c := &capture.Capture{
		Format:      capture.Format,
		SDK:         p.cfg.SDK,
		Version:     p.cfg.Version,
		ProtoCommit: p.cfg.ProtoCommit,
		CapturedAt:  stoppedAt,
		Server:      capture.Server{URL: p.cfg.Upstream.String()},
		RunID:       p.cfg.RunID,
		Exchanges:   exchanges,
	}
	capture.Redact(c, p.cfg.Keys)
	return c
}

// hopByHop are the headers that describe one connection rather than the request (RFC 9110
// section 7.6.1).
var hopByHop = map[string]bool{
	"Connection": true, "Proxy-Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true,
	"Proxy-Authorization": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

// requestHeader keeps what the SDK or its platform set: everything but hop-by-hop headers,
// those the Connection header names, Host, Content-Length and Cookie.
func requestHeader(h http.Header) http.Header {
	drop := map[string]bool{"Host": true, "Content-Length": true, "Cookie": true}
	for _, v := range h.Values("Connection") {
		for name := range strings.SplitSeq(v, ",") {
			drop[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
		}
	}
	out := http.Header{}
	for name, vs := range h {
		if !hopByHop[name] && !drop[name] {
			out[name] = append([]string(nil), vs...)
		}
	}
	return out
}

// answerHeader keeps what the comparison reads: content type and encoding, Vary, Cloudflare's
// challenge marker, and every CORS and Connect header.
func answerHeader(h http.Header) http.Header {
	out := http.Header{}
	for name, vs := range h {
		switch {
		case name == "Content-Type", name == "Content-Encoding", name == "Vary", name == "Cf-Mitigated",
			strings.HasPrefix(name, "Access-Control-"), strings.HasPrefix(name, "Connect-"):
			out[name] = append([]string(nil), vs...)
		}
	}
	return out
}
