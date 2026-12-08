// Package capture is the format an SDK's traffic is kept in: every request one SDK version sent
// to pug and the answer it got, so a new server can be replayed against them before a release.
// A capture is a directory holding capture.json, with the API keys it was made with replaced by
// placeholders so it can be committed.
package capture

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// Format is the capture.json format this package reads and writes.
	Format = 1
	// MaxDirBytes bounds a capture directory: everything in it must stay under it.
	MaxDirBytes = 1 << 20

	PublicKeyPlaceholder  = "{{public_key}}"
	PrivateKeyPlaceholder = "{{private_key}}"

	// RunProperty is the event property that tags everything one capture run sent.
	RunProperty = "sdkcheck_run"
	// ExpectProperty marks an event the run expects pug to refuse; its value is "refused".
	ExpectProperty = "sdkcheck_expect"
)

const captureFile = "capture.json"

// Capture is one SDK version's traffic.
type Capture struct {
	Format      int       `json:"format"`
	SDK         string    `json:"sdk"`
	Version     string    `json:"version"`
	ProtoCommit string    `json:"proto_commit"`
	CapturedAt  time.Time `json:"captured_at"` // when the proxy stopped
	Server      Server    `json:"server"`
	RunID       string    `json:"run_id"`
	// Requires is each proto package's minor version the SDK said it needs.
	Requires  map[string]uint32 `json:"requires,omitempty"`
	Exchanges []Exchange        `json:"exchanges"`
}

// Server is the server a capture was made against.
type Server struct {
	URL     string `json:"url"`
	Version string `json:"version,omitempty"`
}

// Exchange is one request and the answer it got.
type Exchange struct {
	Request  Request  `json:"request"`
	Response Response `json:"response"`
}

type Request struct {
	Method string      `json:"method"`
	Path   string      `json:"path"`
	Query  string      `json:"query,omitempty"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body,omitempty"`
}

type Response struct {
	Status int         `json:"status"`
	Code   string      `json:"code,omitempty"` // the Connect code, "" on success
	Header http.Header `json:"header"`
	Body   []byte      `json:"body,omitempty"`
}

// Keys are the API keys a capture was made with, or is replayed with.
type Keys struct{ Public, Private string }

// KeyShape matches anything shaped like a pug API key, for a scan that doesn't know which keys
// a capture was made with.
var KeyShape = regexp.MustCompile(`(pub|prv)_[0-9a-f]{20}`)

// Load reads dir/capture.json.
func Load(dir string) (*Capture, error) {
	path := filepath.Join(dir, captureFile)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("load capture: %w", err)
	}
	var c Capture
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("load capture %s: %w", path, err)
	}
	if c.Format != Format {
		return nil, fmt.Errorf("%s is capture format %d; this tool reads format %d", path, c.Format, Format)
	}
	return &c, nil
}

// Write writes c to dir/capture.json, indented and ending in a newline. HTML characters are not
// escaped, so a query reads in review as it was sent.
func (c *Capture) Write(dir string) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(c); err != nil {
		return fmt.Errorf("encode capture: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, captureFile), buf.Bytes(), 0o600); err != nil {
		return fmt.Errorf("write capture: %w", err)
	}
	return nil
}

// Redact replaces the keys in every request's header values and query with their placeholders.
// A key anywhere else, such as a body, stays, and CheckDir refuses the capture.
func Redact(c *Capture, k Keys) {
	r := replacer(k.Public, PublicKeyPlaceholder, k.Private, PrivateKeyPlaceholder)
	for i := range c.Exchanges {
		req := &c.Exchanges[i].Request
		req.Query = r.Replace(req.Query)
		req.Header = replaceHeader(req.Header, r)
	}
}

// Fill returns r with its placeholders replaced by keys, leaving r's own header as it was.
func Fill(r Request, k Keys) Request {
	rep := replacer(PublicKeyPlaceholder, k.Public, PrivateKeyPlaceholder, k.Private)
	r.Query = rep.Replace(r.Query)
	r.Header = replaceHeader(r.Header, rep)
	return r
}

// replacer replaces each old with its new, skipping a pair with either side empty: an empty old
// would match between every two characters, and an empty new would send no key at all.
func replacer(oldnew ...string) *strings.Replacer {
	var pairs []string
	for i := 0; i+1 < len(oldnew); i += 2 {
		if oldnew[i] != "" && oldnew[i+1] != "" {
			pairs = append(pairs, oldnew[i], oldnew[i+1])
		}
	}
	return strings.NewReplacer(pairs...)
}

func replaceHeader(h http.Header, r *strings.Replacer) http.Header {
	if h == nil {
		return nil
	}
	out := make(http.Header, len(h))
	for name, vs := range h {
		replaced := make([]string, len(vs))
		for i, v := range vs {
			replaced[i] = r.Replace(v)
		}
		out[name] = replaced
	}
	return out
}

// KeyPatterns matches the exact keys a capture was made with. An empty key matches nothing.
func KeyPatterns(k Keys) []*regexp.Regexp {
	var ps []*regexp.Regexp
	for _, key := range []string{k.Public, k.Private} {
		if key != "" {
			ps = append(ps, regexp.MustCompile(regexp.QuoteMeta(key)))
		}
	}
	return ps
}

// CheckDir checks a capture directory before it is kept. Everything in it must stay under
// MaxDirBytes, and nothing may match keyPatterns: no file's bytes, and no exchange's path,
// query, header value or body, a body read after undoing its encoding and inside each
// compressed stream frame. A body that can't be read that way fails the check too, and so does
// a link out of dir, since git would keep the link rather than what it points at. The error
// names where a key is, never the key.
func CheckDir(dir string, keyPatterns []*regexp.Regexp) error {
	c, err := Load(dir)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("check capture: %w", err)
	}
	defer root.Close()
	type file struct {
		name string
		data []byte
	}
	var files []file
	total := 0
	fsys := root.FS()
	err = fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		files = append(files, file{name, b})
		total += len(b)
		return nil
	})
	if err != nil {
		return fmt.Errorf("check capture %s: %w", dir, err)
	}

	var problems []error
	if total >= MaxDirBytes {
		problems = append(problems, sizeProblem(dir, total, c))
	}
	found := scanExchanges(c, keyPatterns)
	for _, p := range found {
		problems = append(problems, keyProblem{p})
	}
	for _, f := range files {
		// A key in an exchange is already named more precisely than "capture.json".
		if f.name == captureFile && len(found) > 0 {
			continue
		}
		if matchAny(keyPatterns, f.data) {
			problems = append(problems, keyProblem{fmt.Errorf("%s holds an API key", f.name)})
		}
	}
	return errors.Join(problems...)
}

// ErrKey marks each CheckDir problem that leaves a key in the directory, or may: a key found, or
// a body that can't be scanned for one. errors.Is finds it in CheckDir's error, whose text it
// never is.
var ErrKey = errors.New("the capture may hold an API key")

// keyProblem is a problem that is ErrKey and keeps its own message.
type keyProblem struct{ error }

func (keyProblem) Is(target error) bool { return target == ErrKey }

func sizeProblem(dir string, total int, c *Capture) error {
	type sized struct{ i, n int }
	var ss []sized
	for i, e := range c.Exchanges {
		b, err := json.Marshal(e)
		if err != nil {
			return fmt.Errorf("measure exchange %d: %w", i, err)
		}
		ss = append(ss, sized{i, len(b)})
	}
	slices.SortStableFunc(ss, func(a, b sized) int { return b.n - a.n })
	var largest []string
	for _, s := range ss[:min(3, len(ss))] {
		req := c.Exchanges[s.i].Request
		largest = append(largest, fmt.Sprintf("exchange %d (%s %s) %d bytes", s.i, req.Method, req.Path, s.n))
	}
	return fmt.Errorf("%s is %d bytes, over the %d MiB budget; largest: %s",
		dir, total, MaxDirBytes>>20, strings.Join(largest, ", "))
}

func scanExchanges(c *Capture, patterns []*regexp.Regexp) []error {
	if len(patterns) == 0 {
		return nil
	}
	var problems []error
	for i, e := range c.Exchanges {
		at := fmt.Sprintf("%s: exchange %d", captureFile, i)
		if matchAny(patterns, []byte(e.Request.Path)) {
			problems = append(problems, fmt.Errorf("%s request path holds an API key", at))
		}
		if matchAny(patterns, []byte(e.Request.Query)) {
			problems = append(problems, fmt.Errorf("%s request query holds an API key", at))
		}
		problems = append(problems, scanHeader(at+" request", e.Request.Header, patterns)...)
		problems = append(problems, scanHeader(at+" response", e.Response.Header, patterns)...)
		if err := scanBody(e.Request.Header, e.Request.Body, patterns); err != nil {
			problems = append(problems, fmt.Errorf("%s request body %w", at, err))
		}
		if err := scanBody(e.Response.Header, e.Response.Body, patterns); err != nil {
			problems = append(problems, fmt.Errorf("%s response body %w", at, err))
		}
	}
	return problems
}

func scanHeader(at string, h http.Header, patterns []*regexp.Regexp) []error {
	var problems []error
	for _, name := range slices.Sorted(maps.Keys(h)) {
		for _, v := range h[name] {
			if matchAny(patterns, []byte(v)) {
				problems = append(problems, fmt.Errorf("%s header %s holds an API key", at, name))
				break
			}
		}
	}
	return problems
}

func scanBody(h http.Header, body []byte, patterns []*regexp.Regexp) error {
	b, err := DecodeBody(h, body)
	if err != nil {
		return fmt.Errorf("can't be scanned for keys: %w", err)
	}
	if matchAny(patterns, b) {
		return errors.New("holds an API key")
	}
	if !IsStream(h) {
		return nil
	}
	es, err := SplitEnvelopes(b)
	if err != nil {
		return fmt.Errorf("can't be scanned for keys: %w", err)
	}
	for i, e := range es {
		if e.Flags&FlagCompressed == 0 {
			continue // its bytes were scanned with the body's
		}
		data, err := Decompress(h.Get("Connect-Content-Encoding"), e.Data)
		if err != nil {
			return fmt.Errorf("frame %d can't be scanned for keys: %w", i, err)
		}
		if matchAny(patterns, data) {
			return fmt.Errorf("frame %d holds an API key", i)
		}
	}
	return nil
}

func matchAny(patterns []*regexp.Regexp, b []byte) bool {
	for _, p := range patterns {
		if p.Match(b) {
			return true
		}
	}
	return false
}
