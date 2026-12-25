package main

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// The composite actions that run sdkcheck in an SDK's workflow, whose artifacts anyone can
// download when the SDK's repository is public.
var actionFiles = []string{
	"../../.github/actions/sdk-check-start/action.yml",
	"../../.github/actions/sdk-check-finish/action.yml",
}

type actionStep struct {
	Name string            `yaml:"name"`
	ID   string            `yaml:"id"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]string `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

func loadAction(t *testing.T, path string) []actionStep {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var a struct {
		Runs struct {
			Using string       `yaml:"using"`
			Steps []actionStep `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal(b, &a); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if a.Runs.Using != "composite" || len(a.Runs.Steps) == 0 {
		t.Fatalf("%s: runs.using %q with %d steps, want a composite action", path, a.Runs.Using, len(a.Runs.Steps))
	}
	return a.Runs.Steps
}

type actionInput struct {
	Required bool   `yaml:"required"`
	Default  string `yaml:"default"`
}

func loadInputs(t *testing.T, path string) map[string]actionInput {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var a struct {
		Inputs map[string]actionInput `yaml:"inputs"`
	}
	if err := yaml.Unmarshal(b, &a); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return a.Inputs
}

// The start action hands the run's mode to the proxy, which answers a main run's erasure itself,
// and to the check script as PUG_CHECK_MODE, so the two can't disagree.
func TestStartPassesTheMode(t *testing.T) {
	const path = "../../.github/actions/sdk-check-start/action.yml"
	if in, ok := loadInputs(t, path)["mode"]; !ok || !in.Required || in.Default != "" {
		t.Errorf("input mode is %+v (declared: %v), want it required with no default", in, ok)
	}
	i := slices.IndexFunc(loadAction(t, path), func(s actionStep) bool { return s.ID == "proxy" })
	if i < 0 {
		t.Fatal("no step with id proxy")
	}
	s := loadAction(t, path)[i]
	if got := s.Env["MODE"]; got != "${{ inputs.mode }}" {
		t.Errorf("the proxy step's MODE is %q, want the mode input", got)
	}
	for _, want := range []string{`--mode "$MODE"`, `echo "PUG_CHECK_MODE=$MODE" >>"$GITHUB_ENV"`} {
		if !strings.Contains(s.Run, want) {
			t.Errorf("the proxy step's script doesn't hold %s", want)
		}
	}
}

// An input reaches a script only through env: an expression in run is pasted into the script
// before bash reads it, so an input could run as code.
func TestActionsKeepExpressionsOutOfScripts(t *testing.T) {
	for _, path := range actionFiles {
		for _, s := range loadAction(t, path) {
			if strings.Contains(s.Run, "${{") {
				t.Errorf("%s: step %q has an expression in its script; pass it through env", filepath.Base(filepath.Dir(path)), s.Name)
			}
		}
	}
}

func TestActionsPinWhatTheyUse(t *testing.T) {
	pinned := regexp.MustCompile(`^[\w.-]+/[\w.-]+@[0-9a-f]{40}$`)
	for _, path := range actionFiles {
		for _, s := range loadAction(t, path) {
			if s.Uses != "" && !pinned.MatchString(s.Uses) {
				t.Errorf("%s: step %q uses %q; pin it to a full commit SHA", filepath.Base(filepath.Dir(path)), s.Name, s.Uses)
			}
		}
	}
}

// The capture directory is uploaded whatever came before, a verify step that never ran
// included, and the proxy redacts the keys only in a request's header and query. So a scrub
// runs last whatever happened, and the upload runs only when it succeeded: a run whose scrub
// couldn't run keeps nothing.
func TestFinishKeepsOnlyAScrubbedCapture(t *testing.T) {
	steps := loadAction(t, actionFiles[1])
	scrub := slices.IndexFunc(steps, func(s actionStep) bool {
		return strings.Contains(s.Run, `"$RUNNER_TEMP/sdkcheck" scrub --dir "$RUNNER_TEMP/sdk-check"`)
	})
	upload := slices.IndexFunc(steps, func(s actionStep) bool { return strings.HasPrefix(s.Uses, "actions/upload-artifact@") })
	if scrub < 0 || upload < 0 {
		t.Fatalf("scrub step at %d, upload step at %d: want both", scrub, upload)
	}
	if got := steps[scrub].If; got != "always()" {
		t.Errorf("the scrub step runs if %q, want always()", got)
	}
	if steps[scrub].ID == "" {
		t.Fatal("the scrub step has no id, so the upload can't be gated on it")
	}
	if upload != scrub+1 {
		t.Errorf("the upload is step %d and the scrub step %d: nothing may run between them", upload, scrub)
	}
	if want := "${{ always() && steps." + steps[scrub].ID + ".outcome == 'success' }}"; steps[upload].If != want {
		t.Errorf("the upload runs if %q, want %q", steps[upload].If, want)
	}
	if got := steps[upload].With["path"]; got != "${{ runner.temp }}/sdk-check" {
		t.Errorf("the upload keeps %q, not the directory the scrub step checked", got)
	}
	if got := steps[upload].With["name"]; got != "${{ steps.artifact.outputs.name }}" {
		t.Errorf("the upload is named %q, not by the naming step", got)
	}
}

// Leo imports an artifact by its name alone: sdk-capture-* says a release or backfill run passed.
// Inside the action success() sees only the action's own steps, so the name reads job.status for
// the steps before it, and the check script's outcome: a script run with continue-on-error leaves
// job.status at success, so a workflow that doesn't pass the outcome gets no capture name.
func TestFinishNamesACaptureOnlyForAPassingRun(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	steps := loadAction(t, actionFiles[1])
	i := slices.IndexFunc(steps, func(s actionStep) bool { return s.ID == "artifact" })
	if i < 0 {
		t.Fatal("no step with id artifact")
	}
	step := steps[i]
	if step.If != "always()" {
		t.Errorf("the naming step runs if %q, want always()", step.If)
	}
	wantEnv := map[string]string{
		"SDK":           "${{ inputs.sdk }}",
		"VERSION":       "${{ inputs.version }}",
		"MODE":          "${{ inputs.mode }}",
		"VERIFIED":      "${{ steps.verify.outcome }}",
		"JOB_STATUS":    "${{ job.status }}",
		"CHECK_OUTCOME": "${{ inputs.check-outcome }}",
		"HOSTED_BEHIND": "${{ steps.verify.outputs.hosted-behind }}",
	}
	if !maps.Equal(step.Env, wantEnv) {
		t.Errorf("the naming step's env is %q, want %q", step.Env, wantEnv)
	}

	check, capture := "sdk-check-sdk-go-123-2", "sdk-capture-sdk-go-1.2.3"
	for _, tt := range []struct {
		mode, verified, job string
		script              string // the check script's outcome, empty when the workflow doesn't pass it
		behind              string // verify's hosted-behind output
		want                string
	}{
		{"release", "success", "success", "success", "", capture},
		{"backfill", "success", "success", "success", "", capture},
		{"main", "success", "success", "success", "", check},
		{"release", "failure", "failure", "success", "", check},
		{"release", "skipped", "success", "success", "", check},
		{"release", "success", "failure", "success", "", check}, // a step before the action failed
		{"backfill", "success", "cancelled", "success", "", check},
		{"release", "success", "success", "failure", "", check}, // run with continue-on-error
		{"backfill", "success", "success", "cancelled", "", check},
		// Under continue-on-error a failed script leaves job.status at success, so a workflow
		// that doesn't pass the outcome can't show its script passed.
		{"release", "success", "success", "", "", check},
		{"release", "success", "failure", "", "", check},
		// A run told to warn passes while hosted is behind, but the SDK held what the capture
		// should exercise, so Leo mustn't import it.
		{"release", "success", "success", "success", "true", check},
		{"backfill", "success", "success", "", "true", check},
		{"release", "success", "success", "success", "false", capture},
	} {
		out := filepath.Join(t.TempDir(), "output")
		cmd := exec.Command(bash, "--noprofile", "--norc", "-eo", "pipefail", "-c", step.Run)
		cmd.Env = []string{"SDK=sdk-go", "VERSION=v1.2.3", "MODE=" + tt.mode, "VERIFIED=" + tt.verified,
			"JOB_STATUS=" + tt.job, "CHECK_OUTCOME=" + tt.script, "HOSTED_BEHIND=" + tt.behind,
			"GITHUB_RUN_ID=123", "GITHUB_RUN_ATTEMPT=2", "GITHUB_OUTPUT=" + out}
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the naming step: %v: %s", err, b)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(b)); got != "name="+tt.want {
			t.Errorf("mode %s, verify %s, job %s, script %q, hosted behind %q: %q, want name=%s",
				tt.mode, tt.verified, tt.job, tt.script, tt.behind, got, tt.want)
		}
	}
}

// The finish action takes how a hosted that's behind counts, and the check script's outcome, both
// optional.
func TestFinishTakesHostedBehindAndTheCheckOutcome(t *testing.T) {
	inputs := loadInputs(t, actionFiles[1])
	for _, name := range []string{"hosted-behind", "check-outcome"} {
		if in, ok := inputs[name]; !ok || in.Required || in.Default != "" {
			t.Errorf("input %s is %+v (declared: %v), want it optional with no default", name, in, ok)
		}
	}
	steps := loadAction(t, actionFiles[1])
	i := slices.IndexFunc(steps, func(s actionStep) bool { return s.ID == "verify" })
	if i < 0 {
		t.Fatal("no step with id verify")
	}
	if got := steps[i].Env["HOSTED_BEHIND"]; got != "${{ inputs.hosted-behind }}" {
		t.Errorf("the verify step's HOSTED_BEHIND is %q, want the hosted-behind input", got)
	}
	if !strings.Contains(steps[i].Run, `--hosted-behind "$HOSTED_BEHIND"`) {
		t.Errorf("the verify step doesn't pass --hosted-behind:\n%s", steps[i].Run)
	}
}

// A workflow runs its check script with continue-on-error, so the action keeps the report and
// the capture whatever the script did, and passes the script's outcome. The action's last step
// then fails the job for a failed script, unless hosted was behind: the SDK held what the script
// needed, and verify has already said so.
func TestFinishFailsForTheCheckScript(t *testing.T) {
	steps := loadAction(t, actionFiles[1])
	last := steps[len(steps)-1]
	if last.If != "always()" {
		t.Errorf("the last step runs if %q, want always()", last.If)
	}
	wantEnv := map[string]string{
		"CHECK_OUTCOME": "${{ inputs.check-outcome }}",
		"HOSTED_BEHIND": "${{ steps.verify.outputs.hosted-behind }}",
	}
	if !maps.Equal(last.Env, wantEnv) {
		t.Errorf("the last step's env is %q, want %q", last.Env, wantEnv)
	}
	for _, tt := range []struct {
		script, behind string
		fails          bool
		says           string
	}{
		{"", "", false, ""}, // a workflow that doesn't pass the outcome: the job ends as it did
		{"", "true", false, ""},
		{"", "false", false, ""},
		{"success", "", false, ""},
		{"success", "true", false, ""},
		{"failure", "true", false, "::notice::"},
		{"failure", "", true, "::error::"},
		{"failure", "false", true, "::error::"},
		{"cancelled", "", true, "::error::"},
		{"skipped", "false", true, "::error::"},
	} {
		out, err := runStep(t, last, "CHECK_OUTCOME="+tt.script, "HOSTED_BEHIND="+tt.behind)
		if failed := err != nil; failed != tt.fails {
			t.Errorf("script %q, hosted behind %q: failed %v (%v), want %v\n%s", tt.script, tt.behind, failed, err, tt.fails, out)
		}
		if tt.says != "" && !strings.Contains(string(out), tt.says) {
			t.Errorf("script %q, hosted behind %q: no %s in\n%s", tt.script, tt.behind, tt.says, out)
		}
		if tt.says == "" && len(out) > 0 {
			t.Errorf("script %q, hosted behind %q: printed %q, want nothing", tt.script, tt.behind, out)
		}
	}
}

// runStep runs a step's script as the runner does: bash with -e and pipefail, given env and PATH.
func runStep(t *testing.T, step actionStep, env ...string) ([]byte, error) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	cmd := exec.Command(bash, "--noprofile", "--norc", "-eo", "pipefail", "-c", step.Run)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	return cmd.CombinedOutput()
}

// startProxy starts script under sh in the capture proxy's place, with dir as $1 and runnerTemp
// as $2, and writes its PID where sdk-check-start does. The script writes $2/ready once its traps
// are in place, and startProxy returns only then: a signal sent sooner would meet the shell's
// default handling instead. It is reaped once it ends, as the runner's init reaps the real one,
// and the channel closes then.
func startProxy(t *testing.T, runnerTemp, dir, script string) <-chan struct{} {
	t.Helper()
	cmd := exec.Command("sh", "-c", script, "sh", dir, runnerTemp)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(runnerTemp, "ready")); err == nil {
			break
		}
		select {
		case <-done:
			t.Fatal("the proxy ended before it was ready")
		default:
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("the proxy wasn't ready after 10s")
		}
	}
	writePID(t, runnerTemp, cmd.Process.Pid)
	return done
}

func writePID(t *testing.T, runnerTemp string, pid int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(runnerTemp, "sdkcheck.pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s after 10s", what)
	}
}

// A stop step cut short, as a cancelled run's is, leaves the proxy running, and it writes the
// capture when it ends: after the scrub had looked, the upload would keep a capture nobody
// scanned. So the scrub step kills a proxy still running before it scrubs.
func TestFinishScrubsOnlyOnceTheProxyIsGone(t *testing.T) {
	steps := loadAction(t, actionFiles[1])
	i := slices.IndexFunc(steps, func(s actionStep) bool { return s.ID == "scrub" })
	if i < 0 {
		t.Fatal("no step with id scrub")
	}
	scrub := steps[i]
	setup := func(t *testing.T) (runnerTemp, dir string) {
		runnerTemp = t.TempDir()
		dir = filepath.Join(runnerTemp, "sdk-check")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// In sdkcheck's place: says that the scrub ran.
		fake := "#!/bin/sh\necho \"$@\" >\"$RUNNER_TEMP/scrubbed\"\n"
		if err := os.WriteFile(filepath.Join(runnerTemp, "sdkcheck"), []byte(fake), 0o700); err != nil {
			t.Fatal(err)
		}
		return runnerTemp, dir
	}
	scrubbed := func(runnerTemp string) bool {
		_, err := os.Stat(filepath.Join(runnerTemp, "scrubbed"))
		return err == nil
	}

	t.Run("a stop step cut short", func(t *testing.T) {
		runnerTemp, dir := setup(t)
		// Still draining a request: it ignores SIGTERM, and writes a capture holding a key once
		// the test lets it, after the scrub step has finished, however long that took. Only a
		// scrub step that killed it keeps it from writing.
		done := startProxy(t, runnerTemp, dir, `trap "" TERM; : >"$2/ready"; `+
			`until [ -e "$2/go" ]; do sleep 0.05; done; echo `+privateKey+` >"$1/capture.json"`)
		if out, err := runStep(t, scrub, "RUNNER_TEMP="+runnerTemp); err != nil {
			t.Fatalf("the scrub step: %v: %s", err, out)
		}
		if !scrubbed(runnerTemp) {
			t.Fatal("the scrub step didn't scrub")
		}
		if err := os.WriteFile(filepath.Join(runnerTemp, "go"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		waitFor(t, done, "the proxy is still running")
		if _, err := os.Stat(filepath.Join(dir, "capture.json")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the proxy wrote capture.json after the scrub had looked (%v)", err)
		}
	})

	t.Run("a proxy the stop step saw go", func(t *testing.T) {
		runnerTemp, _ := setup(t) // the stop step forgot its PID
		if out, err := runStep(t, scrub, "RUNNER_TEMP="+runnerTemp); err != nil {
			t.Fatalf("the scrub step: %v: %s", err, out)
		}
		if !scrubbed(runnerTemp) {
			t.Error("the scrub step didn't scrub")
		}
	})

	t.Run("a proxy that won't go", func(t *testing.T) {
		runnerTemp, _ := setup(t)
		// Never reaped, it stays in the process table once killed, as under an init that doesn't
		// reap: nothing proves it can't write any more.
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		writePID(t, runnerTemp, cmd.Process.Pid)
		out, err := runStep(t, scrub, "RUNNER_TEMP="+runnerTemp)
		if err == nil {
			t.Fatalf("the scrub step passed with the proxy still there: %s", out)
		}
		if scrubbed(runnerTemp) {
			t.Error("the scrub step scrubbed with the proxy still there")
		}
		if !strings.Contains(string(out), "::error::") {
			t.Errorf("the scrub step failed without an error annotation: %s", out)
		}
	})
}

// The stop step forgets the proxy's PID once it has seen the proxy go, so the scrub step never
// kills whatever comes to reuse it.
func TestFinishForgetsAProxyThatStopped(t *testing.T) {
	steps := loadAction(t, actionFiles[1])
	i := slices.IndexFunc(steps, func(s actionStep) bool { return s.Name == "Stop the capture proxy" })
	if i < 0 {
		t.Fatal("no step named Stop the capture proxy")
	}
	runnerTemp := t.TempDir()
	dir := filepath.Join(runnerTemp, "sdk-check")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runnerTemp, "sdkcheck-proxy.log"), []byte("proxy log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := startProxy(t, runnerTemp, dir, `trap 'echo "{}" >"$1/capture.json"; exit 0' TERM; : >"$2/ready"; while :; do sleep 0.1; done`)
	if out, err := runStep(t, steps[i], "RUNNER_TEMP="+runnerTemp); err != nil {
		t.Fatalf("the stop step: %v: %s", err, out)
	}
	waitFor(t, done, "the proxy is still running")
	if _, err := os.Stat(filepath.Join(runnerTemp, "sdkcheck.pid")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the stop step kept the PID of a proxy it saw go (%v)", err)
	}
}
