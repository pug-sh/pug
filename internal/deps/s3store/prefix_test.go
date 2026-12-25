package s3store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/testutil"
)

const session = "0193b1a2-0000-7000-8000-00000000000a"

var day = time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)

func TestPrefixesNestUnderTheDay(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	for _, tc := range []struct {
		name  string
		build func() (s3store.Prefix, error)
		want  string
	}{
		{"day", func() (s3store.Prefix, error) { return s3store.DayPrefix(day) }, "recordings/2026-12-07/"},
		{"day in UTC", func() (s3store.Prefix, error) { return s3store.DayPrefix(time.Date(2026, 12, 8, 1, 0, 0, 0, ist)) }, "recordings/2026-12-07/"},
		{"project day", func() (s3store.Prefix, error) { return s3store.ProjectDayPrefix(day, "proj1") }, "recordings/2026-12-07/proj1/"},
		{"session", func() (s3store.Prefix, error) { return s3store.SessionPrefix(day, "proj1", session) }, "recordings/2026-12-07/proj1/" + session + "/"},
		{"session in capitals", func() (s3store.Prefix, error) { return s3store.SessionPrefix(day, "proj1", strings.ToUpper(session)) }, "recordings/2026-12-07/proj1/" + session + "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := tc.build()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := p.String(); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// A prefix one segment short of what its builder names would delete far more than
// asked: an empty project empties the whole day of every project.
func TestPrefixesRefuseAWiderFolder(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func() (s3store.Prefix, error)
	}{
		{"zero day", func() (s3store.Prefix, error) { return s3store.DayPrefix(time.Time{}) }},
		{"empty project", func() (s3store.Prefix, error) { return s3store.ProjectDayPrefix(day, "") }},
		{"project with a slash", func() (s3store.Prefix, error) { return s3store.ProjectDayPrefix(day, "proj1/x") }},
		{"project of dots", func() (s3store.Prefix, error) { return s3store.ProjectDayPrefix(day, "..") }},
		{"empty session", func() (s3store.Prefix, error) { return s3store.SessionPrefix(day, "proj1", "") }},
		{"session not a uuid", func() (s3store.Prefix, error) { return s3store.SessionPrefix(day, "proj1", "s1") }},
		{"session but empty project", func() (s3store.Prefix, error) { return s3store.SessionPrefix(day, "", session) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if p, err := tc.build(); err == nil {
				t.Fatalf("built %q, want an error", p.String())
			}
		})
	}
}

func TestDeletePrefixRefusesTheZeroPrefix(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a container")
	}
	s := testutil.SetupS3(t).Store
	ctx := context.Background()
	key := "recordings/2026-12-07/proj1/" + session + "/1.gz"
	if err := s.Put(ctx, key, strings.NewReader("a")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := s.DeletePrefix(ctx, s3store.Prefix{}); err == nil {
		t.Fatal("deleted under the zero prefix, want an error")
	}
	if _, err := s.Get(ctx, key, 0, 1); err != nil {
		t.Fatalf("the object went: %v", err)
	}
}

// proj1 is a string prefix of proj10, so only the folder's slash keeps one
// project's delete off the other.
func TestProjectDayDeleteLeavesTheNextProject(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a container")
	}
	s := testutil.SetupS3(t).Store
	ctx := context.Background()
	mine := "recordings/2026-12-07/proj1/" + session + "/1.gz"
	theirs := "recordings/2026-12-07/proj10/" + session + "/1.gz"
	for _, k := range []string{mine, theirs} {
		if err := s.Put(ctx, k, strings.NewReader("x")); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	p, err := s3store.ProjectDayPrefix(day, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	n, err := s.DeletePrefix(ctx, p)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 1 {
		t.Fatalf("deleted %d, want 1", n)
	}
	if _, err := s.Get(ctx, mine, 0, 1); !errors.Is(err, s3store.ErrNotFound) {
		t.Fatalf("proj1's object: error = %v, want %v", err, s3store.ErrNotFound)
	}
	if _, err := s.Get(ctx, theirs, 0, 1); err != nil {
		t.Fatalf("proj10's object went: %v", err)
	}
}
