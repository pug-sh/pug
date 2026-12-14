// Command sdkcheck is the capture proxy and the verifier an SDK's check workflow runs around its
// check script: the proxy records what the SDK sends hosted pug, and verify checks the capture.
// See docs/architecture/sdk-compat.md.
package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
	"github.com/pug-sh/pug/internal/sdkcompat/proxy"
	"github.com/pug-sh/pug/internal/sdkcompat/verify"
	"github.com/pug-sh/pug/internal/slogx"
)

const usage = `usage:
  sdkcheck runid
  sdkcheck proxy --dir D --sdk S --version V --proto-commit C --run-id R --mode main|release|backfill
                 [--upstream URL] [--listen ADDR]
                  (in a main run, answers an erasure itself instead of forwarding it)
  sdkcheck verify --dir D --descriptors F --mode main|release|backfill [--read-url URL] [--timeout 3m]
                  [--erasure-timeout 20m]
                  (the read-back goes to the server the capture was made against, unless --read-url;
                  a release or backfill run first waits for each erasure it asked for to complete)
  sdkcheck readable --dir D
  sdkcheck scrub --dir D
                  (deletes capture.json and readable.json when they may hold a key, and exits 0
                  only when D is safe to keep)

proxy, verify and scrub read the CI project's keys from PUG_CHECK_PUBLIC_KEY and
PUG_CHECK_PRIVATE_KEY.
`

// Exit codes.
const (
	exitOK     = 0
	exitFailed = 1 // a check failed, or a command couldn't finish
	exitUsage  = 2
)

// shutdownLimit bounds how long the proxy waits, once signaled, for requests still in flight.
const shutdownLimit = 20 * time.Second

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run runs the subcommand args name and returns the exit code. Logs go to stderr; only verify's
// report goes to stdout.
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	log := slog.New(slog.NewTextHandler(stderr, nil))
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	switch args[0] {
	case "runid":
		if len(args) > 1 {
			fmt.Fprint(stderr, usage)
			return exitUsage
		}
		fmt.Fprintln(stdout, capture.NewRunID())
		return exitOK
	case "proxy":
		return runProxy(ctx, log, args[1:], getenv, stderr)
	case "verify":
		return runVerify(ctx, log, args[1:], getenv, stdout, stderr)
	case "readable":
		return runReadable(ctx, log, args[1:], stderr)
	case "scrub":
		return runScrub(ctx, log, args[1:], getenv, stderr)
	default:
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
}

// flags returns a flag set for a subcommand that prints the usage on a bad flag.
func flags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("sdkcheck "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fmt.Fprintf(stderr, "\nsdkcheck %s flags:\n", name)
		fs.PrintDefaults()
	}
	return fs
}

// parse parses args and checks that each flag required names was given a value. It reports what
// is wrong and returns false.
func parse(ctx context.Context, log *slog.Logger, fs *flag.FlagSet, args []string, required ...string) bool {
	if err := fs.Parse(args); err != nil {
		return false
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return false
	}
	var missing []string
	for _, name := range required {
		if fs.Lookup(name).Value.String() == "" {
			missing = append(missing, "--"+name)
		}
	}
	if len(missing) > 0 {
		log.ErrorContext(ctx, fs.Name()+" needs "+list(missing))
		return false
	}
	return true
}

// keys reads the CI project's keys from the environment. Both are needed: the proxy redacts
// them, and verify reads back with the private one and checks the capture holds neither.
func keys(ctx context.Context, log *slog.Logger, getenv func(string) string) (capture.Keys, bool) {
	k := capture.Keys{Public: getenv("PUG_CHECK_PUBLIC_KEY"), Private: getenv("PUG_CHECK_PRIVATE_KEY")}
	if k.Public == "" || k.Private == "" {
		log.ErrorContext(ctx, "set both PUG_CHECK_PUBLIC_KEY and PUG_CHECK_PRIVATE_KEY")
		return capture.Keys{}, false
	}
	return k, true
}

// runProxy forwards to the upstream and records every exchange until the process is signaled,
// then writes the capture.
func runProxy(ctx context.Context, log *slog.Logger, args []string, getenv func(string) string, stderr io.Writer) int {
	fs := flags("proxy", stderr)
	dir := fs.String("dir", "", "the directory to write capture.json to; made if missing")
	sdk := fs.String("sdk", "", "the SDK's repository name, such as sdk-go")
	version := fs.String("version", "", "the SDK version under check; a leading v is dropped")
	protoCommit := fs.String("proto-commit", "", "the BSR commit of pug's protos the SDK is generated from")
	runID := fs.String("run-id", "", "the run ID the check script tags its data with, from sdkcheck runid")
	mode := fs.String("mode", "", "main, release or backfill; in a main run the proxy answers an erasure itself instead of forwarding it")
	upstream := fs.String("upstream", "https://api.pugs.dev", "the server to forward to")
	listen := fs.String("listen", "127.0.0.1:8787", "the address to listen on")
	if !parse(ctx, log, fs, args, "dir", "sdk", "version", "proto-commit", "run-id", "mode") {
		return exitUsage
	}
	erase, err := verify.Erases(*mode)
	if err != nil {
		log.ErrorContext(ctx, "sdkcheck proxy", slogx.Error(err))
		return exitUsage
	}
	k, ok := keys(ctx, log, getenv)
	if !ok {
		return exitUsage
	}
	u, err := url.Parse(*upstream)
	if err != nil {
		log.ErrorContext(ctx, "sdkcheck proxy: read --upstream", slogx.Error(err))
		return exitUsage
	}
	px, err := proxy.New(proxy.Config{
		Upstream:    u,
		SDK:         *sdk,
		Version:     strings.TrimPrefix(*version, "v"),
		ProtoCommit: *protoCommit,
		RunID:       *runID,
		Keys:        k,
		Erase:       erase,
	})
	if err != nil {
		log.ErrorContext(ctx, "sdkcheck proxy: start", slogx.Error(err))
		return exitUsage
	}
	// Only the runner's user reads it: until verify or scrub has run, it may hold a key.
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		log.ErrorContext(ctx, "sdkcheck proxy: make the capture directory", slogx.Error(err))
		return exitFailed
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", *listen)
	if err != nil {
		log.ErrorContext(ctx, "sdkcheck proxy: listen", slogx.Error(err))
		return exitFailed
	}
	srv := &http.Server{Handler: px, ReadHeaderTimeout: 30 * time.Second}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	log.InfoContext(ctx, "sdkcheck proxy: listening", slog.String("addr", ln.Addr().String()), slog.String("upstream", u.String()))

	select {
	case <-ctx.Done():
	case err := <-served:
		log.ErrorContext(ctx, "sdkcheck proxy: serve", slogx.Error(err))
		return exitFailed
	}
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownLimit)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		// Write what was recorded anyway: verify names an exchange left unanswered.
		log.WarnContext(ctx, "sdkcheck proxy: requests still in flight at shutdown", slogx.Error(err))
	}
	c := px.Capture(time.Now())
	if err := c.Write(*dir); err != nil {
		log.ErrorContext(ctx, "sdkcheck proxy: write the capture", slogx.Error(err))
		return exitFailed
	}
	log.InfoContext(ctx, "sdkcheck proxy: wrote the capture",
		slog.String("path", filepath.Join(*dir, "capture.json")), slog.Int("exchanges", len(c.Exchanges)))
	return exitOK
}

// runVerify checks a capture and prints the report to stdout, and to the job summary when
// GITHUB_STEP_SUMMARY names one. It exits 1 on any problem.
func runVerify(ctx context.Context, log *slog.Logger, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flags("verify", stderr)
	dir := fs.String("dir", "", "the capture directory")
	descriptors := fs.String("descriptors", "", "the SDK's protos as a binary FileDescriptorSet, as buf build -o writes it")
	mode := fs.String("mode", "", "main, release or backfill; only release and backfill runs may erase")
	readURL := fs.String("read-url", "", "the API the read-back goes through; the server the capture was made against when empty")
	timeout := fs.Duration("timeout", 3*time.Minute, "how long the read-back waits for the run's data")
	erasureTimeout := fs.Duration("erasure-timeout", 20*time.Minute, "how long a release or backfill run waits, before the read-back, for each erasure it asked for to complete")
	hostedBehind := fs.String("hosted-behind", "", "warn or fail when hosted is behind, its CheckCompatibility answer making the SDK hold a package it requires; when empty, a main run warns and any other fails")
	if !parse(ctx, log, fs, args, "dir", "descriptors", "mode") {
		return exitUsage
	}
	if *hostedBehind != "" && *hostedBehind != "warn" && *hostedBehind != "fail" {
		log.ErrorContext(ctx, "sdkcheck verify: --hosted-behind is warn or fail", slog.String("hosted-behind", *hostedBehind))
		return exitUsage
	}
	k, ok := keys(ctx, log, getenv)
	if !ok {
		return exitUsage
	}
	// Loaded before the check, which deletes capture.json when it may hold a key; the report's
	// table still lists the exchanges, with the keys replaced.
	c, err := capture.Load(*dir)
	if err != nil {
		log.ErrorContext(ctx, "sdkcheck verify", slogx.Error(err))
		return exitFailed
	}
	rep, err := verify.Run(ctx, verify.Options{
		Dir:            *dir,
		Descriptors:    *descriptors,
		ReadURL:        cmp.Or(*readURL, c.Server.URL),
		Mode:           *mode,
		Keys:           k,
		Timeout:        *timeout,
		ErasureTimeout: *erasureTimeout,
		HostedBehind:   *hostedBehind,
	})
	if err != nil {
		rep.Problems = append(rep.Problems, "the check couldn't finish: "+err.Error())
	}
	md := rep.Markdown(c)
	// The report holds text from hosted, such as its version, so under Actions it prints with
	// workflow commands stopped. The token that starts them again is new each run, so the report
	// can't hold it.
	if getenv("GITHUB_ACTIONS") == "true" {
		token := stopToken()
		fmt.Fprintf(stdout, "::stop-commands::%s\n%s::%s::\n", token, md, token)
	} else {
		fmt.Fprint(stdout, md)
	}
	for _, w := range rep.Warnings {
		fmt.Fprintf(stdout, "::warning::%s\n", workflowData(w))
	}
	if path := getenv("GITHUB_STEP_SUMMARY"); path != "" {
		if err := appendFile(path, md); err != nil {
			log.ErrorContext(ctx, "sdkcheck verify: write the job summary", slogx.Error(err))
			return exitFailed
		}
	}
	// The finish action's last step excuses a failed check script when hosted is behind.
	if path := getenv("GITHUB_OUTPUT"); path != "" {
		if err := appendFile(path, fmt.Sprintf("hosted-behind=%t\n", rep.HostedBehind)); err != nil {
			log.ErrorContext(ctx, "sdkcheck verify: write the step's outputs", slogx.Error(err))
			return exitFailed
		}
	}
	if !rep.Passed() {
		return exitFailed
	}
	return exitOK
}

// stopToken is a new token for ::stop-commands::, 16 random bytes in hex. rand.Read never returns
// an error; it crashes the program instead.
func stopToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// workflowData escapes s as a workflow command's data, which a line break would end.
func workflowData(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

// runScrub readies a capture directory to be kept, such as uploaded as a workflow artifact,
// whatever ran before it, a verify step that never ran included: when CheckDir finds a key or
// can't rule one out, capture.json and readable.json are deleted. It exits 0 only when the
// directory is safe to keep, so the step that keeps it can be gated on this one.
func runScrub(ctx context.Context, log *slog.Logger, args []string, getenv func(string) string, stderr io.Writer) int {
	fs := flags("scrub", stderr)
	dir := fs.String("dir", "", "the capture directory")
	if !parse(ctx, log, fs, args, "dir") {
		return exitUsage
	}
	k, ok := keys(ctx, log, getenv)
	if !ok {
		return exitUsage
	}
	found, deleted, err := capture.Scrub(*dir, capture.KeyPatterns(k))
	for _, e := range unjoin(found) {
		if errors.Is(e, capture.ErrKey) {
			log.WarnContext(ctx, "sdkcheck scrub: may hold an API key", "where", e.Error())
		}
	}
	if len(deleted) > 0 {
		log.WarnContext(ctx, "sdkcheck scrub: deleted what may hold an API key", "dir", *dir, "deleted", strings.Join(deleted, ","))
	}
	if err != nil {
		log.ErrorContext(ctx, "sdkcheck scrub: keep none of it", slogx.Error(err))
		return exitFailed
	}
	log.InfoContext(ctx, "sdkcheck scrub: safe to keep", "dir", *dir)
	return exitOK
}

// unjoin returns err's joined errors, or err alone when it joins none.
func unjoin(err error) []error {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		return joined.Unwrap()
	}
	return []error{err}
}

// runReadable writes readable.json beside a capture and the descriptors kept with it.
func runReadable(ctx context.Context, log *slog.Logger, args []string, stderr io.Writer) int {
	fs := flags("readable", stderr)
	dir := fs.String("dir", "", "a capture directory holding capture.json and descriptors.binpb.gz")
	if !parse(ctx, log, fs, args, "dir") {
		return exitUsage
	}
	if err := writeReadable(*dir); err != nil {
		log.ErrorContext(ctx, "sdkcheck readable", slogx.Error(err))
		return exitFailed
	}
	return exitOK
}

func writeReadable(dir string) error {
	c, err := capture.Load(dir)
	if err != nil {
		return err
	}
	reg, err := protoset.Load(dir)
	if err != nil {
		return err
	}
	b, err := protoset.Readable(c, reg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "readable.json"), b, 0o600); err != nil {
		return fmt.Errorf("write readable.json: %w", err)
	}
	return nil
}

func appendFile(path, s string) (err error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // The runner names the job summary file in GITHUB_STEP_SUMMARY.
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	_, err = io.WriteString(f, s)
	return err
}

// list joins items as "a, b and c".
func list(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}
