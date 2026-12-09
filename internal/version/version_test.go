package version

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The Dockerfile's -X flag is what sets Release in every image, and CheckCompatibility
// reports Release as server_version. The linker ignores an -X whose symbol
// doesn't exist, so a moved or renamed Release would leave the Dockerfile
// reading right and every server reporting no version: the test links the
// flag the Dockerfile holds into a program that prints Release, and runs it.
func TestReleaseIsStampedAtBuild(t *testing.T) {
	dockerfile := read(t, "../../Dockerfile")
	if !strings.Contains(dockerfile, "ARG VERSION") {
		t.Error("Dockerfile has no ARG VERSION, so the release never reaches the build and CheckCompatibility's server_version stays empty")
	}
	m := regexp.MustCompile(`-X ([^\s=]+)=\$\{VERSION\}`).FindStringSubmatch(dockerfile)
	if m == nil {
		t.Fatal("Dockerfile's go build has no -X <symbol>=${VERSION}, so binaries carry no release and CheckCompatibility's server_version stays empty")
	}
	bin := filepath.Join(t.TempDir(), "release")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-ldflags", "-X "+m[1]+"=0.0.72", "-o", bin, "./testdata/release").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	out, err := exec.CommandContext(t.Context(), bin).Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "0.0.72" {
		t.Errorf("Dockerfile's -X %s=${VERSION} sets nothing: a binary linked with it reports %q, want 0.0.72, so CheckCompatibility's server_version would stay empty", m[1], out)
	}

	release := read(t, "../../.github/workflows/release.yaml")
	for _, want := range []string{"${GITHUB_REF_NAME#v}", "VERSION=${{ steps.version.outputs.release }}"} {
		if !strings.Contains(release, want) {
			t.Errorf("release.yaml has no %s, so release images carry no version and CheckCompatibility's server_version stays empty", want)
		}
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
