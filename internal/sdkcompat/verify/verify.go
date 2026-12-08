// Package verify checks an SDK check run's capture against hosted pug: every request succeeded
// but for the event sent to be refused, what the answers accepted reads back through the hosted
// read API, and the capture holds no key and fits its budget.
package verify

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/expect"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

const (
	modeMain     = "main"
	modeRelease  = "release"
	modeBackfill = "backfill"

	readableFile = "readable.json"

	defaultTimeout = 3 * time.Minute
)

// Options says what Run checks.
type Options struct {
	// Dir holds the capture's capture.json. Run writes the descriptors the capture uses and
	// readable.json beside it.
	Dir string
	// Descriptors is a file holding the SDK's protos as a binary FileDescriptorSet.
	Descriptors string
	// ReadURL is the base URL of the API the read-back goes through.
	ReadURL string
	// Mode is the run's: main for a push to the SDK's main branch, release before a publish, or
	// backfill for a release captured later. Only release and backfill runs may erase.
	Mode string
	// Keys are the CI project's. The read-back sends the private key, and the capture may hold
	// neither.
	Keys capture.Keys
	// Timeout bounds how long the read-back waits for the run's data; 3m when zero.
	Timeout time.Duration
	// HTTPClient makes the read-back's requests; a default client when nil.
	HTTPClient *http.Client
}

// Report is what a check found.
type Report struct {
	Problems []string // each fails the check, and says where
	Notes    []string // what the check left unchecked, and why

	keys capture.Keys // replaced by their placeholders in everything the report shows
}

// Passed reports whether the check found no problem.
func (r *Report) Passed() bool { return len(r.Problems) == 0 }

func (r *Report) problem(format string, args ...any) {
	r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
}

func (r *Report) note(format string, args ...any) {
	r.Notes = append(r.Notes, fmt.Sprintf(format, args...))
}

// Erases reports whether a run in mode may erase: only release and backfill runs do, since each
// erasure runs mutations on hosted's ClickHouse. A mode other than main, release or backfill is
// an error.
func Erases(mode string) (bool, error) {
	switch mode {
	case modeMain:
		return false, nil
	case modeRelease, modeBackfill:
		return true, nil
	}
	return false, fmt.Errorf("mode %q: want main, release or backfill", mode)
}

// Run checks the capture in opt.Dir. An error means the check couldn't be finished, such as a
// capture its descriptors can't decode; the report then holds what was found before it. Once the
// capture has loaded, the directory is checked for keys and size last, whatever the check found,
// since it is kept either way. Every report Run returns replaces opt.Keys in what it shows, and so
// does every error, since a caller renders the report with the capture's exchanges even when Run
// stopped before checking anything, and a path can hold a key.
func Run(ctx context.Context, opt Options) (Report, error) {
	rep := Report{keys: opt.Keys}
	err := rep.run(ctx, opt)
	rep.redact()
	if err != nil {
		if msg := rep.redactor().Replace(err.Error()); msg != err.Error() {
			err = errors.New(msg) // an error may quote a path, or what it refused
		}
	}
	return rep, err
}

func (r *Report) run(ctx context.Context, opt Options) error {
	if _, err := Erases(opt.Mode); err != nil {
		return err
	}
	if opt.Dir == "" || opt.Descriptors == "" || opt.ReadURL == "" || opt.Keys.Private == "" {
		return errors.New("a check needs the capture directory, the descriptors, the read URL and the private key")
	}
	c, err := capture.Load(opt.Dir)
	if err != nil {
		return err
	}
	err = r.check(ctx, opt, c)
	r.checkDir(opt.Dir)
	return err
}

func (r *Report) check(ctx context.Context, opt Options, c *capture.Capture) error {
	reg, err := keepDescriptors(opt.Dir, opt.Descriptors, c)
	if err != nil {
		return err
	}
	readable, err := protoset.Readable(c, reg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(opt.Dir, readableFile), readable, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", readableFile, err)
	}
	out, err := expect.FromCapture(c, reg)
	if err != nil {
		return err
	}
	r.Problems = append(r.Problems, out.Problems...)
	r.Notes = append(r.Notes, out.Notes...)
	if len(out.Accepted) == 0 {
		r.problem("the capture holds no accepted event, so the check shows nothing reads back")
	}
	// Asked, not erased: a main run's proxy answers an erasure itself, so only the request shows.
	// A proxy started for another mode let it through, and this is then what catches it.
	if asked := erasures(c); opt.Mode == modeMain && len(asked) > 0 {
		r.problem("a main run asked to erase, at %s %s; erase only in release and backfill runs, since each erasure runs mutations on hosted's ClickHouse",
			plural(len(asked), "exchange", "exchanges"), strings.Join(asked, ", "))
	}
	return newHosted(opt).readBack(ctx, out, r)
}

// erasures lists the exchanges whose request is an erasure, answered or not.
func erasures(c *capture.Capture) []string {
	var asked []string
	for i, ex := range c.Exchanges {
		if capture.IsErasure(ex.Request.Path) {
			asked = append(asked, strconv.Itoa(i))
		}
	}
	return asked
}

// keepDescriptors saves beside the capture the files of the SDK's descriptor set that its
// procedures use, and returns a registry of what it saved, so the capture is checked with what
// is kept.
func keepDescriptors(dir, path string, c *capture.Capture) (*protoset.Registry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read descriptors: %w", err)
	}
	var full descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(b, &full); err != nil {
		return nil, fmt.Errorf("read descriptors %s: %w", path, err)
	}
	set, err := protoset.Prune(&full, protoset.Procedures(c))
	if err != nil {
		return nil, fmt.Errorf("descriptors %s: %w", path, err)
	}
	if err := protoset.Save(dir, set); err != nil {
		return nil, err
	}
	return protoset.Load(dir)
}

// checkDir scrubs the directory, which is uploaded whatever the result: a key, or what may hide
// one, takes capture.json and readable.json with it, the two files an exchange's key can be in.
func (r *Report) checkDir(dir string) {
	found, deleted, err := capture.Scrub(dir, capture.KeyPatterns(r.keys))
	r.problems(found)
	if len(deleted) > 0 {
		kept := ", so the directory keeps no API key"
		if err != nil {
			kept = ""
		}
		r.note("%s %s deleted%s", strings.Join(deleted, " and "), plural(len(deleted), "was", "were"), kept)
	}
	r.problems(err)
}

// problems adds each of err's joined errors as a problem, or err itself when it joins none.
func (r *Report) problems(err error) {
	if err == nil {
		return
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		r.Problems = append(r.Problems, err.Error())
		return
	}
	for _, e := range joined.Unwrap() {
		r.Problems = append(r.Problems, e.Error())
	}
}

func (r *Report) redact() {
	rep := r.redactor()
	for i := range r.Problems {
		r.Problems[i] = rep.Replace(r.Problems[i])
	}
	for i := range r.Notes {
		r.Notes[i] = rep.Replace(r.Notes[i])
	}
}

// redactor replaces each of the report's keys with its placeholder. A report shown in a job
// summary is public wherever the SDK repo is.
func (r *Report) redactor() *strings.Replacer {
	var oldnew []string
	if r.keys.Public != "" {
		oldnew = append(oldnew, r.keys.Public, capture.PublicKeyPlaceholder)
	}
	if r.keys.Private != "" {
		oldnew = append(oldnew, r.keys.Private, capture.PrivateKeyPlaceholder)
	}
	return strings.NewReplacer(oldnew...)
}

// Markdown renders the report for a job summary: the result, the problems, the notes, then a
// line per exchange.
func (r *Report) Markdown(c *capture.Capture) string {
	var b strings.Builder
	result := "passed"
	if !r.Passed() {
		result = "failed"
	}
	fmt.Fprintf(&b, "## %s %s: %s\n", c.SDK, c.Version, result)
	if c.RunID != "" {
		fmt.Fprintf(&b, "\nRun `%s` against %s.\n", c.RunID, c.Server.URL)
	}
	section(&b, "Problems", r.Problems)
	section(&b, "Notes", r.Notes)
	b.WriteString("\n| # | Method | Path | Status | Code |\n| --: | --- | --- | --: | --- |\n")
	for i, e := range c.Exchanges {
		code := cmp.Or(capture.Code(e.Response.Status, e.Response.Header, e.Response.Body), "ok")
		fmt.Fprintf(&b, "| %d | %s | `%s` | %d | %s |\n", i, e.Request.Method, e.Request.Path, e.Response.Status, code)
	}
	return r.redactor().Replace(b.String())
}

func section(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "\n**%s**\n\n", title)
	for _, it := range items {
		fmt.Fprintf(b, "- %s\n", strings.ReplaceAll(it, "\n", " "))
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
