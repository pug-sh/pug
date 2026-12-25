// Package verify checks an SDK check run's capture against hosted pug: every request succeeded
// but for the event sent to be refused, what the answers accepted reads back through the hosted
// read API, and the capture holds no key and fits its budget.
package verify

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/checkcompat"
	"github.com/pug-sh/pug/internal/sdkcompat/expect"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

const (
	modeMain     = "main"
	modeRelease  = "release"
	modeBackfill = "backfill"

	readableFile = "readable.json"

	defaultTimeout = 3 * time.Minute
	// defaultErasureTimeout leaves hosted minutes to complete an erasure, which it does after
	// answering the request for it.
	defaultErasureTimeout = 20 * time.Minute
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
	// ErasureTimeout bounds how long a release or backfill run waits, before the read-back, for
	// each erasure it asked for to complete; 20m when zero. Until an erasure completes, the
	// profile's events still read back.
	ErasureTimeout time.Duration
	// HTTPClient makes the read-back's requests; a default client when nil.
	HTTPClient *http.Client
	// HostedBehind is what it does to the check when hosted is behind, its CheckCompatibility
	// answer making the SDK hold a package it requires: warn, a warning that passes, or fail.
	// Empty warns in a main run and fails in any other.
	HostedBehind string
}

// Report is what a check found.
type Report struct {
	Problems []string // each fails the check, and says where
	Notes    []string // what the check left unchecked, and why
	Warnings []string // what passes but needs saying in the job, such as hosted being behind; each is a note too

	// HostedBehind says hosted's CheckCompatibility answer made the SDK hold a package it requires
	// until hosted serves it, so nothing was read back.
	HostedBehind bool
	// ServerVersion is the server_version of hosted's CheckCompatibility answer, if it gave one.
	ServerVersion string

	keys       capture.Keys // replaced by their placeholders in everything the report shows
	warnBehind bool         // hosted being behind is a warning, not a problem
}

// Passed reports whether the check found no problem.
func (r *Report) Passed() bool { return len(r.Problems) == 0 }

func (r *Report) problem(format string, args ...any) {
	r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
}

func (r *Report) note(format string, args ...any) {
	r.Notes = append(r.Notes, fmt.Sprintf(format, args...))
}

func (r *Report) warning(msg string) {
	r.Warnings = append(r.Warnings, msg)
	r.Notes = append(r.Notes, msg)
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
	switch opt.HostedBehind {
	case "":
		r.warnBehind = opt.Mode == modeMain
	case "warn", "fail":
		r.warnBehind = opt.HostedBehind == "warn"
	default:
		return fmt.Errorf("hosted-behind %q: want warn or fail", opt.HostedBehind)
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
	held, err := r.checkCompatibility(opt.Dir, c, reg)
	if err != nil {
		return err
	}
	out, err := expect.FromCapture(c, reg)
	if err != nil {
		return err
	}
	r.Problems = append(r.Problems, out.Problems...)
	if held {
		// What the SDK held may never have reached hosted, so nothing is read back.
		r.checkErasures(opt.Mode, c)
		return nil
	}
	r.Notes = append(r.Notes, out.Notes...)
	if len(out.Accepted) == 0 {
		r.problem("the capture holds no accepted event, so the check shows nothing reads back")
	}
	r.checkErasures(opt.Mode, c)
	h := newHosted(opt)
	// In a main run an erasure is a problem already, and waiting for it could take the whole
	// erasure timeout.
	if erases, _ := Erases(opt.Mode); erases {
		err := h.waitErasures(ctx, out.Erased, cmp.Or(opt.ErasureTimeout, defaultErasureTimeout), r)
		if errors.Is(err, errChallenged) {
			return nil // reported, and the read-back would be challenged too
		}
		if err != nil {
			return err
		}
	}
	return h.readBack(ctx, out, r)
}

// checkErasures fails a main run that asked to erase. Asked, not erased: a main run's proxy
// answers an erasure itself, so only the request shows. A proxy started for another mode let it
// through, and this is then what catches it.
func (r *Report) checkErasures(mode string, c *capture.Capture) {
	if asked := erasures(c); mode == modeMain && len(asked) > 0 {
		r.problem("a main run asked to erase, at %s %s; erase only in release and backfill runs, since each erasure runs mutations on hosted's ClickHouse",
			plural(len(asked), "exchange", "exchanges"), strings.Join(asked, ", "))
	}
}

// checkCompatibility reads what the SDK asked CheckCompatibility and what hosted answered: it
// fills the capture's requires and server version, writing capture.json back to dir, and judges
// each answer the SDK acted on as the SDK does. held says the SDK held a package it requires,
// since then it sent nothing that needs it.
func (r *Report) checkCompatibility(dir string, c *capture.Capture, reg *protoset.Registry) (held bool, err error) {
	var asks []int
	for i, ex := range c.Exchanges {
		// A browser's CORS preflight asks nothing; the POST or GET it clears does.
		if ex.Request.Path == checkcompat.Path && ex.Request.Method != http.MethodOptions {
			asks = append(asks, i)
		}
	}
	if len(asks) == 0 {
		return false, nil // an SDK from before CheckCompatibility
	}
	m, err := reg.Method(checkcompat.Path)
	if err != nil {
		return false, err
	}
	host, sdk := hostName(c.Server.URL), c.SDK+" "+c.Version
	var behind, forGood []string // each once, however many answers say it
	var firstRequired map[string]int32
	first := -1
	acted, answered := false, false // answered: with a success, whose version the capture keeps
	for _, i := range asks {
		ex := c.Exchanges[i]
		req, err := one(reg.Request(m, ex.Request))
		if err != nil {
			return false, fmt.Errorf("exchange %d: %w", i, err)
		}
		required, err := checkcompat.Requires(req)
		if err != nil {
			return false, fmt.Errorf("exchange %d: %w", i, err)
		}
		if first < 0 {
			first, firstRequired = i, required
			c.Requires = r.keepRequires(i, required)
		} else if !maps.Equal(required, firstRequired) {
			r.note("exchange %d asked CheckCompatibility for other minors than exchange %d did; requires keeps exchange %d's", i, first, first)
		}
		switch capture.Code(ex.Response.Status, ex.Response.Header, ex.Response.Body) {
		case "":
			resp, err := one(reg.Response(m, ex.Response))
			if err != nil {
				return false, fmt.Errorf("exchange %d: %w", i, err)
			}
			pkgs, version, err := checkcompat.Answer(resp)
			if err != nil {
				return false, fmt.Errorf("exchange %d: %w", i, err)
			}
			if !answered {
				c.Server.Version, r.ServerVersion = version, version
			}
			acted, answered = true, true
			at := host
			if version != "" {
				at += " (" + version + ")"
			}
			for _, name := range slices.Sorted(maps.Keys(required)) {
				need := required[name]
				p, listed := pkgs[name]
				switch checkcompat.Judge(need, p, listed) {
				case checkcompat.Runs: // nothing held
				case checkcompat.Older:
					if listed {
						behind = addOnce(behind, fmt.Sprintf("%s minor %d needed, %s serves %d", name, need, at, p.Minor))
					} else {
						behind = addOnce(behind, fmt.Sprintf("%s minor %d needed, %s doesn't serve it", name, need, at))
					}
				case checkcompat.Disabled:
					behind = addOnce(behind, fmt.Sprintf("%s minor %d needed, %s has it turned off", name, need, at))
				case checkcompat.Removed:
					forGood = addOnce(forGood, fmt.Sprintf("%s no longer serves %s, which %s requires at minor %d", at, name, sdk, need))
				case checkcompat.Unknown:
					forGood = addOnce(forGood, fmt.Sprintf("%s marks %s with status %d, which %s doesn't know", at, name, p.Status, sdk))
				}
			}
		case "unimplemented": // a server from before CheckCompatibility: the SDK holds everything
			acted = true
			behind = addOnce(behind, "CheckCompatibility needed, "+host+" doesn't serve it")
		}
	}
	if !acted {
		forGood = append(forGood, fmt.Sprintf("hosted never answered CheckCompatibility with a success (%s %s), so the SDK held everything",
			plural(len(asks), "exchange", "exchanges"), joinInts(asks)))
	}
	for _, msg := range forGood {
		r.problem("%s", msg)
	}
	for _, msg := range behind {
		if r.warnBehind {
			r.warning(msg)
		} else {
			r.problem("%s", msg)
		}
	}
	r.HostedBehind = len(behind) > 0
	if err := c.Write(dir); err != nil {
		return false, err
	}
	return len(behind) > 0 || len(forGood) > 0, nil
}

// keepRequires is what capture.json's requires can hold of required, the minors exchange i asked
// for: a negative minor is left out, with a note.
func (r *Report) keepRequires(i int, required map[string]int32) map[string]uint32 {
	var kept map[string]uint32
	for _, name := range slices.Sorted(maps.Keys(required)) {
		if minor := required[name]; minor < 0 {
			r.note("exchange %d asked CheckCompatibility for %s at minor %d, which requires can't hold, so it is left out", i, name, minor)
		} else {
			if kept == nil {
				kept = map[string]uint32{}
			}
			kept[name] = uint32(minor)
		}
	}
	return kept
}

// one is the single message of a unary exchange's request or answer.
func one(msgs []*dynamicpb.Message, err error) (protoreflect.Message, error) {
	if err != nil {
		return nil, err
	}
	if len(msgs) != 1 {
		return nil, fmt.Errorf("%d messages where CheckCompatibility has one", len(msgs))
	}
	return msgs[0], nil
}

// hostName is the host of the server a capture was made against, as a message names it.
func hostName(server string) string {
	if u, err := url.Parse(server); err == nil && u.Host != "" {
		return u.Host
	}
	return cmp.Or(server, "hosted")
}

func addOnce(msgs []string, msg string) []string {
	if slices.Contains(msgs, msg) {
		return msgs
	}
	return append(msgs, msg)
}

func joinInts(ns []int) string {
	s := make([]string, len(ns))
	for i, n := range ns {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ", ")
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
	for i := range r.Warnings {
		r.Warnings[i] = rep.Replace(r.Warnings[i])
	}
	r.ServerVersion = rep.Replace(r.ServerVersion)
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
		server := c.Server.URL
		if r.ServerVersion != "" {
			server += " (" + r.ServerVersion + ")"
		}
		fmt.Fprintf(&b, "\nRun `%s` against %s.\n", c.RunID, server)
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
