package findings

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

const release = commonannotationsv1.Category_CATEGORY_RELEASE

// moment is a person's note at one time.
func moment(at time.Time) *annotationsv1.Annotation {
	return note("n", release, "2.4 is out", at, time.Time{})
}

func surge(start, end time.Time) *annotationsv1.Annotation {
	return pugNote("n", annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, start, end)
}

// december is a time of December 2026, whose 1st is a Tuesday.
func december(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, time.UTC)
}

func TestAroundNote(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	october := func(day, hour int) time.Time { return time.Date(2026, 10, day, hour, 0, 0, 0, berlin) }
	tests := []struct {
		name  string
		note  *annotationsv1.Annotation
		now   time.Time
		loc   *time.Location
		after string
		weeks []string // the nearest two
	}{
		{
			name:  "a moment weeks ago: the 7 days after it",
			note:  moment(december(1, 15, 0)),
			now:   december(20, 0, 0),
			after: "Dec 1 15:00 to Dec 8 15:00 (168h)",
			weeks: []string{"Nov 24 15:00 to Dec 1 15:00 (168h)", "Nov 17 15:00 to Nov 24 15:00 (168h)"},
		},
		{
			name:  "a moment 37 hours and 40 minutes ago: the whole hours, against the same ones a week before",
			note:  moment(december(1, 15, 0)),
			now:   december(3, 4, 40),
			after: "Dec 1 15:00 to Dec 3 04:00 (37h)",
			weeks: []string{"Nov 24 15:00 to Nov 26 04:00 (37h)", "Nov 17 15:00 to Nov 19 04:00 (37h)"},
		},
		{
			name:  "a moment a day ago",
			note:  moment(december(1, 15, 0)),
			now:   december(2, 15, 0),
			after: "Dec 1 15:00 to Dec 2 15:00 (24h)",
			weeks: []string{"Nov 24 15:00 to Nov 25 15:00 (24h)", "Nov 17 15:00 to Nov 18 15:00 (24h)"},
		},
		{
			name:  "a range of 40 seconds, a day after it began: a moment, at its start",
			note:  note("n", release, "Restart", december(1, 15, 0), december(1, 15, 0).Add(40*time.Second)),
			now:   december(2, 15, 0),
			after: "Dec 1 15:00 to Dec 2 15:00 (24h)",
			weeks: []string{"Nov 24 15:00 to Nov 25 15:00 (24h)", "Nov 17 15:00 to Nov 18 15:00 (24h)"},
		},
		{
			name:  "a range that ends now: the range, against the same weekdays",
			note:  note("n", release, "Winter sale", december(4, 0, 0), december(7, 0, 0)),
			now:   december(7, 0, 0),
			after: "Dec 4 00:00 to Dec 7 00:00 (72h)",
			weeks: []string{"Nov 27 00:00 to Nov 30 00:00 (72h)", "Nov 20 00:00 to Nov 23 00:00 (72h)"},
		},
		{
			name:  "a range of ten days: two weeks apart, so that none overlaps another",
			note:  note("n", release, "Winter sale", december(1, 0, 0), december(11, 0, 0)),
			now:   december(20, 0, 0),
			after: "Dec 1 00:00 to Dec 11 00:00 (240h)",
			weeks: []string{"Nov 17 00:00 to Nov 27 00:00 (240h)", "Nov 3 00:00 to Nov 13 00:00 (240h)"},
		},
		{
			name:  "a range of 35 days, one of them 25 hours long",
			note:  note("n", release, "Autumn sale", october(1, 0), october(36, 0)),
			now:   december(20, 0, 0),
			loc:   berlin,
			after: "Oct 1 00:00 to Nov 5 00:00 (841h)",
			weeks: []string{"Aug 27 00:00 to Oct 1 00:00 (840h)", "Jul 23 00:00 to Aug 27 00:00 (840h)"},
		},
		{
			name:  "the clocks go back in the week after a moment: 7 local days",
			note:  moment(october(23, 12)),
			now:   december(1, 0, 0),
			loc:   berlin,
			after: "Oct 23 12:00 to Oct 30 12:00 (169h)",
			weeks: []string{"Oct 16 12:00 to Oct 23 12:00 (168h)", "Oct 9 12:00 to Oct 16 12:00 (168h)"},
		},
		{
			name:  "a surge weeks ago: the 7 days after it ended, against those right before it began",
			note:  surge(december(1, 5, 30), december(2, 16, 30)),
			now:   december(20, 0, 0),
			after: "Dec 2 16:30 to Dec 9 16:30 (168h)",
			weeks: []string{"Nov 24 05:30 to Dec 1 05:30 (168h)", "Nov 17 05:30 to Nov 24 05:30 (168h)"},
		},
		{
			name:  "a surge that ended 39 and a half hours ago: the same hours a week before",
			note:  surge(december(1, 5, 30), december(2, 16, 30)),
			now:   december(4, 8, 0),
			after: "Dec 2 16:30 to Dec 4 07:30 (39h)",
			weeks: []string{"Nov 25 16:30 to Nov 27 07:30 (39h)", "Nov 18 16:30 to Nov 20 07:30 (39h)"},
		},
		{
			name:  "a surge so long that the same hours a week before still hold part of it: a week earlier",
			note:  surge(december(1, 5, 30), december(6, 16, 30)),
			now:   december(8, 17, 0),
			after: "Dec 6 16:30 to Dec 8 16:30 (48h)",
			weeks: []string{"Nov 22 16:30 to Nov 24 16:30 (48h)", "Nov 15 16:30 to Nov 17 16:30 (48h)"},
		},
		{
			name:  "a new version pug saw at 14:20: the 7 days from then, against those right before the version it replaced was last seen",
			note:  pugNote("n", annotationsv1.Origin_ORIGIN_RELEASE, december(1, 14, 5), december(1, 14, 20)),
			now:   december(20, 0, 0),
			after: "Dec 1 14:20 to Dec 8 14:20 (168h)",
			weeks: []string{"Nov 24 14:05 to Dec 1 14:05 (168h)", "Nov 17 14:05 to Nov 24 14:05 (168h)"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loc := tt.loc
			if loc == nil {
				loc = time.UTC
			}
			window, weeks, err := aroundNote(tt.note, 2, tt.now, loc)
			if err != nil {
				t.Fatalf("aroundNote: %v", err)
			}
			span := func(w insights.TimeWindow) string {
				const layout = "Jan 2 15:04"
				return fmt.Sprintf("%s to %s (%gh)", w.From.In(loc).Format(layout), w.To.In(loc).Format(layout), w.To.Sub(w.From).Hours())
			}
			var got []string
			for _, w := range weeks {
				got = append(got, span(w.window))
			}
			if span(window) != tt.after || !slices.Equal(got, tt.weeks) {
				t.Errorf("after %s, against %q\nwant  %s, against %q", span(window), got, tt.after, tt.weeks)
			}
		})
	}
}

func TestAroundNote_NothingToCompare(t *testing.T) {
	const (
		early   = "Less than a day has passed since this note. Ask again once one has."
		running = "This note isn't over yet. Ask again once it is, or send a time_range."
		long    = "This note lasted over 35 days, too long to compare with the weeks before it. Send a time_range of at most 35 days."
		other   = "The days of a note like this one can't be compared with the weeks before. Send a time_range instead."
	)
	now := december(20, 12, 0)
	hours := func(n float64) time.Time { return now.Add(-time.Duration(n * float64(time.Hour))) }
	tests := []struct {
		name string
		note *annotationsv1.Annotation
		want string
	}{
		{"a moment a minute short of a day ago", moment(hours(24).Add(time.Minute)), early},
		{"a moment tomorrow", moment(hours(-24)), early},
		{"a surge that ended five hours ago", surge(hours(60), hours(5)), early},
		{"a range that goes on", ongoing("n", release, hours(60)), running},
		{"a range that ends tomorrow", note("n", release, "Winter sale", hours(60), hours(-24)), running},
		{"a range of 36 days", note("n", release, "Winter sale", hours(37*24), hours(24)), long},
		{"a burst", pugNote("n", annotationsv1.Origin_ORIGIN_BURST, hours(60), hours(59)), other},
		{"a traffic gap", pugNote("n", annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, hours(60), hours(50)), other},
		{"a milestone", pugNote("n", annotationsv1.Origin_ORIGIN_MILESTONE, hours(60), hours(36)), other},
		{"a page launch", pugNote("n", annotationsv1.Origin_ORIGIN_PAGE_LAUNCH, hours(60), hours(36)), other},
		{"a cookieless shift", pugNote("n", annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT, hours(60), hours(36)), other},
		{"new content", pugNote("n", annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH, hours(60), hours(36)), other},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := aroundNote(tt.note, 4, now, time.UTC)
			refused, ok := errors.AsType[*NoteError](err)
			if !ok || refused.Message != tt.want {
				t.Errorf("aroundNote: %v, want a NoteError saying %q", err, tt.want)
			}
		})
	}
}

// noteID is the id of the note a request asks about, in the form the request's rules take.
const noteID = "d56k2v0r1cs7a8m3e9tg"

// asked is a note on the 1st, written on chart if there is one.
func asked(chart *insightsv1.InsightQuerySpec) *annotationsv1.Annotation {
	n := note(noteID, release, "iOS 2.4.0", december(1, 15, 0), time.Time{})
	if chart != nil {
		n.SetChartQuery(chart)
	}
	return n
}

// The window is the note's and the count by the day, whatever the request says, so that a range of
// weeks passes on a chart by the minute too. The note is among those near the window: an assistant
// that sends an id alone learns there what the note says.
func TestExplain_AfterANote(t *testing.T) {
	f := &fakeCounter{counts: []int64{1000, 500, 520, 480, 500}, total: value("", 1000, 500)}
	notes := &fakeNotes{notes: []*annotationsv1.Annotation{
		asked(nil),
		note("newsletter", commonannotationsv1.Category_CATEGORY_CAMPAIGN, "Newsletter", december(3, 9, 0), time.Time{}),
	}}
	req := findingsv1.ExplainRequest_builder{
		Spec: anHour().Spec, Granularity: insightsv1.Granularity_GRANULARITY_MINUTE.Enum(), AnnotationId: proto.String(noteID),
	}.Build()
	got, err := (&Service{counts: f, notes: notes}).Explain(t.Context(), "proj", "", req, december(20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	after := insights.TimeWindow{From: december(1, 15, 0), To: december(8, 15, 0)}
	if !proto.Equal(got.GetTimeRange(), timeRange(after)) || got.GetFilling() {
		t.Errorf("explained %v, filling %v; want %v, over", got.GetTimeRange(), got.GetFilling(), after)
	}
	for i, w := range got.GetBaselineWindows() {
		want := insights.TimeWindow{From: after.From.AddDate(0, 0, -7*(i+1)), To: after.To.AddDate(0, 0, -7*(i+1))}
		if !proto.Equal(w.GetTimeRange(), timeRange(want)) || w.GetEventCount() != f.counts[i+1] {
			t.Errorf("baseline window %d = %v, want %d over %v", i+1, w, f.counts[i+1], want)
		}
	}
	if o := got.GetObserved(); o.GetEventCount() != 1000 || !o.HasUsual() || o.GetUsual() {
		t.Errorf("observed %v, want 1000, which isn't usual", o)
	}
	if day := insightsv1.Granularity_GRANULARITY_DAY; got.GetGranularity() != day || f.req.GetGranularity() != day {
		t.Errorf("counted by %v and said %v, want the day", f.req.GetGranularity(), got.GetGranularity())
	}
	if want := []string{noteID, "newsletter"}; !slices.Equal(ids(got.GetNearby()), want) {
		t.Errorf("nearby %v, want %v", ids(got.GetNearby()), want)
	}
}

// A request that names no chart gets the note's own, all its series together, when Explain can
// count that one, and otherwise the visitors the Overview would show, with the note's chart beside
// them to ask Insights about.
func TestExplain_ANoteWithoutAChart(t *testing.T) {
	signUps := anHour().Spec
	byCountry := proto.CloneOf(signUps)
	byCountry.SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()})
	byCountry.SetBreakdownLimit(5)
	nested := proto.CloneOf(byCountry)
	nested.SetBreakdowns(append(nested.GetBreakdowns(), insightsv1.Breakdown_builder{Property: proto.String("$os")}.Build()))
	nested.SetNestBreakdowns(true)
	ranged := proto.CloneOf(signUps)
	ranged.SetIncludeUsualRange(true)
	two := proto.CloneOf(signUps)
	two.SetEvents(append(two.GetEvents(), signUps.GetEvents()...))
	average := proto.CloneOf(byCountry)
	average.GetEvents()[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG)
	bounces := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Session:     insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE.Enum()}.Build(),
	}.Build()
	visitors := func(kind string) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event:       commonv1.EventFilter_builder{Kind: &kind}.Build(),
				Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
			}.Build()},
			IncludeCookieless: proto.Bool(true),
		}.Build()
	}
	web := map[string]int64{"page_view": 900, "screen_view": 3, "sign_up": 5000}
	tests := []struct {
		name  string
		chart *insightsv1.InsightQuerySpec // the note's
		daily map[string]int64
		want  *insightsv1.InsightQuerySpec
		named *insightsv1.InsightQuerySpec // the note's chart, where it isn't what was explained
	}{
		{"sign-ups by country", byCountry, web, signUps, nil},
		{"sign-ups by country, and by system within each", nested, web, signUps, nil},
		{"sign-ups with their usual range", ranged, web, signUps, nil},
		{"two events", two, web, visitors("page_view"), two},
		{"an average by country", average, web, visitors("page_view"), average},
		{"a bounce rate", bounces, web, visitors("page_view"), bounces},
		{"no chart", nil, web, visitors("page_view"), nil},
		{"no chart, on a mobile app", nil, map[string]int64{"page_view": 3, "screen_view": 900}, visitors("screen_view"), nil},
		{"no chart, as many of both", nil, map[string]int64{"page_view": 3, "screen_view": 3}, visitors("page_view"), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeCounter{counts: []int64{1000, 500, 520, 480, 500}, total: value("", 1000, 500), daily: tt.daily}
			s := &Service{counts: f, notes: &fakeNotes{notes: []*annotationsv1.Annotation{asked(tt.chart)}}}
			got, err := s.Explain(t.Context(), "proj", "", findingsv1.ExplainRequest_builder{AnnotationId: proto.String(noteID)}.Build(), december(20, 0, 0))
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(got.GetSpec(), tt.want) || !proto.Equal(f.req.GetSpec(), tt.want) {
				t.Errorf("counted %v and said %v, want %v", f.req.GetSpec(), got.GetSpec(), tt.want)
			}
			if !proto.Equal(got.GetNoteSpec(), tt.named) {
				t.Errorf("named %v as the note's chart, want %v", got.GetNoteSpec(), tt.named)
			}
			if tt.chart == byCountry && len(byCountry.GetBreakdowns()) != 1 {
				t.Error("the note lost its chart's breakdown")
			}
		})
	}
}

// When the visitors can't be counted, the answer is that error, and not one about page views.
func TestExplain_VisitorsThatFailed(t *testing.T) {
	f := &fakeCounter{counts: []int64{0, 0, 0, 0, 0}, daysErr: insights.ErrTooManyRows}
	s := &Service{counts: f, notes: &fakeNotes{notes: []*annotationsv1.Annotation{asked(nil)}}}
	got, err := s.Explain(t.Context(), "proj", "", findingsv1.ExplainRequest_builder{AnnotationId: proto.String(noteID)}.Build(), december(20, 0, 0))
	if !errors.Is(err, insights.ErrTooManyRows) || got != nil || f.req != nil {
		t.Errorf("%v, %v, counted %v; want ErrTooManyRows and no count", got, err, f.req)
	}
}

// Neither a note with nothing to compare nor one that isn't there costs a count.
func TestExplain_ANoteItCannotExplain(t *testing.T) {
	notes := &fakeNotes{notes: []*annotationsv1.Annotation{ongoing("sale", release, december(1, 0, 0))}}
	explainNote := func(id string) (*fakeCounter, error) {
		f := &fakeCounter{}
		_, err := (&Service{counts: f, notes: notes}).Explain(t.Context(), "proj", "", findingsv1.ExplainRequest_builder{AnnotationId: &id}.Build(), december(20, 0, 0))
		return f, err
	}
	f, err := explainNote("sale")
	if _, ok := errors.AsType[*NoteError](err); !ok || f.req != nil {
		t.Errorf("an ongoing note: %v, counted %v; want a NoteError and no count", err, f.req)
	}
	if f, err = explainNote("gone"); !errors.Is(err, annotations.ErrNotFound) || f.req != nil {
		t.Errorf("a deleted note: %v, counted %v; want ErrNotFound and no count", err, f.req)
	}
}
