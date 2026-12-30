package scheduler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pug-sh/pug/internal/app/cron"
)

// passes is a job whose nth pass is what the nth function does, and the last one's from then on. at says when each started.
type passes struct {
	began time.Time
	at    []time.Duration
	do    []func(context.Context) error
}

func (p *passes) run(ctx context.Context) error {
	p.at = append(p.at, time.Since(p.began))
	return p.do[min(len(p.at), len(p.do))-1](ctx)
}

func newPasses(do ...func(context.Context) error) *passes { return &passes{began: time.Now(), do: do} }

func takes(d time.Duration) func(context.Context) error {
	return func(context.Context) error {
		time.Sleep(d)
		return nil
	}
}

func fails(context.Context) error { return errors.New("no database") }

func panics(context.Context) error { panic("a bug") }

func TestRepeat(t *testing.T) {
	for _, tt := range []struct {
		name  string
		every time.Duration
		do    []func(context.Context) error
		want  []time.Duration
	}{
		{
			name: "a job keeps its interval however long a pass takes", every: 5 * time.Minute,
			do:   []func(context.Context) error{takes(2 * time.Minute)},
			want: []time.Duration{0, 5 * time.Minute, 10 * time.Minute},
		},
		{
			name: "a pass that runs over skips the turns it missed", every: 5 * time.Minute,
			do:   []func(context.Context) error{takes(12 * time.Minute), takes(time.Minute)},
			want: []time.Duration{0, 15 * time.Minute, 20 * time.Minute},
		},
		{
			name: "a frequent job that fails waits for its next turn", every: 5 * time.Minute,
			do:   []func(context.Context) error{fails, takes(time.Minute)},
			want: []time.Duration{0, 5 * time.Minute, 10 * time.Minute},
		},
		{
			name: "a daily job that fails runs again after an hour", every: 24 * time.Hour,
			do:   []func(context.Context) error{fails, panics, takes(time.Minute)},
			want: []time.Duration{0, time.Hour, 2 * time.Hour, 26 * time.Hour},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newPasses(tt.do...)
				ctx, cancel := context.WithTimeout(t.Context(), tt.want[len(tt.want)-1]+time.Second)
				defer cancel()
				newScheduler().run(ctx, []job{{id: cron.JobTiles, every: tt.every, run: p.run}})
				if !slices.Equal(p.at, tt.want) {
					t.Errorf("passes at %v, want %v", p.at, tt.want)
				}
			})
		})
	}
}

func TestJobsDontWaitForEachOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow, crashing, quick := newPasses(takes(time.Hour)), newPasses(panics), newPasses(takes(0))
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
		defer cancel()
		newScheduler().run(ctx, []job{
			{id: cron.JobTiles, every: 5 * time.Minute, run: slow.run},
			{id: cron.JobPurge, every: 5 * time.Minute, run: crashing.run},
			{id: cron.JobUsage, every: 5 * time.Minute, run: quick.run},
		})
		if want := []time.Duration{0}; !slices.Equal(slow.at, want) {
			t.Errorf("slow job's passes at %v, want %v", slow.at, want)
		}
		if want := []time.Duration{10 * time.Second, 5*time.Minute + 10*time.Second}; !slices.Equal(crashing.at, want) {
			t.Errorf("crashing job's passes at %v, want %v", crashing.at, want)
		}
		if want := []time.Duration{20 * time.Second, 5*time.Minute + 20*time.Second}; !slices.Equal(quick.at, want) {
			t.Errorf("quick job's passes at %v, want %v", quick.at, want)
		}
	})
}

func TestReadyNamesTheJobsWhoseLastPassFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScheduler()
		go s.run(t.Context(), []job{
			{id: cron.JobTiles, every: 5 * time.Minute, run: newPasses(fails, takes(0)).run},
			{id: cron.JobExpiredTokens, every: 5 * time.Minute, run: newPasses(panics, panics, takes(0)).run},
			{id: cron.JobUsage, every: 5 * time.Minute, run: newPasses(takes(0)).run},
		})
		ask := func(path string) string {
			rec := httptest.NewRecorder()
			s.probes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			return fmt.Sprintf("%d %s", rec.Code, strings.TrimSpace(rec.Body.String()))
		}
		for _, want := range []string{"503 the last pass failed: expired-tokens, tiles", "503 the last pass failed: expired-tokens", "200 ok"} {
			time.Sleep(time.Minute)
			if got := ask("/readyz"); got != want {
				t.Errorf("/readyz answers %q, want %q", got, want)
			}
			if got := ask("/healthz"); got != "200 ok" {
				t.Errorf("/healthz answers %q, want 200, since a restart doesn't mend a job", got)
			}
			time.Sleep(4 * time.Minute)
		}
	})
}

func TestStopEndsThePassInProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScheduler()
		p := newPasses(func(ctx context.Context) error {
			<-ctx.Done()
			time.Sleep(3 * time.Second)
			return ctx.Err()
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		s.run(ctx, []job{{id: cron.JobTiles, every: 5 * time.Minute, run: p.run}})
		if took, want := time.Since(p.began), time.Minute+3*time.Second; took != want {
			t.Errorf("stopped after %v, want %v, once the pass had ended", took, want)
		}
		if len(p.at) != 1 {
			t.Errorf("%d passes, want 1", len(p.at))
		}
		if err := s.ready(); err != nil {
			t.Errorf("a pass that was stopped counts as failed: %v", err)
		}
	})
}
