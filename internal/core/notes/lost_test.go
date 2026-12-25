package notes

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
)

// lostFrom and lostTo are the week that LostEvents is asked about.
var lostFrom, lostTo = at(4, 0, 0), at(11, 0, 0)

// hourly gives project a visitor each hour from 30 days before the week until a day after it, but for [from, to).
func hourly(project string, from, to time.Time) []testutil.Event {
	var events []testutil.Event
	for t := lostFrom.AddDate(0, 0, -30); t.Before(lostTo.AddDate(0, 0, 1)); t = t.Add(time.Hour) {
		if t.Before(from) || !t.Before(to) {
			events = append(events, visits(project, t.Format(time.DateTime), 1, t, time.Minute, "")...)
		}
	}
	return events
}

func TestLostEvents(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name       string
		projects   int // that lost their events, beside three that didn't
		start, end time.Time
		lost       bool
	}{
		{"nothing", 3, time.Time{}, time.Time{}, false},
		{"the first day", 3, at(4, 0, 0), at(5, 0, 0), true},
		{"the last day", 3, at(10, 0, 0), at(11, 0, 0), true},
		// As far as can be from the days that LostEvents looks at.
		{"a day from 9:00", 3, at(6, 9, 0), at(7, 9, 0), true},
		{"half a day", 3, at(6, 0, 0), at(6, 12, 0), false},
		{"most of the week", 3, at(5, 0, 0), at(10, 0, 0), true},
		{"the day before the week", 3, at(3, 0, 0), at(4, 0, 0), false},
		{"the day after it", 3, at(11, 0, 0), at(12, 0, 0), false},
		{"a day, on two projects", 2, at(6, 0, 0), at(7, 0, 0), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []testutil.Event
			for i := range tc.projects + 3 {
				start, end := tc.start, tc.end
				if i >= tc.projects {
					start, end = time.Time{}, time.Time{}
				}
				events = append(events, hourly(f.project(t, ""), start, end)...)
			}
			f.insert(t, events...)
			err := f.svc.LostEvents(t.Context(), lostFrom, lostTo)
			if !tc.lost && err != nil {
				t.Errorf("LostEvents = %v, want nil", err)
			}
			if want := fmt.Sprintf("%d of %d projects", tc.projects, tc.projects+3); tc.lost && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Errorf("LostEvents = %v, want %q", err, want)
			}
			if _, err := f.pg.Exec(t.Context(), "update projects set deletion_time = now()"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A week in which the clocks change has an hour less or more.
func TestLostEventsLooksAtTheFirstAndTheLastDay(t *testing.T) {
	f := newFixture(t)
	for _, day := range []time.Time{lostFrom, lostTo.AddDate(0, 0, -1)} {
		for range gapTogether {
			f.insert(t, hourly(f.project(t, ""), day, day.AddDate(0, 0, 1))...)
		}
		for _, hours := range []time.Duration{167, 168, 169} {
			from, to := lostFrom, lostFrom.Add(hours*time.Hour)
			if !day.Equal(lostFrom) {
				from, to = lostTo.Add(-hours*time.Hour), lostTo
			}
			if err := f.svc.LostEvents(t.Context(), from, to); err == nil || !strings.Contains(err.Error(), "3 of 3 projects") {
				t.Errorf("a week of %d hours without its events of %s: LostEvents = %v, want them lost", hours, day.Format(time.DateOnly), err)
			}
		}
		if _, err := f.pg.Exec(t.Context(), "update projects set deletion_time = now()"); err != nil {
			t.Fatal(err)
		}
	}
}

// Nothing was lost, but a rollup that is empty, or filled only in part, can't tell.
func TestLostEventsNeedsTheWholeRollup(t *testing.T) {
	f := newFixture(t)
	f.insert(t, hourly(f.project(t, ""), time.Time{}, time.Time{})...)
	var view string
	if err := f.ch.Conn.QueryRow(t.Context(),
		"SELECT create_table_query FROM system.tables WHERE database = currentDatabase() AND name = ?", rollup30m.View).Scan(&view); err != nil {
		t.Fatal(err)
	}
	drop := []string{"DROP VIEW " + rollup30m.View + " SYNC", "TRUNCATE TABLE " + rollup30m.Table + " SYNC"}
	for _, tc := range []struct {
		name  string
		steps []string
		want  string
	}{
		{"rebuilt meanwhile", slices.Concat(drop, []string{view}), "rebuild"},
		{"being rebuilt since", drop, "rebuild"},
		{"not built", nil, "not built"},
	} {
		conn := &cutConn{Conn: f.ch.Conn, at: 5, cut: func() {
			for _, q := range tc.steps {
				if err := f.ch.Conn.Exec(t.Context(), q); err != nil {
					t.Error(err)
				}
			}
		}}
		svc := NewService(&chdb.Conn{Conn: conn}, f.pg, f.notes, Config{})
		if err := svc.LostEvents(t.Context(), lostFrom, lostTo); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: LostEvents = %v, want an error with %q", tc.name, err, tc.want)
		}
	}
}

func TestLostEventsFails(t *testing.T) {
	f := newFixture(t)
	f.project(t, "")
	for _, read := range []int{0, 1, 21, 22} { // the rollup's build, the first and the last days, and the build again
		ctx, cancel := context.WithCancel(t.Context())
		conn := &cutConn{Conn: f.ch.Conn, at: read, cut: cancel}
		svc := NewService(&chdb.Conn{Conn: conn}, f.pg, f.notes, Config{})
		if err := svc.LostEvents(ctx, lostFrom, lostTo); err == nil {
			t.Errorf("LostEvents = nil with its read numbered %d of %d cut off, want an error", read, conn.reads)
		}
		cancel()
	}
}
