package notes

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/autoprop"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// sourceNote returns the details of the project's one traffic source note.
func (f *fixture) sourceNote(t *testing.T, project string) *annotationsv1.TrafficSourceDetails {
	t.Helper()
	got := f.sourceNotes(t, project)
	if len(got) != 1 {
		t.Fatalf("%d notes, want 1", len(got))
	}
	return got[0].details
}

// checkChart fails unless the project's one traffic source note has these columns, the last of which ends at end.
func (f *fixture) checkChart(t *testing.T, project string, end time.Time, length time.Duration, visitors, others []int64) {
	t.Helper()
	want := annotationsv1.TrafficSourceChart_builder{
		StartTime:          timestamppb.New(end.Add(-12 * length)),
		ColumnDuration:     durationpb.New(length),
		VisitorCounts:      visitors,
		OtherVisitorCounts: others,
	}.Build()
	if got := f.sourceNote(t, project).GetChart(); !proto.Equal(got, want) {
		t.Errorf("chart = %v\nwant %v", got, want)
	}
}

// The columns end as the pass counts, on the whole second, rather than on the half hour. Each counts a visitor once.
func TestSourceNoteKeepsAChart(t *testing.T) {
	f := newFixture(t)
	p, another := f.sourceProject(t, ""), f.sourceProject(t, "")
	const referrer = "news.example.com"
	end := at(4, 14, 5) // The first column starts at 8:05, and sourceProject's visitor at noon is in the eighth.
	f.insert(t, slices.Concat(
		visits(p, "before", 4, at(4, 8, 0), 5*time.Minute, ""),
		visits(p, "first", 3, at(4, 8, 5), 30*time.Minute, ""),
		visits(p, "second", 1, at(4, 8, 35), time.Minute, ""),
		visits(p, "early", 5, at(4, 13, 0), 5*time.Minute, referrer),
		visits(p, "late", 10, at(4, 13, 40), 5*time.Minute, referrer),
		visits(p, "late", 3, at(4, 13, 50), time.Minute, referrer), // three of those ten, on another page
		visits(p, "late", 2, at(4, 13, 55), time.Minute, ""),
		visits(p, "beside", 2, at(4, 13, 50), time.Minute, ""),
		visits(p, "just now", 2, end, 400*time.Millisecond, ""),
		tagged(visits(p, "robot", 3, at(4, 13, 50), time.Minute, referrer), autoprop.PropBot, "true"),
		visits(another, "another", 4, at(4, 13, 50), time.Minute, referrer),
	)...)
	f.insert(t, click(p, "clicker", at(4, 13, 50), "Play"))
	sourcePass(t, f.on(), end.Add(700*time.Millisecond))
	f.checkChart(t, p, end, 30*time.Minute, []int64{0, 0, 0, 0, 0, 0, 0, 0, 0, 5, 0, 10}, []int64{3, 1, 0, 0, 0, 0, 0, 1, 0, 0, 0, 2})
}

// Two columns at least are from before a surge, until the longest ones no longer leave as many.
func TestColumnLength(t *testing.T) {
	for _, c := range []struct{ age, want time.Duration }{
		{time.Minute, 30 * time.Minute},
		{5 * time.Hour, 30 * time.Minute},
		{5*time.Hour + time.Second, time.Hour},
		{10 * time.Hour, time.Hour},
		{10*time.Hour + time.Second, 2 * time.Hour},
		{20 * time.Hour, 2 * time.Hour},
		{20*time.Hour + time.Second, 4 * time.Hour},
		{48 * time.Hour, 4 * time.Hour},
		{90 * 24 * time.Hour, 4 * time.Hour},
	} {
		if got := columnLength(c.age); got != c.want {
			t.Errorf("%s after it began: columns of %s, want %s", c.age, got, c.want)
		}
	}
}

// Everyone else's visitors are no news of a source's, so its chart alone never writes its note again.
func TestAChartAloneIsNoNews(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, visits(p, "surge", 15, at(4, 13, 45), 15*time.Minute, "news.example.com")...)
	svc := f.on()
	sourcePass(t, svc, at(4, 14, 5))
	written := f.sourceNote(t, p)

	f.insert(t, visits(p, "beside", 5, at(4, 14, 6), time.Minute, "")...)
	if res := sourcePass(t, svc, at(4, 14, 10)); res.Extended != 0 || res.Written != 0 {
		t.Errorf("only others came: result = %+v, want nothing written", res)
	}
	if got := f.sourceNote(t, p); !proto.Equal(got, written) {
		t.Errorf("only others came: details = %v\nwant %v", got, written)
	}

	f.insert(t, visits(p, "more", 1, at(4, 14, 11), time.Minute, "news.example.com")...)
	sourcePass(t, svc, at(4, 14, 15))
	f.checkChart(t, p, at(4, 14, 15), 30*time.Minute, []int64{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 16}, []int64{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 5})
}

// A pass judges yesterday up to midnight, whatever the time is, and so its chart ends there.
func TestChartOfYesterdayEndsAtMidnight(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, visits(p, "evening", 15, at(4, 23, 30), 30*time.Minute, "news.example.com")...)
	f.insert(t, visits(p, "tomorrow", 2, at(5, 0, 1), time.Minute, "")...)
	sourcePass(t, f.on(), at(5, 0, 5))
	f.checkChart(t, p, at(5, 0, 0), 30*time.Minute, []int64{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 15}, make([]int64, 12))
}

// Visits of yesterday that arrive late are written with yesterday, but the note counts today's visitors too, and so does
// its chart.
func TestChartOfANoteThatRunsOnEndsWithIt(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, visits(p, "yesterday", 20, at(4, 20, 0), 3*time.Hour, "news.example.com")...)
	f.insert(t, visits(p, "today", 20, at(5, 9, 0), 10*time.Minute, "news.example.com")...)
	svc := f.on()
	sourcePass(t, svc, at(5, 9, 35))

	f.insert(t, visits(p, "late", 5, at(4, 21, 0), time.Minute, "news.example.com")...)
	if res := sourcePass(t, svc, at(5, 9, 40)); res.Extended != 1 || res.Written != 0 {
		t.Errorf("result = %+v, want 1 extended", res)
	}
	if n := f.sourceNote(t, p).GetVisitorCount(); n != 45 {
		t.Errorf("%d visitors, want 45", n)
	}
	// It began 13.5 hours before it ends, at 9:30.
	f.checkChart(t, p, at(5, 9, 30), 2*time.Hour, []int64{0, 0, 0, 0, 0, 15, 10, 0, 0, 0, 0, 20}, []int64{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
}

// chartless calls do as a read of a chart begins, and fails it with err unless that is nil.
type chartless struct {
	chdriver.Conn
	do  func()
	err error
}

func (c chartless) Query(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
	if strings.Contains(query, "AS chart_column") {
		if c.do(); c.err != nil {
			return nil, c.err
		}
	}
	return c.Conn.Query(ctx, query, args...)
}

// A note is worth having without its chart. It loses one of an earlier count, which wouldn't fit its numbers.
func TestFailedChartReadCostsOnlyTheChart(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	failing := f.on()
	failing.ch = &chdb.Conn{Conn: chartless{Conn: f.ch.Conn, do: func() {}, err: errors.New("too slow")}}
	for i, step := range []struct {
		name  string
		svc   *Service
		drawn bool
	}{
		{"a new note", failing, false},
		{"the read works again", f.on(), true},
		{"it fails again", failing, false},
	} {
		now := at(4, 14, 5+5*i)
		f.insert(t, visits(p, step.name, 15, now.Add(-4*time.Minute), time.Minute, "news.example.com")...)
		if _, err := step.svc.Pass(t.Context(), now); (err == nil) != step.drawn {
			t.Errorf("%s: error = %v, want one: %t", step.name, err, !step.drawn)
		}
		got := f.sourceNote(t, p)
		if want := int64(15 * (i + 1)); got.GetVisitorCount() != want || got.HasChart() != step.drawn {
			t.Errorf("%s: details = %v, want %d visitors and a chart: %t", step.name, got, want, step.drawn)
		}
	}
}

// Past the pass's deadline a note's write would fail as its read of the chart did.
func TestChartReadPastTheDeadlineWritesNoNote(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, onDay(p, 20, 4, "news.example.com")...)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc := f.on()
	svc.ch = &chdb.Conn{Conn: chartless{Conn: f.ch.Conn, do: cancel}}
	logs := logsUntil(t, "", func() {})
	if _, err := svc.trafficSources(ctx, []Project{{ID: p, Loc: time.UTC}}, sourceNow); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want the deadline's", err)
	}
	if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
		t.Errorf("%d error lines, want the read's alone:\n%s", n, logs)
	}
}
