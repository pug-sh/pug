package capture_test

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
					Path:   "/public.protocol.v1.ProtocolService/CheckCompatibility",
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
			// Go's server takes any token as a method, and the proxy records it as sent.
			name: "method",
			edit: func(t *testing.T, c *capture.Capture) {
				c.Exchanges[1].Request.Method = privateKey
			},
			want: []string{"capture.json", "exchange 1", "request method"},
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
		{
			// The error quotes an encoding it can't undo, escaping the quotes around the key.
			name: "encoding that repeats the key",
			edit: func(t *testing.T, c *capture.Capture) {
				c.Exchanges[1].Response.Header.Set("Content-Encoding", `x"`+privateKey+`"`)
			},
			want: []string{"exchange 1", "response header Content-Encoding", "response body", "unsupported content encoding"},
		},
		{
			// The server decodes a query before it reads the key, so this one still signs in.
			name: "percent-encoded query",
			edit: func(t *testing.T, c *capture.Capture) {
				c.Exchanges[0].Request.Query = "api_key=" + strings.Replace(publicKey, "_", "%5F", 1)
			},
			want: []string{"exchange 0", "request query", "percent-encoded"},
		},
		{
			name: "query that can't be decoded",
			edit: func(t *testing.T, c *capture.Capture) {
				c.Exchanges[0].Request.Query = "api_key=%zz"
			},
			want: []string{"exchange 0", "request query", "can't be decoded"},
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

// A problem whose text held a key still says the directory may hold one, so Scrub acts on it.
func TestCheckDirRedactsWithoutLosingTheKey(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(outside, []byte("nothing secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := writeDir(t, cleanCapture(), nil)
	// The only problem: a link CheckDir can't read, whose name its error repeats.
	if err := os.Symlink(outside, filepath.Join(dir, privateKey)); err != nil {
		t.Fatal(err)
	}
	err := capture.CheckDir(dir, capture.KeyPatterns(capture.Keys{Private: privateKey}))
	if err == nil || strings.Contains(err.Error(), privateKey) {
		t.Fatalf("CheckDir: %v, want a problem that doesn't repeat the key", err)
	}
	if !errors.Is(err, capture.ErrKey) {
		t.Errorf("CheckDir's error isn't ErrKey once its key is replaced: %v", err)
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

func TestNewRunID(t *testing.T) {
	shape := regexp.MustCompile(`^sdkcheck-[0-9a-f]{16}$`)
	a, b := capture.NewRunID(), capture.NewRunID()
	for _, id := range []string{a, b} {
		if !shape.MatchString(id) {
			t.Errorf("run ID %q, want sdkcheck- and 16 lowercase hex digits", id)
		}
	}
	if a == b {
		t.Errorf("two run IDs are both %q", a)
	}
}

// A capture.json that can't be loaded can't be scanned, so it may hold a key.
func TestCheckDirUnloadableCaptureMayHoldAKey(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "capture.json"), []byte(`{"format": 1, "exchanges": [`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := capture.CheckDir(dir, nil); !errors.Is(err, capture.ErrKey) {
		t.Errorf("CheckDir of a truncated capture.json: %v, want ErrKey", err)
	}
}

// A directory that doesn't exist holds nothing, so nothing in it can be a key.
func TestCheckDirOfNoDirectory(t *testing.T) {
	err := capture.CheckDir(filepath.Join(t.TempDir(), "never-made"), nil)
	if err == nil || errors.Is(err, capture.ErrKey) {
		t.Errorf("CheckDir of a missing directory: %v, want an error that isn't ErrKey", err)
	}
}

// Without capture.json there is no exchange to name as the largest, but the budget still holds.
func TestCheckDirSizeWithoutACapture(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pad.bin"), make([]byte, capture.MaxDirBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := capture.CheckDir(dir, nil); err == nil || !strings.Contains(err.Error(), "over the 1 MiB budget") {
		t.Errorf("CheckDir: %v, want the budget named", err)
	}
}

// The budget names the largest exchanges by their paths, and the proxy doesn't redact a path.
func TestCheckDirSizeNeverRepeatsAKey(t *testing.T) {
	c := cleanCapture()
	c.Exchanges[0].Request.Path = "/v1/" + privateKey + "/events"
	c.Exchanges[0].Request.Body = make([]byte, capture.MaxDirBytes)
	err := capture.CheckDir(writeDir(t, c, nil), capture.KeyPatterns(capture.Keys{Private: privateKey}))
	if err == nil || !strings.Contains(err.Error(), "over the 1 MiB budget; largest: exchange 0") {
		t.Fatalf("CheckDir: %v, want the budget and its largest exchange named", err)
	}
	if strings.Contains(err.Error(), privateKey) {
		t.Errorf("CheckDir's error repeats the key: %v", err)
	}
}

// Without capture.json there is no exchange to scan, but every other file still is.
func TestCheckDirWithoutACaptureScansTheRest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "readable.json"), []byte(`{"key": "`+publicKey+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := capture.CheckDir(dir, capture.KeyPatterns(capture.Keys{Public: publicKey}))
	if !errors.Is(err, capture.ErrKey) || !strings.Contains(err.Error(), "readable.json holds an API key") {
		t.Errorf("CheckDir: %v, want readable.json's key", err)
	}
}

func TestScrub(t *testing.T) {
	keys := capture.Keys{Public: publicKey, Private: privateKey}
	beside := map[string][]byte{"descriptors.binpb.gz": []byte("protos"), "readable.json": []byte("[]")}
	tests := []struct {
		name        string
		dir         func(t *testing.T) string
		asRoot      bool     // root deletes from a read-only directory, so the case can't run as root
		wantFound   string   // in what CheckDir found; empty means it found nothing
		wantDeleted []string // in order
		wantErr     string   // in the error that says dir may still hold a key; empty means none
		wantKept    []string // still in the directory afterwards
	}{
		{
			name:     "clean",
			dir:      func(t *testing.T) string { return writeDir(t, cleanCapture(), beside) },
			wantKept: []string{"capture.json", "descriptors.binpb.gz", "readable.json"},
		},
		{
			name: "a key in a body",
			dir: func(t *testing.T) string {
				c := cleanCapture()
				c.Exchanges[0].Request.Body = []byte(`{"token": "` + privateKey + `"}`)
				return writeDir(t, c, beside)
			},
			wantFound:   "capture.json: exchange 0 request body holds an API key",
			wantDeleted: []string{"capture.json", "readable.json"},
			wantKept:    []string{"descriptors.binpb.gz"},
		},
		{
			name: "a capture that can't be loaded",
			dir: func(t *testing.T) string {
				dir := writeDir(t, cleanCapture(), beside)
				if err := os.WriteFile(filepath.Join(dir, "capture.json"), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
				return dir
			},
			wantFound:   "can't be scanned for an API key",
			wantDeleted: []string{"capture.json", "readable.json"},
			wantKept:    []string{"descriptors.binpb.gz"},
		},
		{
			name: "a key in another file",
			dir: func(t *testing.T) string {
				return writeDir(t, cleanCapture(), map[string][]byte{"notes.txt": []byte(publicKey)})
			},
			wantFound:   "notes.txt holds an API key",
			wantDeleted: []string{"capture.json"},
			wantErr:     "may still hold an API key",
			wantKept:    []string{"notes.txt"},
		},
		{
			name: "a link out of the directory",
			dir: func(t *testing.T) string {
				outside := filepath.Join(t.TempDir(), "notes.txt")
				if err := os.WriteFile(outside, []byte("nothing secret"), 0o600); err != nil {
					t.Fatal(err)
				}
				dir := writeDir(t, cleanCapture(), nil)
				if err := os.Symlink(outside, filepath.Join(dir, "notes.txt")); err != nil {
					t.Fatal(err)
				}
				return dir
			},
			wantFound:   "notes.txt",
			wantDeleted: []string{"capture.json"},
			wantErr:     "may still hold an API key",
			wantKept:    []string{"notes.txt"},
		},
		{
			name: "no directory",
			dir:  func(t *testing.T) string { return filepath.Join(t.TempDir(), "never-made") },
		},
		{
			name: "a file, not a directory",
			dir: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "sdk-check")
				if err := os.WriteFile(path, []byte(publicKey), 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			},
			wantFound: "check capture",
			wantErr:   "can't be deleted",
		},
		{
			name: "over the budget only",
			dir: func(t *testing.T) string {
				return writeDir(t, cleanCapture(), map[string][]byte{"pad.bin": make([]byte, capture.MaxDirBytes)})
			},
			wantFound: "over the 1 MiB budget",
			wantKept:  []string{"capture.json", "pad.bin"},
		},
		{
			name: "a file that can't be deleted",
			dir: func(t *testing.T) string {
				c := cleanCapture()
				c.Exchanges[0].Request.Body = []byte(publicKey)
				dir := writeDir(t, c, nil)
				if err := os.Chmod(dir, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
				return dir
			},
			asRoot:    true,
			wantFound: "request body holds an API key",
			wantErr:   "capture.json may hold an API key and can't be deleted",
			wantKept:  []string{"capture.json"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.asRoot && os.Geteuid() == 0 {
				t.Skip("root deletes from a read-only directory")
			}
			dir := tt.dir(t)
			found, deleted, err := capture.Scrub(dir, capture.KeyPatterns(keys))
			switch {
			case tt.wantFound == "" && found != nil:
				t.Errorf("found %v, want nothing", found)
			case tt.wantFound != "" && (found == nil || !strings.Contains(found.Error(), tt.wantFound)):
				t.Errorf("found %v, want %q", found, tt.wantFound)
			}
			if !slices.Equal(deleted, tt.wantDeleted) {
				t.Errorf("deleted %q, want %q", deleted, tt.wantDeleted)
			}
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("error %v, want the directory safe to keep", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Errorf("error %v, want %q", err, tt.wantErr)
			}
			for _, name := range tt.wantKept {
				if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
					t.Errorf("%s: %v, want it kept", name, err)
				}
			}
			for _, name := range tt.wantDeleted {
				if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s: %v, want it deleted", name, err)
				}
			}
		})
	}
}

func TestIsErasure(t *testing.T) {
	for path, want := range map[string]bool{
		"/shared.profiles.v1.ProfilesService/Delete":            true,
		"/shared.profiles.v1.ProfilesService/DeleteDataSubject": true,
		// Other services have a Delete of their own, and other procedures start or end like one.
		"/dashboard.projects.v1.ProjectsService/Delete":           false,
		"/shared.profiles.v1.ProfilesService/GetDeletionRequest":  false,
		"/shared.profiles.v1.ProfilesService/DeleteDataSubjectV2": false,
		"/shared.profiles.v1.ProfilesService/Delete/":             false,
		"shared.profiles.v1.ProfilesService/Delete":               false,
		"/v2/shared.profiles.v1.ProfilesService/Delete":           false,
	} {
		if got := capture.IsErasure(path); got != want {
			t.Errorf("IsErasure(%q) = %v, want %v", path, got, want)
		}
	}
}
