package main

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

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
// The check script runs before the action, and inside it success() sees only the action's own
// steps, so the name reads job.status too: a workflow that runs the action after a failed
// script, to keep its report, must not get a capture name for it.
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
		"SDK":        "${{ inputs.sdk }}",
		"VERSION":    "${{ inputs.version }}",
		"MODE":       "${{ inputs.mode }}",
		"VERIFIED":   "${{ steps.verify.outcome }}",
		"JOB_STATUS": "${{ job.status }}",
	}
	if !maps.Equal(step.Env, wantEnv) {
		t.Errorf("the naming step's env is %q, want %q", step.Env, wantEnv)
	}

	check := "sdk-check-sdk-go-123-2"
	for _, tt := range []struct {
		mode, verified, job string
		want                string
	}{
		{"release", "success", "success", "sdk-capture-sdk-go-1.2.3"},
		{"backfill", "success", "success", "sdk-capture-sdk-go-1.2.3"},
		{"main", "success", "success", check},
		{"release", "failure", "failure", check},
		{"release", "skipped", "success", check},
		{"release", "success", "failure", check}, // the script failed before the action ran
		{"backfill", "success", "cancelled", check},
	} {
		out := filepath.Join(t.TempDir(), "output")
		cmd := exec.Command(bash, "--noprofile", "--norc", "-eo", "pipefail", "-c", step.Run)
		cmd.Env = []string{"SDK=sdk-go", "VERSION=v1.2.3", "MODE=" + tt.mode, "VERIFIED=" + tt.verified,
			"JOB_STATUS=" + tt.job, "GITHUB_RUN_ID=123", "GITHUB_RUN_ATTEMPT=2", "GITHUB_OUTPUT=" + out}
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the naming step: %v: %s", err, b)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(b)); got != "name="+tt.want {
			t.Errorf("mode %s, verify %s, job %s: %q, want name=%s", tt.mode, tt.verified, tt.job, got, tt.want)
		}
	}
}
