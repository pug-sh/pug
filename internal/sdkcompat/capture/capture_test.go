package capture_test

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
)

const (
	publicKey  = "pub_0123456789abcdef0123"
	privateKey = "prv_0123456789abcdef0123"
)

func sample() *capture.Capture {
	return &capture.Capture{
		Format:      1,
		SDK:         "sdk-browser",
		Version:     "0.1.9",
		ProtoCommit: "432c927edc274179ad23f1498a6ad20d",
		CapturedAt:  time.Date(2026, 12, 8, 10, 11, 12, 345000000, time.UTC),
		Server:      capture.Server{URL: "https://api.pugs.dev", Version: "0.0.69"},
		RunID:       "sdkcheck-0123456789abcdef",
		Requires:    map[string]uint32{"sdk.events.v1": 1, "sdk.profiles.v1": 2},
		Exchanges: []capture.Exchange{
			{
				Request: capture.Request{
					Method: http.MethodPost,
					Path:   "/sdk.events.v1.EventsService/BatchCreate",
					Header: http.Header{"Content-Type": {"application/proto"}, "X-Api-Key": {"{{public_key}}"}},
					Body:   []byte{0x0a, 0x03, 'a', 'b', 'c'},
				},
				Response: capture.Response{
					Status: 200,
					Header: http.Header{"Content-Type": {"application/proto"}},
					Body:   []byte{0x08, 0x01},
				},
			},
			{
				Request: capture.Request{
					Method: http.MethodGet,
					Path:   "/public.protocol.v1.ProtocolService/Hello",
					Query:  "connect=v1&encoding=json&message=%7B%7D",
					Header: http.Header{"Accept-Encoding": {"gzip, br"}},
				},
				Response: capture.Response{
					Status: 400,
					Code:   "invalid_argument",
					Header: http.Header{"Content-Type": {"application/json"}},
					Body:   []byte(`{"code":"invalid_argument","message":"x < y & z"}`),
				},
			},
		},
	}
}

func TestWriteLoadRoundTrip(t *testing.T) {
	want := sample()
	dir := t.TempDir()
	if err := want.Write(dir); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := capture.Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Load(Write(c)) differs (-want +got):\n%s", diff)
	}

	again := t.TempDir()
	if err := want.Write(again); err != nil {
		t.Fatalf("second Write: %v", err)
	}
	first := readFile(t, filepath.Join(dir, "capture.json"))
	second := readFile(t, filepath.Join(again, "capture.json"))
	if !bytes.Equal(first, second) {
		t.Error("two Writes of one capture differ")
	}
	if !bytes.HasSuffix(first, []byte("}\n")) {
		t.Error("capture.json doesn't end with a newline")
	}
	// Captures are reviewed in pull requests: a query must read as sent, not as &.
	if !bytes.Contains(first, []byte(`"connect=v1&encoding=json&message=%7B%7D"`)) {
		t.Errorf("capture.json escapes the query:\n%s", first)
	}
}

func TestLoadRefusesAnotherFormat(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "capture.json"), []byte(`{"format": 2, "sdk": "sdk-go"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := capture.Load(dir)
	if err == nil || !strings.Contains(err.Error(), "format 2") {
		t.Fatalf("Load of a format 2 capture: error = %v, want one naming format 2", err)
	}
}

func TestRedactAndFill(t *testing.T) {
	k := capture.Keys{Public: publicKey, Private: privateKey}
	c := &capture.Capture{Exchanges: []capture.Exchange{{Request: capture.Request{
		Method: http.MethodPost,
		Path:   "/sdk.events.v1.EventsService/BatchCreate",
		Query:  "api_key=" + privateKey + "&v=2",
		Header: http.Header{"X-Api-Key": {publicKey}, "User-Agent": {"pug-go/0.1.0"}},
	}}}}

	capture.Redact(c, k)
	req := c.Exchanges[0].Request
	if got := req.Header.Get("X-Api-Key"); got != "{{public_key}}" {
		t.Errorf("x-api-key after Redact = %q, want {{public_key}}", got)
	}
	if req.Query != "api_key={{private_key}}&v=2" {
		t.Errorf("query after Redact = %q", req.Query)
	}
	if got := req.Header.Get("User-Agent"); got != "pug-go/0.1.0" {
		t.Errorf("Redact changed User-Agent to %q", got)
	}

	filled := capture.Fill(req, k)
	if got := filled.Header.Get("X-Api-Key"); got != publicKey {
		t.Errorf("x-api-key after Fill = %q", got)
	}
	if filled.Query != "api_key="+privateKey+"&v=2" {
		t.Errorf("query after Fill = %q", filled.Query)
	}
	if got := c.Exchanges[0].Request.Header.Get("X-Api-Key"); got != "{{public_key}}" {
		t.Errorf("Fill changed the capture itself: x-api-key = %q", got)
	}
}

func TestRedactWithOnlyAPublicKey(t *testing.T) {
	c := &capture.Capture{Exchanges: []capture.Exchange{{Request: capture.Request{
		Header: http.Header{"X-Api-Key": {publicKey}, "User-Agent": {"pug-go/0.1.0"}},
		Query:  "v=2",
	}}}}
	capture.Redact(c, capture.Keys{Public: publicKey})
	req := c.Exchanges[0].Request
	if got := req.Header.Get("User-Agent"); got != "pug-go/0.1.0" {
		t.Errorf("an empty private key changed User-Agent to %q", got)
	}
	if req.Query != "v=2" {
		t.Errorf("an empty private key changed the query to %q", req.Query)
	}
}

func cleanCapture() *capture.Capture {
	return &capture.Capture{
		Format:  1,
		SDK:     "sdk-go",
		Version: "0.1.0",
		RunID:   "sdkcheck-0123456789abcdef",
		Exchanges: []capture.Exchange{
			{
				Request: capture.Request{Method: http.MethodPost, Path: "/a",
					Header: http.Header{"X-Api-Key": {"{{public_key}}"}}, Body: []byte("hello")},
				Response: capture.Response{Status: 200, Header: http.Header{}, Body: []byte("ok")},
			},
			{
				Request: capture.Request{Method: http.MethodPost, Path: "/b",
					Header: http.Header{"X-Api-Key": {"{{private_key}}"}}, Body: []byte("again")},
				Response: capture.Response{Status: 200, Header: http.Header{}, Body: []byte("ok")},
			},
		},
	}
}

// writeDir writes c as a capture directory, with any extra files beside it.
func writeDir(t *testing.T, c *capture.Capture, extra map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	if err := c.Write(dir); err != nil {
		t.Fatal(err)
	}
	for name, b := range extra {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCheckDirFindsKeys(t *testing.T) {
	patterns := capture.KeyPatterns(capture.Keys{Public: publicKey, Private: privateKey})
	tests := []struct {
		name  string
		edit  func(t *testing.T, c *capture.Capture)
		extra map[string][]byte
		want  []string // every one appears in the error; none means no error
	}{
		{name: "clean"},
		{
			name: "gzip request body",
			edit: func(t *testing.T, c *capture.Capture) {
				c.Exchanges[0].Request.Header.Set("Content-Encoding", "gzip")
				c.Exchanges[0].Request.Body = gzipBytes(t, []byte(`{"key":"`+publicKey+`"}`))
			},
			want: []string{"capture.json", "exchange 0", "request body"},
		},
		{
			name: "br response body",
			edit: func(t *testing.T, c *capture.Capture) {
				c.Exchanges[1].Response.Header.Set("Content-Encoding", "br")
				c.Exchanges[1].Response.Body = brBytes(t, []byte(`{"echo":"`+privateKey+`"}`))
			},
			want: []string{"capture.json", "exchange 1", "response body"},
		},
		{
			name: "compressed stream frame",
			edit: func(t *testing.T, c *capture.Capture) {
				c.Exchanges[0].Request.Header.Set("Content-Type", "application/connect+proto")
				c.Exchanges[0].Request.Header.Set("Connect-Content-Encoding", "gzip")
				c.Exchanges[0].Request.Body = capture.JoinEnvelopes([]capture.Envelope{
					{Flags: 0, Data: []byte("first")},
					{Flags: 1, Data: gzipBytes(t, []byte(privateKey))},
				})
			},
			want: []string{"capture.json", "exchange 0", "request body"},
		},
		{
			name: "header",
			edit: func(t *testing.T, c *capture.Capture) {
				c.Exchanges[1].Request.Header.Set("Authorization", "Bearer "+privateKey)
			},
			want: []string{"capture.json", "exchange 1", "Authorization"},
		},
		{
			name:  "readable.json",
			extra: map[string][]byte{"readable.json": []byte(`{"key": "` + publicKey + `"}`)},
			want:  []string{"readable.json"},
		},
		{
			name: "body that can't be decoded",
			edit: func(t *testing.T, c *capture.Capture) {
				c.Exchanges[0].Request.Header.Set("Content-Encoding", "compress")
			},
			want: []string{"exchange 0", "request body", `"compress"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := cleanCapture()
			if tt.edit != nil {
				tt.edit(t, c)
			}
			err := capture.CheckDir(writeDir(t, c, tt.extra), patterns)
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatalf("CheckDir of a clean capture: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("CheckDir found nothing")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("CheckDir error doesn't name %q: %v", w, err)
				}
			}
			if strings.Contains(err.Error(), publicKey) || strings.Contains(err.Error(), privateKey) {
				t.Errorf("CheckDir's error repeats the key: %v", err)
			}
			// A body that can't be scanned may hide a key, so it counts as one.
			if !errors.Is(err, capture.ErrKey) {
				t.Errorf("CheckDir's error isn't ErrKey: %v", err)
			}
		})
	}
}

func TestKeyPatternsSkipAnEmptyKey(t *testing.T) {
	dir := writeDir(t, cleanCapture(), map[string][]byte{"readable.json": []byte(`{"kind": "x"}`)})
	if err := capture.CheckDir(dir, capture.KeyPatterns(capture.Keys{Public: publicKey})); err != nil {
		t.Fatalf("an empty private key flagged a clean capture: %v", err)
	}
}

func TestKeyShapeFindsAnyKey(t *testing.T) {
	shape := []*regexp.Regexp{capture.KeyShape}
	if err := capture.CheckDir(writeDir(t, cleanCapture(), nil), shape); err != nil {
		t.Fatalf("KeyShape flagged placeholders: %v", err)
	}
	leaked := writeDir(t, cleanCapture(), map[string][]byte{"readable.json": []byte(`"pub_a1b2c3d4e5f60718293a"`)})
	if err := capture.CheckDir(leaked, shape); err == nil {
		t.Fatal("KeyShape missed a key-shaped value in readable.json")
	}
}

// A capture is committed as it is, so it can't hold a link to a file outside it: git would keep
// the link, not what the scan read through it.
func TestCheckDirRefusesALinkOutOfTheDir(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(outside, []byte("nothing secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := writeDir(t, cleanCapture(), nil)
	if err := os.Symlink(outside, filepath.Join(dir, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	if err := capture.CheckDir(dir, nil); err == nil {
		t.Fatal("CheckDir passed a capture holding a link out of its directory")
	}
}

func TestCheckDirSize(t *testing.T) {
	c := cleanCapture()
	c.Exchanges = nil
	for i, n := range []int{100, 300, 200, 400} {
		c.Exchanges = append(c.Exchanges, capture.Exchange{
			Request:  capture.Request{Method: http.MethodPost, Path: "/" + string(rune('a'+i)), Body: bytes.Repeat([]byte("x"), n)},
			Response: capture.Response{Status: 200},
		})
	}
	dir := writeDir(t, c, nil)
	used := dirSize(t, dir)
	pad := filepath.Join(dir, "pad.bin")

	if err := os.WriteFile(pad, make([]byte, 1048576-1-used), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := capture.CheckDir(dir, nil); err != nil {
		t.Fatalf("a capture 1 byte under 1 MiB: %v", err)
	}

	if err := os.WriteFile(pad, make([]byte, 1048576-used), 0o644); err != nil {
		t.Fatal(err)
	}
	err := capture.CheckDir(dir, nil)
	if err == nil {
		t.Fatal("CheckDir passed a capture of exactly 1 MiB")
	}
	for _, w := range []string{"over the 1 MiB budget", "exchange 3 (POST /d)", "exchange 1 (POST /b)", "exchange 2 (POST /c)"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("size error doesn't name %q: %v", w, err)
		}
	}
	if errors.Is(err, capture.ErrKey) {
		t.Errorf("a size error is ErrKey: %v", err)
	}
	if strings.Contains(err.Error(), "exchange 0") {
		t.Errorf("size error names the smallest exchange: %v", err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func dirSize(t *testing.T, dir string) int {
	t.Helper()
	total := 0
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += int(info.Size())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return total
}
