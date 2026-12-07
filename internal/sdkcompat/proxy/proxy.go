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
	"net/http"
	"net/http/httputil"
	"net/url"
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
}

// Proxy is an http.Handler that forwards to Config.Upstream and records what passes through.
type Proxy struct {
	cfg Config
	rp  *httputil.ReverseProxy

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

	p := &Proxy{cfg: cfg}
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
// what the SDK saw.
func (p *Proxy) upstreamFailed(w http.ResponseWriter, r *http.Request, err error) {
	slog.WarnContext(r.Context(), "sdkcheck proxy: upstream request failed",
		slog.String("method", r.Method), slog.String("path", r.URL.Path), slogx.Error(err))
	i, _ := r.Context().Value(exchangeKey{}).(int)
	p.answered(i, http.StatusBadGateway, http.Header{}, nil)
	w.WriteHeader(http.StatusBadGateway)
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
