package capture_test

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/klauspost/compress/zstd"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
)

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

func brBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := brotli.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zstdBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	w, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	return w.EncodeAll(b, nil)
}

func zlibBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func flateBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDecodeBody(t *testing.T) {
	plain := []byte(`{"accepted":3}`)
	tests := []struct {
		name     string
		encoding string
		body     []byte
	}{
		{"no encoding", "", plain},
		{"identity", "identity", plain},
		{"gzip", "gzip", gzipBytes(t, plain)},
		{"gzip in capitals", "GZIP", gzipBytes(t, plain)},
		{"br", "br", brBytes(t, plain)},
		{"zstd", "zstd", zstdBytes(t, plain)},
		// RFC 9110's deflate is zlib-wrapped, but some servers send raw deflate.
		{"deflate as zlib", "deflate", zlibBytes(t, plain)},
		{"deflate raw", "deflate", flateBytes(t, plain)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			if tt.encoding != "" {
				h.Set("Content-Encoding", tt.encoding)
			}
			got, err := capture.DecodeBody(h, tt.body)
			if err != nil {
				t.Fatalf("DecodeBody: %v", err)
			}
			if !bytes.Equal(got, plain) {
				t.Errorf("DecodeBody = %q, want %q", got, plain)
			}
		})
	}

	t.Run("unsupported encoding", func(t *testing.T) {
		_, err := capture.DecodeBody(http.Header{"Content-Encoding": {"compress"}}, []byte("x"))
		if err == nil || !strings.Contains(err.Error(), `"compress"`) {
			t.Fatalf("DecodeBody(compress) error = %v, want one naming \"compress\"", err)
		}
	})
	t.Run("corrupt gzip", func(t *testing.T) {
		if _, err := capture.DecodeBody(http.Header{"Content-Encoding": {"gzip"}}, []byte("not gzip")); err == nil {
			t.Fatal("DecodeBody accepted a body that isn't gzip")
		}
	})
}

func TestCode(t *testing.T) {
	stream := func(es ...capture.Envelope) []byte { return capture.JoinEnvelopes(es) }
	message := capture.Envelope{Flags: 0, Data: []byte{0x08, 0x01}}
	tests := []struct {
		name   string
		status int
		header http.Header
		body   []byte
		want   string
	}{
		{"unary success", 200, http.Header{"Content-Type": {"application/proto"}}, []byte{0x08, 0x01}, ""},
		{"preflight", 204, http.Header{"Access-Control-Allow-Origin": {"*"}}, nil, ""},
		{"connect error", 400, http.Header{"Content-Type": {"application/json"}},
			[]byte(`{"code":"invalid_argument","message":"bad"}`), "invalid_argument"},
		{"connect error compressed by the edge", 400,
			http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"br"}},
			brBytes(t, []byte(`{"code":"failed_precondition","message":"off"}`)), "failed_precondition"},
		{"html 404 from a proxy", 404, http.Header{"Content-Type": {"text/html"}}, []byte("<html>not here</html>"), "unimplemented"},
		{"bare 503", 503, http.Header{}, nil, "unavailable"},
		{"bare 400", 400, http.Header{"Content-Type": {"text/plain"}}, []byte("bad request"), "internal"},
		{"bare 401", 401, http.Header{}, nil, "unauthenticated"},
		{"bare 403", 403, http.Header{"Content-Type": {"text/html"}}, []byte("<html>challenge</html>"), "permission_denied"},
		{"bare 429", 429, http.Header{}, nil, "unavailable"},
		{"bare 500", 500, http.Header{}, nil, "unknown"},
		{"stream success", 200, http.Header{"Content-Type": {"application/connect+proto"}},
			stream(message, capture.Envelope{Flags: 2, Data: []byte(`{}`)}), ""},
		{"stream error", 200, http.Header{"Content-Type": {"application/connect+proto"}},
			stream(message, capture.Envelope{Flags: 2, Data: []byte(`{"error":{"code":"not_found","message":"no"}}`)}), "not_found"},
		{"compressed stream error", 200,
			http.Header{"Content-Type": {"application/connect+json"}, "Connect-Content-Encoding": {"gzip"}},
			stream(capture.Envelope{Flags: 3, Data: gzipBytes(t, []byte(`{"error":{"code":"resource_exhausted"}}`))}), "resource_exhausted"},
		{"stream without its end", 200, http.Header{"Content-Type": {"application/connect+proto"}},
			stream(message), "internal"},
		{"stream cut mid-frame", 200, http.Header{"Content-Type": {"application/connect+proto"}},
			stream(message)[:4], "internal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := capture.Code(tt.status, tt.header, tt.body); got != tt.want {
				t.Errorf("Code = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGETMessage(t *testing.T) {
	msg := []byte{0x0a, 0x03, 'u', '_', '1'}
	js := []byte(`{"externalId":"u 1&2"}`)
	tests := []struct {
		name     string
		query    string
		want     []byte
		encoding string
	}{
		{"base64", "connect=v1&encoding=proto&base64=1&message=" + base64.RawURLEncoding.EncodeToString(msg), msg, "proto"},
		{"padded base64", "encoding=proto&base64=1&message=" + url.QueryEscape(base64.URLEncoding.EncodeToString(msg)), msg, "proto"},
		{"gzip", "encoding=proto&base64=1&compression=gzip&message=" + base64.RawURLEncoding.EncodeToString(gzipBytes(t, msg)), msg, "proto"},
		{"json", "connect=v1&encoding=json&message=" + url.QueryEscape(string(js)), js, "json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, encoding, err := capture.GETMessage(tt.query)
			if err != nil {
				t.Fatalf("GETMessage: %v", err)
			}
			if !bytes.Equal(got, tt.want) || encoding != tt.encoding {
				t.Errorf("GETMessage = %q, %q; want %q, %q", got, encoding, tt.want, tt.encoding)
			}
		})
	}
	for _, bad := range []string{"encoding=xml&message=x", "encoding=proto&base64=1&message=***", "encoding=proto&compression=compress&message=x"} {
		if _, _, err := capture.GETMessage(bad); err == nil {
			t.Errorf("GETMessage(%q) accepted it", bad)
		}
	}
}

func TestEnvelopes(t *testing.T) {
	es := []capture.Envelope{
		{Flags: 0, Data: []byte("a")},
		{Flags: 1, Data: []byte("bcd")},
		{Flags: 2, Data: []byte{}},
	}
	wire := []byte{
		0, 0, 0, 0, 1, 'a',
		1, 0, 0, 0, 3, 'b', 'c', 'd',
		2, 0, 0, 0, 0,
	}
	if got := capture.JoinEnvelopes(es); !bytes.Equal(got, wire) {
		t.Fatalf("JoinEnvelopes = %v, want %v", got, wire)
	}
	got, err := capture.SplitEnvelopes(wire)
	if err != nil {
		t.Fatalf("SplitEnvelopes: %v", err)
	}
	if diff := cmp.Diff(es, got, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("SplitEnvelopes differs (-want +got):\n%s", diff)
	}
	if got, err := capture.SplitEnvelopes(nil); err != nil || len(got) != 0 {
		t.Errorf("SplitEnvelopes(nil) = %v, %v; want no envelopes", got, err)
	}
	if _, err := capture.SplitEnvelopes([]byte{0, 0, 0}); err == nil {
		t.Error("SplitEnvelopes accepted a cut header")
	}
	if _, err := capture.SplitEnvelopes([]byte{0, 0, 0, 0, 5, 'a'}); err == nil {
		t.Error("SplitEnvelopes accepted a frame shorter than its length")
	}
}

func TestChallenged(t *testing.T) {
	tests := []struct {
		name   string
		status int
		header http.Header
		want   bool
	}{
		{"challenge", 403, http.Header{"Cf-Mitigated": {"challenge"}}, true},
		{"challenge in another case", 403, http.Header{"Cf-Mitigated": {"Challenge"}}, true},
		{"a plain 403", 403, http.Header{"Content-Type": {"text/html"}}, false},
		{"the marker on another status", 200, http.Header{"Cf-Mitigated": {"challenge"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := capture.Challenged(tt.status, tt.header); got != tt.want {
				t.Errorf("Challenged = %v, want %v", got, tt.want)
			}
		})
	}
}
