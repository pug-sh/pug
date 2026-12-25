package weeksummary

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/findings"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/trackinghealth"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	commonreleasesv1 "github.com/pug-sh/pug/internal/gen/proto/common/releases/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	sharedannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	sharedtrackinghealthv1 "github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// fixture is a Service over empty databases, but for one org and Ada.
type fixture struct {
	*Service
	t        *testing.T
	pg       *pgxpool.Pool
	ch       *testutil.TestClickHouse
	org, ada string
	events   []testutil.Event // what visit adds and store inserts
}

func setup(t *testing.T) *fixture {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres and ClickHouse")
	}
	pg, ch := testutil.SetupPostgres(t).PgW, testutil.SetupClickHouse(t)
	x := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
	notes := annotations.NewService(pg)
	f := &fixture{
		Service: NewService(x, findings.NewService(x, notes, nil), goals.NewService(pg, x), trackinghealth.NewService(ch.Conn, nil), notes),
		t:       t, pg: pg, ch: ch, org: xid.New().String(), ada: xid.New().String(),
	}
	f.exec("insert into orgs (id, display_name) values ($1, 'org')", f.org)
	f.exec("insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Ada', 'ada@example.com', '', '')", f.ada)
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pg.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

// project adds a project that was created long before its events.
func (f *fixture) project(timezone string) Project {
	f.t.Helper()
	p := Project{ID: xid.New().String(), CreateTime: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), Timezone: timezone}
	f.exec("insert into projects (id, org_id, display_name, create_time, reporting_timezone) values ($1, $2, $3, $4, $5)",
		p.ID, f.org, p.ID, p.CreateTime, p.Timezone)
	return p
}

// visit adds n new visitors at at, who each send every one of kinds.
func (f *fixture) visit(p Project, at time.Time, n int, auto map[string]string, kinds ...string) {
	for range n {
		visitor, session := uuid.NewString(), uuid.NewString()
		for _, kind := range kinds {
			f.events = append(f.events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: p.ID, DistinctID: visitor, SessionID: session, Kind: kind, Auto: auto, OccurTime: at,
			})
		}
	}
}

func (f *fixture) store() {
	f.t.Helper()
	testutil.InsertEvents(f.t.Context(), f.t, f.ch.Conn, f.events...)
}

func (f *fixture) goal(p Project, name, kind string, filters ...*commonv1.PropertyFilter) goals.Goal {
	f.t.Helper()
	g, err := f.goals.Create(f.t.Context(), p.ID, name, commonv1.EventFilter_builder{Kind: &kind, Filters: filters}.Build())
	if err != nil {
		f.t.Fatalf("create a goal: %v", err)
	}
	return g
}

// incident is Ada's note about [start, end), or about start when end is zero.
func (f *fixture) incident(p Project, text string, start, end time.Time) {
	f.t.Helper()
	n := annotations.PersonNote{Text: text, Start: start, End: end, Category: commonannotationsv1.Category_CATEGORY_INCIDENT}
	if _, err := f.notes.Create(f.t.Context(), p.ID, f.ada, n); err != nil {
		f.t.Fatalf("create a note: %v", err)
	}
}

// pugNote is a note of pug's about [start, end).
func (f *fixture) pugNote(p Project, origin annotationsv1.Origin, start, end time.Time, details proto.Message) {
	f.t.Helper()
	if _, _, err := f.notes.WritePugNote(f.t.Context(), annotations.PugNoteWrite{
		ProjectID: p.ID, Origin: origin, GroupKey: "a key", EndedAfter: end, Span: annotations.Span{Start: start, End: end}, Text: "a note",
		Details: details, Emoji: string(rune(0x1F4E3)), Category: commonannotationsv1.Category_CATEGORY_TRAFFIC,
	}); err != nil {
		f.t.Fatalf("write pug's note: %v", err)
	}
}

// source is pug's note that referrer sent visitors over [start, end).
func (f *fixture) source(p Project, referrer string, visitors int64, start, end time.Time, outcome *annotationsv1.TrafficSourceOutcome) {
	f.t.Helper()
	f.pugNote(p, annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, start, end,
		annotationsv1.TrafficSourceDetails_builder{ReferrerDomain: &referrer, VisitorCount: &visitors, Outcome: outcome}.Build())
}

// burst is pug's note that n visitors, referred of whom a site sent, look automated. They came in the minute from at.
func (f *fixture) burst(p Project, at time.Time, n, referred int64) {
	f.t.Helper()
	f.burstOver(p, annotations.Span{Start: at, End: at.Add(time.Minute)}, n, referred)
}

// burstOver is the same of those who came during span. A project's bursts are written in their order.
func (f *fixture) burstOver(p Project, span annotations.Span, n, referred int64) {
	f.t.Helper()
	_, live, err := f.notes.CreateBurstNote(f.t.Context(), p.ID, "a setup", "Likely automated", span, span.Start,
		annotations.Live{EndedAfter: span.Start}, annotationsv1.BurstDetails_builder{NewVisitorCount: &n, ReferredVisitorCount: &referred}.Build())
	if err != nil || live != nil {
		f.t.Fatalf("write a burst note: %v, beside %v, want one of its own", err, live)
	}
}

func (f *fixture) summarize(t *testing.T, p Project, date, now time.Time) *findingsv1.WeekSummary {
	t.Helper()
	s, err := f.Summarize(t.Context(), p, date, now)
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	return s
}

func TestSummarize(t *testing.T) {
	f := setup(t)
	p := f.project("Asia/Kolkata")
	kolkata := zone(t, p.Timezone)
	// day is an hour of the day that comes n days after the week's Monday.
	day := func(n, hh int) time.Time { return time.Date(2026, 3, 9+n, hh, 0, 0, 0, kolkata) }

	// The first two of these days are the project's first, before the oldest of the weeks compared with.
	for n := -30; n < 7; n++ {
		kinds := []string{"page_view", "checkout_started"}
		if n > 2 {
			kinds = kinds[:1]
		}
		f.visit(p, day(n, 12), 10, nil, kinds...)
	}
	f.visit(p, day(1, 14), 90, map[string]string{"$referrerDomain": "news.example"}, "page_view", "checkout_started")
	f.visit(p, day(-30, 13), 1, nil, "sign_up")
	for _, n := range []int{-27, -20, -13, -6} {
		f.visit(p, day(n, 13), 3, nil, "sign_up")
	}
	f.visit(p, day(1, 13), 12, nil, "sign_up")
	f.events[len(f.events)-1].DistinctID = "cookieless-1" // who declined cookies
	// A week that doesn't count, since an incident marks it.
	f.visit(p, day(-11, 12), 200, nil, "page_view")
	f.incident(p, "Bots", day(-11, 0), day(-10, 0))
	f.store()

	signUp := f.goal(p, "Sign up", "sign_up")
	signedUp := func(n int64) *annotationsv1.TrafficSourceOutcome {
		return annotationsv1.TrafficSourceOutcome_builder{VisitorCount: proto.Int64(90), Goals: []*annotationsv1.GoalOutcome{
			annotationsv1.GoalOutcome_builder{GoalId: &signUp.ID, VisitorCount: &n}.Build(),
		}}.Build()
	}
	f.source(p, "news.example", 90, day(1, 14), day(2, 0), signedUp(5))
	f.source(p, "large.example", 400, day(2, 9), day(3, 0), signedUp(1)) // which comes second for it
	f.incident(p, "Card payments failed", day(2, 15), time.Time{})
	notes, _, err := f.notes.List(t.Context(), p.ID, day(0, 0), day(7, 0), 0, "")
	if err != nil || len(notes) != 3 {
		t.Fatalf("the week has %d notes, %v, want pug's two and Ada's", len(notes), err)
	}

	now := day(7, 8)
	span := commonv1.TimeRange_builder{From: timestamppb.New(day(0, 0)), To: timestamppb.New(day(7, 0))}.Build()
	want := findingsv1.WeekSummary_builder{
		TimeZone:  proto.String("Asia/Kolkata"),
		TimeRange: span,
		Filling:   proto.Bool(false),
		Quiet:     proto.Bool(false),
		Visitors: findingsv1.WeekVisitors_builder{
			VisitorCount: proto.Int64(160), UsualVisitorCount: proto.Float64(70), Usual: proto.Bool(false),
			DailyVisitorCounts: []int64{10, 100, 10, 10, 10, 10, 10}, UsualDailyVisitorCount: proto.Float64(10),
			EventKind: proto.String("page_view"),
		}.Build(),
		Worked: []*sharedannotationsv1.Annotation{annotations.ToShared(notes[0]), annotations.ToShared(notes[1])},
		WorkedSources: []*findingsv1.WeekSource{
			findingsv1.WeekSource_builder{AnnotationId: proto.String(notes[0].GetId()), VisitorCount: proto.Int64(90), StoodOut: proto.Bool(true)}.Build(),
			findingsv1.WeekSource_builder{AnnotationId: proto.String(notes[1].GetId()), VisitorCount: proto.Int64(400), StoodOut: proto.Bool(true)}.Build(),
		},
		WentWrong: []*sharedannotationsv1.Annotation{annotations.ToShared(notes[2])},
		StoppedEvents: []*sharedtrackinghealthv1.StoppedEvent{sharedtrackinghealthv1.StoppedEvent_builder{
			EventKind: proto.String("checkout_started"), VisitorCount: proto.Int64(370),
			LastEventTime: timestamppb.New(day(2, 12)), AutoCaptured: proto.Bool(false),
		}.Build()},
		Goals: []*findingsv1.WeekGoal{findingsv1.WeekGoal_builder{
			GoalId: &signUp.ID, DisplayName: proto.String("Sign up"),
			VisitorCount: proto.Int64(12), UsualVisitorCount: proto.Float64(3), Usual: proto.Bool(false),
		}.Build()},
		ComputeTime: timestamppb.New(now),
	}.Build()
	got := f.summarize(t, p, time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC), now)
	if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
		t.Errorf("Summarize (-want +got):\n%s", diff)
	}

	// What an assistant gets when it goes on to ask about the same count.
	finding, err := f.findings.(*findings.Service).Explain(t.Context(), p.ID, p.Timezone, findingsv1.ExplainRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event:       commonv1.EventFilter_builder{Kind: proto.String(got.GetVisitors().GetEventKind())}.Build(),
				Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
			}.Build()},
			IncludeCookieless: proto.Bool(true),
		}.Build(),
		TimeRange:   got.GetTimeRange(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build(), now)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if o := finding.GetObserved(); o.GetUserCount() != 160 || o.GetBaseline() != 70 || o.GetUsual() {
		t.Errorf("explained: %d people beside %v, usual %t, want what the summary says", o.GetUserCount(), o.GetBaseline(), o.GetUsual())
	}
}

func TestToStoppedEvents(t *testing.T) {
	seen := on(time.March, 7, 10)
	version := commonreleasesv1.Release_builder{Hostname: proto.String("app.example.com"), ReleaseTime: timestamppb.New(seen)}.Build()
	got := toStoppedEvents([]trackinghealth.Stopped{
		{Kind: "signup", Visitors: 20, LastSeen: seen, LastRelease: version},
		{Kind: "page_view", Visitors: 40, LastSeen: seen, AutoCaptured: true},
	})
	want := []*sharedtrackinghealthv1.StoppedEvent{
		sharedtrackinghealthv1.StoppedEvent_builder{
			EventKind: proto.String("signup"), VisitorCount: proto.Int64(20), LastEventTime: timestamppb.New(seen),
			AutoCaptured: proto.Bool(false), LastRelease: version,
		}.Build(),
		sharedtrackinghealthv1.StoppedEvent_builder{
			EventKind: proto.String("page_view"), VisitorCount: proto.Int64(40), LastEventTime: timestamppb.New(seen), AutoCaptured: proto.Bool(true),
		}.Build(),
	}
	if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
		t.Errorf("toStoppedEvents (-want +got):\n%s", diff)
	}
}

// Ten people come each day, in the week as before it, so each project has one thing at most that makes its week stand out.
func TestSummarizeWhatStandsOut(t *testing.T) {
	f := setup(t)
	// regular is a project whose visitors also send kind on the days first to last, counted from the week's Monday.
	regular := func(kind string, first, last int) Project {
		p := f.project("")
		for n := -30; n < 7; n++ {
			kinds := []string{"page_view"}
			if first <= n && n <= last {
				kinds = append(kinds, kind)
			}
			f.visit(p, on(3, 9+n, 12), 10, nil, kinds...)
		}
		return p
	}
	plain, noted, best, other := regular("click", -30, 6), regular("click", -30, 6), regular("click", -30, 6), regular("click", -30, 6)
	reached, stopped := regular("sign_up", 2, 2), regular("checkout_started", -30, 2)
	f.visit(reached, on(3, 9-30, 13), 1, nil, "sign_up") // without an earlier one, no week would count for it
	f.store()
	f.source(noted, "news.example", 40, on(3, 10, 9), on(3, 11, 0), nil)
	bestDay := func(p Project, visitors int64) {
		f.pugNote(p, annotationsv1.Origin_ORIGIN_MILESTONE, on(3, 10, 0), on(3, 11, 0), annotationsv1.MilestoneDetails_builder{
			BestDay: annotationsv1.BestDay_builder{PeakDayVisitorCount: &visitors, PeakDayStartTime: timestamppb.New(on(3, 10, 0))}.Build(),
		}.Build())
	}
	bestDay(best, 20)
	bestDay(other, 21) // Its server sent most of them, who saw no page.
	f.goal(reached, "Sign up", "sign_up")

	for _, tc := range []struct {
		name    string
		project Project
		want    string
	}{
		{"nothing", plain, "70 beside 70, usual, quiet"},
		{"a note of pug's", noted, "70 beside 70, usual"},
		{"a best day", best, "70 beside 70, usual"},
		{"a best day with over twice the visitors of its chart", other, "70 beside 70, usual, quiet"},
		{"a goal", reached, "70 beside 70, usual"},
		{"an event that stopped", stopped, "70 beside 70, usual"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := outline(f.summarize(t, tc.project, time.Time{}, on(3, 16, 8))); got != tc.want {
				t.Errorf("the week = %q, want %q", got, tc.want)
			}
		})
	}
}

// Robots alone neither make a week stand out nor an ordinary one of a bad one.
func TestSummarizeWithRobots(t *testing.T) {
	f := setup(t)
	cases := []struct {
		name           string
		kind           string
		people, robots int   // in the week: so many people a day, 30 of whom are usual, and the robots at once
		before         int   // robots in each of the weeks before, at once too
		noted          int64 // how many robots pug's note counts, when more than those came
		auto           map[string]string
		want           string
		project        Project
	}{
		{name: "that alone lift it", kind: "page_view", people: 30, robots: 270, want: "480 beside 210, 270 automated, quiet"},
		{name: "that make a bad week look good", kind: "page_view", people: 9, robots: 270, want: "333 beside 210, 270 automated, fewer without them"},
		{name: "that hide how few came", kind: "page_view", people: 18, robots: 84, want: "210 beside 210, 84 automated, fewer without them"},
		{name: "in a good week", kind: "page_view", people: 60, robots: 270, want: "690 beside 210, 270 automated, unusual"},
		{name: "in a bad week", kind: "page_view", people: 9, robots: 30, want: "93 beside 210, 30 automated, unusual"},
		{name: "in an ordinary week", kind: "page_view", people: 30, robots: 6, want: "216 beside 210, 6 automated, usual, quiet"},
		{
			name: "in every week, beside as many people as always", kind: "page_view", people: 30, robots: 270, before: 270,
			want: "480 beside 210, 270 automated, quiet",
		},
		{
			name: "in every week, beside fewer people", kind: "page_view", people: 9, robots: 400, before: 270,
			want: "463 beside 210, 400 automated, fewer without them",
		},
		{
			name: "only in the weeks before, beside as many people as always", kind: "page_view", people: 30, before: 270,
			want: "210 beside 210, usual, quiet",
		},
		{name: "only in the weeks before, beside fewer people", kind: "page_view", people: 9, before: 270, want: "63 beside 210, unusual"},
		{name: "only in the weeks before, beside more people", kind: "page_view", people: 60, before: 270, want: "420 beside 210, unusual"},
		{name: "whom the chart has fewer of than the note", kind: "page_view", people: 9, robots: 30, noted: 500, want: "93 beside 210, 93 automated, unusual"},
		{
			name: "on the web site of an app", kind: "screen_view", people: 60, robots: 420, auto: map[string]string{"$country": "NP"},
			want: "420 beside 210, unusual, NP 420 beside 0",
		},
	}
	robotsCame := on(3, 10, 14)
	for i := range cases {
		c := &cases[i]
		c.project = f.project("")
		for n := -30; n < 7; n++ {
			if n < 0 {
				f.visit(c.project, on(3, 9+n, 12), 30, nil, c.kind)
			} else {
				f.visit(c.project, on(3, 9+n, 12), c.people, c.auto, c.kind)
			}
		}
		// They all came from one country, which no summary may name for that.
		singapore := map[string]string{"$country": "SG"}
		f.visit(c.project, robotsCame, c.robots, singapore, "page_view")
		for back := 1; back <= weeksBefore; back++ {
			f.visit(c.project, robotsCame.AddDate(0, 0, -7*back), c.before, singapore, "page_view")
		}
	}
	alone := cases[0].project
	for n := -30; n < 7; n++ {
		f.visit(alone, on(3, 9+n, 13), 1, nil, "sign_up")
	}
	f.store()
	for _, c := range cases {
		for back := weeksBefore; back >= 1 && c.before > 0; back-- {
			f.burst(c.project, robotsCame.AddDate(0, 0, -7*back), int64(c.before), 0)
		}
		if c.robots > 0 {
			f.burst(c.project, robotsCame, max(c.noted, int64(c.robots)), 0)
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := f.summarize(t, c.project, time.Time{}, on(3, 16, 8))
			if got := outline(s); got != c.want {
				t.Errorf("the week = %q, want %q", got, c.want)
			}
			if got := s.GetVisitors().GetUsualDailyVisitorCount(); got != 30 {
				t.Errorf("%v visitors on a usual day, want 30", got)
			}
		})
	}

	// They saw pages, and signed up for nothing.
	seen, signUp := f.goal(alone, "See a page", "page_view"), f.goal(alone, "Sign up", "sign_up")
	want := []*findingsv1.WeekGoal{
		findingsv1.WeekGoal_builder{
			GoalId: &seen.ID, DisplayName: proto.String("See a page"), VisitorCount: proto.Int64(480), UsualVisitorCount: proto.Float64(210),
		}.Build(),
		findingsv1.WeekGoal_builder{
			GoalId: &signUp.ID, DisplayName: proto.String("Sign up"), VisitorCount: proto.Int64(7), UsualVisitorCount: proto.Float64(7), Usual: proto.Bool(true),
		}.Build(),
	}
	if diff := cmp.Diff(want, f.summarize(t, alone, time.Time{}, on(3, 16, 8)).GetGoals(), protocmp.Transform()); diff != "" {
		t.Errorf("goals beside robots (-want +got):\n%s", diff)
	}
}

// A burst's note doesn't say how many of its visitors came before a midnight. So a week that one reaches into gives no number,
// and compares itself with others only as far as they make no difference. An earlier one isn't compared with.
func TestSummarizeRobotsOverAnEdge(t *testing.T) {
	f := setup(t)
	monday, next := on(3, 9, 0), on(3, 16, 0)
	cases := []struct {
		name           string
		people, robots int       // so many people a day in the week, as above, and the robots at once
		edge           time.Time // the midnight that the robots came around, a minute from it
		want           string
		project        Project
	}{
		{name: "into a good week", people: 30, robots: 60, edge: monday, want: "270 beside 210, quiet"},
		{name: "out of a good week", people: 30, robots: 60, edge: next, want: "270 beside 210, quiet"},
		{name: "that may hide how few came", people: 9, robots: 150, edge: next, want: "213 beside 210, quiet"},
		{name: "into a bad week", people: 9, robots: 30, edge: monday, want: "93 beside 210, unusual"},
		{name: "between two weeks before", people: 30, robots: 150, edge: on(3, 2, 0), want: "210 beside 210, usual, quiet"},
	}
	for i := range cases {
		c := &cases[i]
		c.project = f.project("")
		for n := -30; n < 7; n++ {
			people := 30
			if n >= 0 {
				people = c.people
			}
			f.visit(c.project, on(3, 9+n, 12), people, nil, "page_view")
		}
		came := c.edge.Add(time.Minute)
		if c.edge.Equal(next) {
			came = c.edge.Add(-time.Minute)
		}
		f.visit(c.project, came, c.robots, nil, "page_view")
	}
	f.store()
	for _, c := range cases {
		f.burstOver(c.project, annotations.Span{Start: c.edge.Add(-2 * time.Minute), End: c.edge.Add(2 * time.Minute)}, int64(c.robots), 0)
		f.goal(c.project, "See a page", "page_view")
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := f.summarize(t, c.project, time.Time{}, on(3, 16, 8))
			if got := outline(s); got != c.want {
				t.Errorf("the week = %q, want %q", got, c.want)
			}
			if day, goal := s.GetVisitors().GetUsualDailyVisitorCount(), s.GetGoals()[0].GetUsualVisitorCount(); day != 30 || goal != 210 {
				t.Errorf("usually %v visitors a day, and %v who see a page, want 30 and 210", day, goal)
			}
		})
	}
}

// A robot that stayed over a midnight is in two of the chart's days, and its burst's note doesn't say how many did. So an
// earlier week with such a burst leaves the usual day unknown. The project's days are Kolkata's.
func TestSummarizeRobotsOverAMidnight(t *testing.T) {
	f := setup(t)
	kolkata := zone(t, "Asia/Kolkata")
	march := func(d, hh, mm int) time.Time { return time.Date(2026, 3, d, hh, mm, 0, 0, kolkata) }
	cases := []struct {
		name     string
		kind     string    // what the people send
		at       time.Time // the robots see a page a minute before it, and one at it
		want     string
		usualDay float64 // 0 for unknown
		project  Project
	}{
		{name: "in a week before", kind: "page_view", at: march(4, 0, 0), want: "210 beside 210, usual, quiet"},
		{name: "in the week", kind: "page_view", at: march(11, 0, 0), want: "310 beside 210, 100 automated, quiet", usualDay: 30},
		{name: "only by UTC", kind: "page_view", at: march(4, 5, 30), want: "210 beside 210, usual, quiet", usualDay: 30},
		{name: "on the web site of an app", kind: "screen_view", at: march(4, 0, 0), want: "210 beside 210, usual, quiet", usualDay: 30},
	}
	for i := range cases {
		c := &cases[i]
		c.project = f.project("Asia/Kolkata")
		for d := 9 - 30; d < 16; d++ {
			f.visit(c.project, march(d, 12, 0), 30, nil, c.kind)
		}
		came := len(f.events)
		f.visit(c.project, c.at.Add(-time.Minute), 100, nil, "page_view")
		for _, e := range f.events[came:] {
			e.EventID, e.OccurTime = uuid.NewString(), c.at
			f.events = append(f.events, e)
		}
	}
	f.store()
	for _, c := range cases {
		f.burstOver(c.project, annotations.Span{Start: c.at.Add(-time.Minute), End: c.at}, 100, 0)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := f.summarize(t, c.project, time.Time{}, march(16, 8, 0))
			if got := outline(s); got != c.want {
				t.Errorf("the week = %q, want %q", got, c.want)
			}
			if v := s.GetVisitors(); v.GetUsualDailyVisitorCount() != c.usualDay || v.HasUsualDailyVisitorCount() != (c.usualDay > 0) {
				t.Errorf("a usual day = %v, want %v", v.GetUsualDailyVisitorCount(), c.usualDay)
			}
		})
	}
}

// Robots don't make a site busy, in the week or before it. Usually 40 people come in one, too few to judge whether fewer did.
func TestSummarizeAFewPeopleBesideRobots(t *testing.T) {
	f := setup(t)
	tuesday, wednesday := on(3, 10, 14), on(3, 11, 12)
	cases := []struct {
		name                   string
		people, robots, before int // people and robots in the week, and robots in each before it
		want                   string
		project                Project
	}{
		{name: "in the week", people: 10, robots: 70, want: "80 beside 40, 70 automated, quiet"},
		{name: "in every week before", people: 40, before: 70, want: "40 beside 40, quiet"},
	}
	for i := range cases {
		c := &cases[i]
		c.project = f.project("")
		for back := range weeksBefore + 1 {
			people, signedUp, robots := 40, 20, c.before
			if back == 0 {
				people, signedUp, robots = c.people, 3, c.robots
			}
			f.visit(c.project, wednesday.AddDate(0, 0, -7*back), signedUp, nil, "page_view", "sign_up")
			f.visit(c.project, wednesday.AddDate(0, 0, -7*back), people-signedUp, nil, "page_view")
			f.visit(c.project, tuesday.AddDate(0, 0, -7*back), robots, nil, "page_view")
		}
		// The week with the first day in it doesn't count.
		f.visit(c.project, wednesday.AddDate(0, 0, -7*weeksBefore-3), 1, nil, "page_view", "sign_up")
	}
	f.store()
	for _, c := range cases {
		for back := weeksBefore; back >= 1 && c.before > 0; back-- {
			f.burst(c.project, tuesday.AddDate(0, 0, -7*back), int64(c.before), 0)
		}
		if c.robots > 0 {
			f.burst(c.project, tuesday, int64(c.robots), 0)
		}
		f.goal(c.project, "Sign up", "sign_up")
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := f.summarize(t, c.project, time.Time{}, on(3, 16, 8))
			if got := outline(s); got != c.want {
				t.Errorf("the week = %q, want %q", got, c.want)
			}
			if g := s.GetGoals()[0]; g.GetVisitorCount() != 3 || g.GetUsualVisitorCount() != 20 || g.HasUsual() {
				t.Errorf("the goal = %v, want 3 beside 20, and not judged where so few came", g)
			}
		})
	}
}

// Nobody knows how many robots reached a goal about page views, so an earlier week with some doesn't count for one. They
// reached no goal about another event.
func TestSummarizeAGoalAfterRobots(t *testing.T) {
	f := setup(t)
	tuesday, wednesday := on(3, 10, 14), on(3, 11, 12)
	pricing := map[string]string{"$pathname": "/pricing"}
	cases := []struct {
		name    string
		reached int               // how many of the week's 60 people reached both goals, where 40 usually do
		weeks   int               // how many of the 4 weeks before had 270 robots
		saw     map[string]string // the page that those saw
		want    string
		project Project
	}{
		{name: "that reached it each week", reached: 40, weeks: 4, saw: pricing, want: "prices 40, sign up 40 beside 40 usual"},
		{name: "in two weeks", reached: 10, weeks: 2, want: "prices 10 beside 40 unusual, sign up 10 beside 40 unusual"},
		{name: "in three weeks", reached: 10, weeks: 3, want: "prices 10, sign up 10 beside 40 unusual"},
	}
	for i := range cases {
		c := &cases[i]
		c.project = f.project("")
		for back := range weeksBefore + 1 {
			reached, came := 40, wednesday.AddDate(0, 0, -7*back)
			if back == 0 {
				reached = c.reached
			}
			f.visit(c.project, came, reached, pricing, "page_view", "sign_up")
			f.visit(c.project, came, 60-reached, nil, "page_view")
			if back > 0 && back <= c.weeks {
				f.visit(c.project, tuesday.AddDate(0, 0, -7*back), 270, c.saw, "page_view")
			}
		}
		// The week with the first day in it doesn't count.
		f.visit(c.project, wednesday.AddDate(0, 0, -7*weeksBefore-3), 1, pricing, "page_view", "sign_up")
	}
	f.store()
	for _, c := range cases {
		for back := c.weeks; back >= 1; back-- {
			f.burst(c.project, tuesday.AddDate(0, 0, -7*back), 270, 0)
		}
		f.goal(c.project, "prices", "page_view", commonv1.PropertyFilter_builder{
			Property: proto.String("$pathname"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("/pricing"),
		}.Build())
		f.goal(c.project, "sign up", "sign_up")
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var parts []string
			for _, g := range f.summarize(t, c.project, time.Time{}, on(3, 16, 8)).GetGoals() {
				part := fmt.Sprintf("%s %d", g.GetDisplayName(), g.GetVisitorCount())
				if g.HasUsualVisitorCount() {
					part += fmt.Sprintf(" beside %v", g.GetUsualVisitorCount())
				}
				if g.HasUsual() {
					part += " " + usualOrNot[g.GetUsual()]
				}
				parts = append(parts, part)
			}
			if got := strings.Join(parts, ", "); got != c.want {
				t.Errorf("the goals = %q, want %q", got, c.want)
			}
		})
	}
}

// A site sent them, or so they say. Pug notes them as robots, and where they are many also as a surge from it.
func TestSummarizeRobotsWithAReferrer(t *testing.T) {
	f := setup(t)
	came := on(3, 10, 14)
	cases := []struct {
		name    string
		robots  int64 // of the 200 that the site sent
		surge   bool  // whether pug noted the site too
		want    string
		project Project
	}{
		{name: "all of a surge", robots: 200, surge: true, want: "410 beside 210, 200 automated, quiet"},
		{name: "no surge", robots: 200, want: "410 beside 210, 200 automated, quiet"},
		{name: "half of a surge", robots: 100, surge: true, want: "410 beside 210, 100 automated, unusual"},
		{name: "half, and no surge", robots: 100, want: "410 beside 210, 100 automated, unusual, robots.example 200 beside 0"},
	}
	for i := range cases {
		p := f.project("")
		for n := -30; n < 7; n++ {
			f.visit(p, on(3, 9+n, 12), 30, nil, "page_view")
		}
		f.visit(p, came, 200, map[string]string{"$referrerDomain": "robots.example"}, "page_view")
		f.burst(p, came, cases[i].robots, cases[i].robots)
		if cases[i].surge {
			f.source(p, "robots.example", 200, came, came.Add(30*time.Minute), nil)
		}
		cases[i].project = p
	}
	f.store()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := f.summarize(t, c.project, time.Time{}, on(3, 16, 8))
			if got := outline(s); got != c.want || len(s.GetWorked()) > 0 {
				t.Errorf("the week = %q, and %d notes about what worked, want %q and none", got, len(s.GetWorked()), c.want)
			}
		})
	}
}

// They all opened a page that nobody had before, so pug notes that too.
func TestSummarizeRobotsOnANewPage(t *testing.T) {
	f := setup(t)
	tuesday := on(3, 10, 14)
	cases := []struct {
		name    string
		robots  int       // of the page's 200 visitors, the rest of whom came on the Tuesday
		came    time.Time // when the robots did
		want    string
		worked  int
		project Project
	}{
		{name: "all of its visitors", robots: 200, came: tuesday, want: "410 beside 210, 200 automated, quiet"},
		{name: "half of them", robots: 100, came: tuesday, want: "410 beside 210, 100 automated, unusual"},
		{name: "less than half", robots: 99, came: tuesday, want: "410 beside 210, 99 automated, unusual", worked: 1},
		{name: "half of them, on the Sunday before", robots: 100, came: on(3, 8, 14), want: "310 beside 210, unusual"},
		{name: "all of its visitors, a week before", robots: 200, came: tuesday.AddDate(0, 0, -7), want: "210 beside 210, usual, quiet"},
	}
	for i := range cases {
		p := f.project("")
		for n := -30; n < 7; n++ {
			f.visit(p, on(3, 9+n, 12), 30, nil, "page_view")
		}
		page, came, robots, last := map[string]string{"$pathname": "/new"}, cases[i].came, cases[i].robots, tuesday
		if robots == 200 {
			last = came
		}
		f.visit(p, came, robots, page, "page_view")
		f.visit(p, tuesday, 200-robots, page, "page_view")
		f.burst(p, came, int64(robots), 0)
		f.pugNote(p, annotationsv1.Origin_ORIGIN_PAGE_LAUNCH, came, last.Add(30*time.Minute), annotationsv1.PageLaunchDetails_builder{
			Path: proto.String("/new"), VisitorCount: proto.Int64(200), PeakDayVisitorCount: proto.Int64(200),
			FirstViewTime: timestamppb.New(came), PeakDayStartTime: timestamppb.New(last.Truncate(24 * time.Hour)),
		}.Build())
		cases[i].project = p
	}
	f.store()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := f.summarize(t, c.project, time.Time{}, on(3, 16, 8))
			if got := outline(s); got != c.want || len(s.GetWorked()) != c.worked {
				t.Errorf("the week = %q, and %d notes about what worked, want %q and %d", got, len(s.GetWorked()), c.want, c.worked)
			}
		})
	}
}

// Sunday's surge went on into Monday, and each week tells its own part of it.
func TestSummarizeASurgeOverMidnight(t *testing.T) {
	f := setup(t)
	sunday, monday := on(3, 8, 20), on(3, 9, 1)
	surge := func(left int) Project {
		p := f.project("")
		for n := -37; n < 7; n++ {
			f.visit(p, on(3, 9+n, 12), 50, nil, "page_view")
		}
		news := map[string]string{"$referrerDomain": "news.example"}
		f.visit(p, sunday, 300, news, "page_view")
		f.visit(p, monday, left, news, "page_view")
		// Others came in those hours too, by themselves and from another site.
		f.visit(p, sunday, 3, nil, "page_view")
		f.visit(p, monday, 3, map[string]string{"$referrerDomain": "blog.example"}, "page_view")
		f.source(p, "news.example", int64(300+left), sunday, monday.Add(30*time.Minute),
			annotationsv1.TrafficSourceOutcome_builder{UsualVisitorCount: proto.Int64(28 * 50)}.Build())
		return p
	}
	long, short := surge(40), surge(4)
	f.store()
	for _, tc := range []struct {
		name    string
		project Project
		date    time.Time
		want    string
	}{
		{"the week it began in", long, on(3, 2, 0), "300, stood out"},
		{"the week it ended in", long, on(3, 9, 0), "40, stood out"},
		{"a week with little of it", short, on(3, 9, 0), "4, quiet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := f.summarize(t, tc.project, tc.date, on(3, 16, 8))
			if len(s.GetWorked()) != 1 || len(s.GetWorkedSources()) != 1 {
				t.Fatalf("the week has %v and %v, want the surge", s.GetWorked(), s.GetWorkedSources())
			}
			source := s.GetWorkedSources()[0]
			got := strconv.FormatInt(source.GetVisitorCount(), 10)
			if source.GetStoodOut() {
				got += ", stood out"
			}
			if s.GetQuiet() {
				got += ", quiet"
			}
			if got != tc.want || source.GetAnnotationId() != s.GetWorked()[0].GetId() {
				t.Errorf("the surge = %q of note %s, want %q of %s", got, source.GetAnnotationId(), tc.want, s.GetWorked()[0].GetId())
			}
		})
	}
}

func TestSummarizeSmall(t *testing.T) {
	f := setup(t)
	nepal := map[string]string{"$country": "NP"}
	cases := []struct {
		name    string
		first   int   // the visitors of its first day, the Sunday before those weeks, 1 unless set
		before  []int // each earlier week's visitors, the latest first
		week    int
		auto    map[string]string
		want    string
		project Project
	}{
		{name: "a usual week", before: []int{70, 70, 70, 70}, week: 72, want: "72 beside 70, usual, quiet"},
		{name: "a second week", before: []int{70}, week: 200, auto: nepal, want: "200, quiet"},
		{name: "few visitors", before: []int{12, 11, 12, 13}, week: 40, auto: nepal, want: "40 beside 12, quiet, NP 40 beside 12"},
		{name: "few visitors since its first day", first: 300, before: []int{12, 11, 13}, week: 40, want: "40 beside 12, quiet"},
		{name: "a bad week", before: []int{120, 118, 121, 120}, week: 30, want: "30 beside 119.75, unusual"},
		{name: "a week in which nobody came", before: []int{70, 70, 70, 70}, want: "0 beside 70, unusual"},
	}
	wednesday := on(3, 11, 12)
	for i := range cases {
		c := &cases[i]
		c.project = f.project("")
		f.visit(c.project, wednesday, c.week, c.auto, "page_view")
		for k, n := range c.before {
			f.visit(c.project, wednesday.AddDate(0, 0, -7*(k+1)), n, c.auto, "page_view")
		}
		// The week with the first day in it doesn't count.
		f.visit(c.project, wednesday.AddDate(0, 0, -7*len(c.before)-3), max(c.first, 1), c.auto, "page_view")
	}
	// Orders alone, sent by a server.
	shop := f.project("")
	f.visit(shop, wednesday, 40, nil, "order_paid")
	for k := range 4 {
		f.visit(shop, wednesday.AddDate(0, 0, -7*(k+1)), 3, nil, "order_paid")
	}
	f.visit(shop, wednesday.AddDate(0, 0, -7*4-3), 1, nil, "order_paid")
	f.goal(shop, "Order", "order_paid")
	f.store()

	now := on(3, 16, 8)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := outline(f.summarize(t, c.project, time.Time{}, now)); got != c.want {
				t.Errorf("the week = %q, want %q", got, c.want)
			}
		})
	}
	t.Run("no visitors", func(t *testing.T) {
		s := f.summarize(t, shop, time.Time{}, now)
		if got, want := outline(s), "none, quiet"; got != want {
			t.Errorf("the week = %q, want %q", got, want)
		}
		if g := s.GetGoals()[0]; g.GetVisitorCount() != 40 || g.GetUsualVisitorCount() != 3 || g.HasUsual() {
			t.Errorf("the goal = %v, want 40 beside 3, and not judged where so few came", g)
		}
	})
}

// Five large countries have an ordinary week, and each still moves further than the one that doesn't.
func TestSummarizeLooksPastOrdinaryMoves(t *testing.T) {
	f := setup(t)
	p, wednesday := f.project(""), on(3, 11, 12)
	f.visit(p, wednesday.AddDate(0, 0, -7*4-3), 1, nil, "page_view") // its first day, whose week doesn't count
	for country, n := range map[string]int{"US": 239, "IN": 239, "BR": 239, "DE": 167, "FR": 167, "NP": 30} {
		auto := map[string]string{"$country": country}
		f.visit(p, wednesday, n, auto, "page_view")
		for k := 1; k <= 4 && country != "NP"; k++ {
			f.visit(p, wednesday.AddDate(0, 0, -7*k), 200, auto, "page_view")
		}
	}
	f.store()
	if got, want := outline(f.summarize(t, p, time.Time{}, on(3, 16, 8))), "1081 beside 1000, usual, quiet, NP 30 beside 0"; got != want {
		t.Errorf("the week = %q, want %q", got, want)
	}
}

// Tehran's clocks skipped midnight on Monday, March 22, 2021. The week before ends at 1:00, so findings compare it with
// every other week, up to 1:00 too, or two would overlap. A usual day is one of those weeks.
func TestSummarizeAWeekThatEndsLate(t *testing.T) {
	f := setup(t)
	p := f.project("Asia/Tehran")
	tehran := zone(t, p.Timezone)
	march := func(d, hh, mm int) time.Time { return time.Date(2021, 3, d, hh, mm, 0, 0, tehran) }
	f.visit(p, march(17, 12, 0), 70, nil, "page_view")
	for back := 14; back <= 56; back += 14 {
		f.visit(p, march(17-back, 12, 0), 63, nil, "page_view")
		f.visit(p, march(22-back, 0, 30), 7, nil, "page_view")
		f.visit(p, march(24-back, 12, 0), 140, nil, "page_view") // in the week after, which it isn't compared with
	}
	f.visit(p, march(13-56, 12, 0), 1, nil, "page_view") // its first day, whose week doesn't count
	f.store()
	s := f.summarize(t, p, time.Time{}, march(22, 8, 0))
	if got, want := outline(s), "70 beside 70, usual, quiet"; got != want {
		t.Errorf("the week = %q, want %q", got, want)
	}
	if got := s.GetVisitors().GetUsualDailyVisitorCount(); got != 10 {
		t.Errorf("%v visitors on a usual day, want 10", got)
	}
}

var usualOrNot = map[bool]string{true: "usual", false: "unusual"}

// outline is a summary's visitors, whether it was quiet and what else moved, in words.
func outline(s *findingsv1.WeekSummary) string {
	v := s.GetVisitors()
	visitors := "none"
	if s.HasVisitors() {
		visitors = strconv.FormatInt(v.GetVisitorCount(), 10)
	}
	if v.HasUsualVisitorCount() {
		visitors += fmt.Sprintf(" beside %v", v.GetUsualVisitorCount())
	}
	parts := []string{visitors}
	if v.HasAutomatedVisitorCount() {
		parts = append(parts, fmt.Sprintf("%d automated", v.GetAutomatedVisitorCount()))
	}
	if v.HasUsual() {
		parts = append(parts, usualOrNot[v.GetUsual()])
	}
	if v.GetFewerWithoutAutomated() {
		parts = append(parts, "fewer without them")
	}
	if s.GetQuiet() {
		parts = append(parts, "quiet")
	}
	for _, c := range s.GetChanges() {
		parts = append(parts, fmt.Sprintf("%s %d beside %v", c.GetValue(), c.GetVisitorCount(), c.GetUsualVisitorCount()))
	}
	return strings.Join(parts, ", ")
}

// failing fails to count kind.
type failing struct {
	explainer
	kind string
	err  error
}

func (f failing) Count(ctx context.Context, projectID, timezone string, req *findingsv1.ExplainRequest, now time.Time, values int) (*findingsv1.Finding, error) {
	if req.GetSpec().GetEvents()[0].GetEvent().GetKind() == f.kind {
		return nil, fmt.Errorf("count: %w", f.err)
	}
	return f.explainer.Count(ctx, projectID, timezone, req, now, values)
}

func TestSummarizeAGoalThatFails(t *testing.T) {
	f := setup(t)
	p := f.project("")
	click, signUp := f.goal(p, "Click", "click"), f.goal(p, "Sign up", "sign_up")
	now, whole := on(3, 16, 8), f.findings

	f.findings = failing{whole, "click", insights.ErrTooManyRows}
	want := []*findingsv1.WeekGoal{
		findingsv1.WeekGoal_builder{GoalId: &click.ID, DisplayName: proto.String("Click")}.Build(),
		findingsv1.WeekGoal_builder{GoalId: &signUp.ID, DisplayName: proto.String("Sign up"), VisitorCount: proto.Int64(0)}.Build(),
	}
	if diff := cmp.Diff(want, f.summarize(t, p, time.Time{}, now).GetGoals(), protocmp.Transform()); diff != "" {
		t.Errorf("goals, one with too many rows to read (-want +got):\n%s", diff)
	}

	broken := errors.New("broken")
	f.findings = failing{whole, "click", broken}
	if s, err := f.Summarize(t.Context(), p, time.Time{}, now); !errors.Is(err, broken) {
		t.Errorf("Summarize = %v, %v, want the error", s, err)
	}
}

func TestSummarizeAWeekThatIsNotOver(t *testing.T) {
	f := setup(t)
	p := f.project("")
	wednesday, end := on(3, 11, 9), on(3, 16, 0)
	if s, err := f.Summarize(t.Context(), p, on(3, 9, 0), end.Add(-time.Second)); !errors.Is(err, ErrNotOver) {
		t.Errorf("a second before its end: %v, %v, want ErrNotOver", s, err)
	}
	if s := f.summarize(t, p, on(3, 9, 0), end); !s.GetFilling() || !s.GetTimeRange().GetTo().AsTime().Equal(end) {
		t.Errorf("as it ends = %v, want that week, still filling", s)
	}
	if s := f.summarize(t, p, time.Time{}, wednesday); !s.GetTimeRange().GetFrom().AsTime().Equal(on(3, 2, 0)) {
		t.Errorf("no date = the week from %v, want the last whole one", s.GetTimeRange().GetFrom().AsTime())
	}
}
