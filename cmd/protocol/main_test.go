package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadBase(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		base := []string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}
		out, err := exec.Command("git", append(base, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "before protocol.json")
	before := git("rev-parse", "HEAD")
	lock := "{\"format\": 1, \"packages\": {\n\"sdk.events.v1\": {\"minor\": 2, \"status\": \"served\", \"digest\": \"sha256:aa\"}\n}}\n"
	if err := os.WriteFile(filepath.Join(dir, "protocol.json"), []byte(lock), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "protocol.json")
	git("commit", "-q", "-m", "protocol.json")

	got, err := readBase(t.Context(), dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if m := got.Packages["sdk.events.v1"].Minor; m != 2 {
		t.Errorf("HEAD: sdk.events.v1 minor = %d, want 2", m)
	}
	got, err = readBase(t.Context(), dir, before)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Packages) != 0 {
		t.Errorf("before protocol.json: %d packages, want none, so every package starts at minor 1", len(got.Packages))
	}
	for _, rev := range []string{"", "origin/main"} {
		if _, err := readBase(t.Context(), dir, rev); err == nil || !strings.Contains(err.Error(), "git fetch origin main && make rpc") {
			t.Errorf("readBase(%q) = %v, want an error with the fetch hint", rev, err)
		}
	}
}
