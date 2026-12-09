// Package capture is the format an SDK's traffic is kept in: every request one SDK version sent
// to pug and the answer it got, so a new server can be replayed against them before a release.
// A capture is a directory holding capture.json, with the API keys it was made with replaced by
// placeholders so it can be committed.
package capture

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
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

const (
	captureFile = "capture.json"
	// readableFile is capture.json rendered for review, which shows every body it can decode.
	readableFile = "readable.json"
)

// NewRunID returns a fresh run ID, sdkcheck- and 16 lowercase hex digits: unique enough that one
// run's data never passes for another's on hosted, where every run's data stays.
func NewRunID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails; see crypto/rand.Read
	return "sdkcheck-" + hex.EncodeToString(b)
}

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

// IsErasure reports whether a request to path erases a data subject: the profiles service's
// Delete or DeleteDataSubject, matched whole, since other services have a Delete of their own.
// Each erasure runs mutations on the server's ClickHouse, so only release and backfill runs
// erase.
func IsErasure(path string) bool {
	return path == profilesv1connect.ProfilesServiceDeleteProcedure ||
		path == profilesv1connect.ProfilesServiceDeleteDataSubjectProcedure
}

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
// query, header value or body, a query read decoded too and a body after undoing its encoding
// and inside each compressed stream frame. A query or body that can't be read that way fails
// the check too, and so do a capture.json that can't be loaded and a file that can't be read, a
// link out of dir among them, since git would keep the link rather than what it points at.
// Without capture.json there is no exchange to scan, but every other file still is. The error
// names where a key is, never the key, even where a problem repeats what it found, such as a
// path or an encoding it can't undo.
func CheckDir(dir string, keyPatterns []*regexp.Regexp) error {
	problems := checkDir(dir, keyPatterns)
	for i, p := range problems {
		problems[i] = redact(p, keyPatterns)
	}
	return errors.Join(problems...)
}

// redactedKey replaces a key in a CheckDir problem, or in what a log says.
const redactedKey = "[API key]"

// escapedByte is a percent-encoded byte.
var escapedByte = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

// RedactKeys replaces every match of patterns in s. A key percent-encoded in s, as in a query
// quoted as sent, is replaced too, and s is then given decoded: a server decodes a query before
// it reads a key, so an escaped _ still signs in. The keys pug issues, a prefix and hex digits,
// read the same quoted, so one inside a value s quotes is replaced too.
func RedactKeys(s string, patterns []*regexp.Regexp) string {
	s = replaceAll(s, patterns)
	decoded := escapedByte.ReplaceAllStringFunc(s, func(e string) string {
		b, _ := hex.DecodeString(e[1:])
		return string(b)
	})
	if r := replaceAll(decoded, patterns); r != decoded {
		return r
	}
	return s
}

func replaceAll(s string, patterns []*regexp.Regexp) string {
	for _, p := range patterns {
		s = p.ReplaceAllLiteralString(s, redactedKey)
	}
	return s
}

// redact replaces the keys in err's text (RedactKeys), keeping only that it is ErrKey, since
// what it wraps still holds the key.
func redact(err error, patterns []*regexp.Regexp) error {
	msg := RedactKeys(err.Error(), patterns)
	switch {
	case msg == err.Error():
		return err
	case errors.Is(err, ErrKey):
		return keyProblem{errors.New(msg)}
	default:
		return errors.New(msg)
	}
}

func checkDir(dir string, keyPatterns []*regexp.Regexp) []error {
	c, loadErr := Load(dir)
	root, err := os.OpenRoot(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return []error{fmt.Errorf("check capture: %w", err)}
	case err != nil:
		return []error{keyProblem{fmt.Errorf("check capture: %w", err)}}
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
		// A file that can't be read can't be scanned.
		return []error{keyProblem{fmt.Errorf("check capture %s: %w", dir, err)}}
	}

	var problems []error
	switch {
	case loadErr == nil:
	case errors.Is(loadErr, fs.ErrNotExist):
		problems = append(problems, loadErr) // no exchange to scan, but every other file is
	default:
		problems = append(problems, keyProblem{fmt.Errorf("%w, so its exchanges can't be scanned for an API key", loadErr)})
	}
	if total >= MaxDirBytes {
		problems = append(problems, sizeProblem(dir, total, c))
	}
	var found []error
	if c != nil {
		found = scanExchanges(c, keyPatterns)
	}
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
	return problems
}

// Scrub readies dir to be kept whatever a check found, such as a workflow artifact, which on a
// public repository anyone can download. It runs CheckDir, and when that finds a key or can't
// rule one out, it deletes capture.json and readable.json, the two files an exchange's key can be
// in, and checks again. It returns what CheckDir found first and the files it deleted. Its error
// says dir may still hold a key, from a file it couldn't delete or a key the second check still
// finds: keep dir only when it is nil. A dir that doesn't exist holds nothing to keep.
func Scrub(dir string, keyPatterns []*regexp.Regexp) (found error, deleted []string, err error) {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	found = CheckDir(dir, keyPatterns)
	if !errors.Is(found, ErrKey) {
		return found, nil, nil
	}
	var failed []error
	for _, name := range []string{captureFile, readableFile} {
		switch err := os.Remove(filepath.Join(dir, name)); {
		case err == nil:
			deleted = append(deleted, name)
		case !errors.Is(err, fs.ErrNotExist):
			failed = append(failed, fmt.Errorf("%s may hold an API key and can't be deleted: %w", name, err))
		}
	}
	if len(failed) > 0 {
		return found, deleted, errors.Join(failed...)
	}
	// found already names what holds the key; repeating it here would only add the capture.json
	// this just deleted.
	if again := CheckDir(dir, keyPatterns); errors.Is(again, ErrKey) {
		return found, deleted, fmt.Errorf("%s may still hold an API key outside %s and %s", dir, captureFile, readableFile)
	}
	return found, deleted, nil
}

// ErrKey marks each CheckDir problem that leaves a key in the directory, or may: a key found, or
// something that can't be scanned for one, a body, a capture.json that can't be loaded or a file
// that can't be read. errors.Is finds it in CheckDir's error, whose text it never is.
var ErrKey = errors.New("the capture may hold an API key")

// keyProblem is a problem that is ErrKey and keeps its own message.
type keyProblem struct{ error }

func (keyProblem) Is(target error) bool { return target == ErrKey }

func sizeProblem(dir string, total int, c *Capture) error {
	if c == nil {
		return fmt.Errorf("%s is %d bytes, over the %d MiB budget", dir, total, MaxDirBytes>>20)
	}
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
		// Go's server takes any token as a method, and the proxy records it as sent.
		if matchAny(patterns, []byte(e.Request.Method)) {
			problems = append(problems, fmt.Errorf("%s request method holds an API key", at))
		}
		if matchAny(patterns, []byte(e.Request.Path)) {
			problems = append(problems, fmt.Errorf("%s request path holds an API key", at))
		}
		problems = append(problems, scanQuery(at, e.Request.Query, patterns)...)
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

// scanQuery scans a query as it was sent, and decoded, as the server reads it before it looks
// for a key: a key whose _ a client escaped still signs in, and Redact, which replaces only the
// key as written, leaves it. A query that can't be decoded can't be scanned as the server reads
// it.
func scanQuery(at, query string, patterns []*regexp.Regexp) []error {
	if matchAny(patterns, []byte(query)) {
		return []error{fmt.Errorf("%s request query holds an API key", at)}
	}
	decoded, err := url.QueryUnescape(query)
	switch {
	case err != nil:
		return []error{fmt.Errorf("%s request query can't be decoded to be scanned for an API key", at)}
	case matchAny(patterns, []byte(decoded)):
		return []error{fmt.Errorf("%s request query holds a percent-encoded API key, which the proxy can't redact", at)}
	}
	return nil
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
