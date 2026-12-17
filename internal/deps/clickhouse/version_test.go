package clickhouse

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// TestCheckVersion pins the floor for bucketed property maps: on each release
// line, the first release with both fixes (docs/architecture/map-buckets.md).
// A refusal names the server's version, the line's floor and the fix.
func TestCheckVersion(t *testing.T) {
	ctx := context.Background()
	logs := captureLogs(t)
	for _, c := range []struct{ version, floor string }{
		{"26.3.18.31", "26.3.18.32"},
		{"26.3.1.896", "26.3.18.32"},
		{"26.4.5.143", "no 26.4 release"},
		{"26.5.7.63", "26.5.7.64"},
		{"26.5.1.882", "26.5.7.64"},
		{"26.6.3.61", "26.6.3.62"},
		{"26.7.4.57", "26.7.4.58"},
		{"25.12.3.1", "26.3.18.32"},
	} {
		err := CheckVersion(ctx, c.version)
		if err == nil {
			t.Errorf("CheckVersion(%q) = nil, want an error naming the floor %s", c.version, c.floor)
			continue
		}
		for _, want := range []string{c.version, c.floor, "26.8 LTS"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("CheckVersion(%q) = %q, which does not name %q", c.version, err, want)
			}
		}
	}
	for _, v := range []string{
		"26.3.18.32", "26.3.19.5", "26.5.7.64", "26.6.3.62", "26.7.4.58",
		"26.8.1.2041", "26.10.1.1", "27.1.1.1", "26.8.4.10.altinitystable",
	} {
		if err := CheckVersion(ctx, v); err != nil {
			t.Errorf("CheckVersion(%q) = %v, want nil", v, err)
		}
	}
	if logs.Len() > 0 {
		t.Errorf("CheckVersion logged %q for versions it could read, want nothing", logs)
	}
}

// TestCheckVersionUnreadable pins what a version pug can't read does: the check
// passes with a warning, since refusing to start over a version format pug
// doesn't know would stop a working deployment.
func TestCheckVersionUnreadable(t *testing.T) {
	ctx := context.Background()
	logs := captureLogs(t)
	for _, v := range []string{"", "garbled", "26.8", "26.8.1", "v26.8.1.1"} {
		logs.Reset()
		if err := CheckVersion(ctx, v); err != nil {
			t.Errorf("CheckVersion(%q) = %v, want nil", v, err)
		}
		if got := logs.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "skipping the version check") {
			t.Errorf("CheckVersion(%q) logged %q, want a warning that it skipped the check", v, got)
		}
	}
}

func TestParseVersion(t *testing.T) {
	for _, c := range []struct {
		in   string
		want [4]int
	}{
		{"24.8.14.10459.altinitystable", [4]int{24, 8, 14, 10459}},
		{"26.10.1.1", [4]int{26, 10, 1, 1}},
	} {
		if got, ok := parseVersion(c.in); !ok || got != c.want {
			t.Errorf("parseVersion(%q) = %v, %t, want %v, true", c.in, got, ok, c.want)
		}
	}
	for _, in := range []string{"", "garbled", "26.8", "26.8.1", "v26.8.1.1", "26.8.x.1", "26.8.-1.1"} {
		if got, ok := parseVersion(in); ok {
			t.Errorf("parseVersion(%q) = %v, true, want false", in, got)
		}
	}
}
