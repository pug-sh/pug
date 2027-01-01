package findings

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// signUps is a chart of sign-ups by country, by agg.
func signUps(agg insightsv1.AggregationType) *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{Kind: proto.String("sign_up")}.Build(), Aggregation: agg.Enum(),
		}.Build()},
		Breakdowns:     []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()},
		BreakdownLimit: proto.Int32(5),
	}.Build()
}

// sessions is a chart of a session metric, over the sessions with an event of scope if it isn't
// empty.
func sessions(metric insightsv1.SessionMetric, scope string) *insightsv1.InsightQuerySpec {
	q := insightsv1.SessionQuery_builder{Metric: metric.Enum()}
	if scope != "" {
		q.Scope = commonv1.EventFilter_builder{Kind: &scope}.Build()
	}
	return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(), Session: q.Build()}.Build()
}

// none is the figure of a chart that has none, such as the bounce rate of a day without sessions.
var none = math.NaN()

// figures is what a chart says over the 7 days after asked's note, then over each of the four weeks
// before it, nearest first.
func figures(values ...float64) map[int64]float64 {
	out := map[int64]float64{}
	for i, v := range values {
		out[december(1, 15, 0).AddDate(0, 0, -7*i).Unix()] = v
	}
	return out
}

func compare(t *testing.T, f *fakeCounter, chart *insightsv1.InsightQuerySpec, notes ...*annotationsv1.Annotation) *annotationsv1.Comparison {
	t.Helper()
	s := &Service{counts: f, notes: &fakeNotes{notes: notes}}
	resp, err := s.Compare(t.Context(), "proj", "", annotationsv1.CompareRequest_builder{Id: proto.String(noteID), ChartQuery: chart}.Build(), december(20, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetComparison()
}

// told is a comparison in words: the figure after the note, each week's before it with why it
// doesn't count, and the verdict, with the chart's range when it goes by that.
func told(c *annotationsv1.Comparison) string {
	if c == nil {
		return "nothing"
	}
	figure := func(w *annotationsv1.ComparedWindow) string {
		if !w.HasValue() {
			return "none"
		}
		return fmt.Sprint(w.GetValue())
	}
	var b strings.Builder
	b.WriteString(figure(c.GetAfter()) + " after")
	for _, w := range c.GetEarlier() {
		b.WriteString(", " + figure(w))
		if w.HasExclusion() {
			fmt.Fprintf(&b, " (%s)", strings.TrimSpace(strings.TrimPrefix(w.GetExclusion().String(), "EXCLUSION_")+" "+w.GetAnnotationId()))
		}
	}
	switch {
	case !c.HasUsual():
		b.WriteString(": no verdict")
	case c.GetUsual():
		b.WriteString(": usual")
	default:
		b.WriteString(": unusual")
	}
	if c.HasUsualLow() || c.HasUsualHigh() {
		fmt.Fprintf(&b, ", %v to %v", c.GetUsualLow(), c.GetUsualHigh())
	}
	return b.String()
}

func TestCompare(t *testing.T) {
	const (
		total  = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
		people = insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
		sum    = insightsv1.AggregationType_AGGREGATION_TYPE_SUM
		mean   = insightsv1.AggregationType_AGGREGATION_TYPE_AVG
	)
	// Two days of the second week back.
	gap := pugNote("gap", annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, december(-12, 0, 0), december(-10, 0, 0))
	tests := []struct {
		name  string
		chart *insightsv1.InsightQuerySpec
		notes []*annotationsv1.Annotation // beside asked's
		isNew bool                        // the chart has no day before the note
		says  map[int64]float64
		want  string
	}{
		{name: "within the range of the weeks before", chart: signUps(total), says: figures(51, 38, 47, 33, 40), want: "51 after, 38, 47, 33, 40: usual"},
		{name: "above it", chart: signUps(people), says: figures(112, 74, 80, 61, 70), want: "112 after, 74, 80, 61, 70: unusual"},
		{name: "none after", chart: signUps(total), says: figures(0, 38, 47, 33, 40), want: "0 after, 38, 47, 33, 40: unusual"},
		{name: "a week with a gap doesn't count", chart: signUps(total), notes: []*annotationsv1.Annotation{gap}, says: figures(50, 100, 5, 100, 100), want: "50 after, 100, 5 (NOTE gap), 100, 100: unusual"},
		{name: "nor does an odd week", chart: signUps(total), says: figures(300, 100, 400, 100, 100), want: "300 after, 100, 400 (UNUSUAL), 100, 100: unusual"},
		{name: "sessions are a count", chart: sessions(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, ""), says: figures(300, 100, 400, 100, 100), want: "300 after, 100, 400 (UNUSUAL), 100, 100: unusual"},
		{name: "a sum isn't, so nothing is called odd or usual", chart: signUps(sum), says: figures(300, 100, 400, 100, 100), want: "300 after, 100, 400, 100, 100: no verdict"},
		{name: "nor is a rate", chart: sessions(insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE, ""), says: figures(62.5, 40, 41.5, 39, 40), want: "62.5 after, 40, 41.5, 39, 40: no verdict"},
		{name: "and one of nothing is none, not 0", chart: sessions(insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE, ""), says: figures(none, 40, none, 0, 40), want: "none after, 40, none, 0, 40: no verdict"},
		{name: "a chart that began with the note", chart: signUps(total), isNew: true, says: figures(40, 0, 0, 0, 0), want: "40 after, 0 (NO_DATA_YET), 0 (NO_DATA_YET), 0 (NO_DATA_YET), 0 (NO_DATA_YET): no verdict"},
		{name: "nothing before and nothing after", chart: signUps(total), isNew: true, says: figures(0, 0, 0, 0, 0), want: "nothing"},
		{name: "nor of a sum", chart: signUps(sum), isNew: true, says: figures(0, 0, 0, 0, 0), want: "nothing"},
		{name: "a rate of 0 is something", chart: sessions(insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE, ""), isNew: true, says: figures(0, none, none, none, none), want: "0 after, none (NO_DATA_YET), none (NO_DATA_YET), none (NO_DATA_YET), none (NO_DATA_YET): no verdict"},
		{name: "an average of a property that began with the note", chart: signUps(mean), says: figures(4.5, none, none, none, none), want: "4.5 after, none, none, none, none: no verdict"},
		{name: "an average of no numbers, before or after", chart: signUps(mean), says: figures(none, none, none, none, none), want: "nothing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := compare(t, &fakeCounter{figures: tt.says, isNew: tt.isNew}, tt.chart, append(tt.notes, asked(nil))...)
			if got := told(c); got != tt.want {
				t.Errorf("said %q, want %q", got, tt.want)
			}
			if c == nil {
				return
			}
			after := insights.TimeWindow{From: december(1, 15, 0), To: december(8, 15, 0)}
			if !proto.Equal(c.GetAfter().GetTimeRange(), timeRange(after)) {
				t.Errorf("after the note is %v, want %v", c.GetAfter().GetTimeRange(), after)
			}
			for i, w := range c.GetEarlier() {
				want := insights.TimeWindow{From: after.From.AddDate(0, 0, -7*(i+1)), To: after.To.AddDate(0, 0, -7*(i+1))}
				if !proto.Equal(w.GetTimeRange(), timeRange(want)) {
					t.Errorf("week %d before it is %v, want %v", i+1, w.GetTimeRange(), want)
				}
			}
		})
	}
}

// Where the chart draws a range over the same span, a count is usual within it, whatever the weeks before had.
func TestCompare_GoesByTheChartsRange(t *testing.T) {
	const (
		total = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
		sum   = insightsv1.AggregationType_AGGREGATION_TYPE_SUM
	)
	after := insights.TimeWindow{From: december(1, 15, 0), To: december(8, 15, 0)}
	for _, tt := range []struct {
		name      string
		chart     *insightsv1.InsightQuerySpec
		low, high float64 // the chart's range
		isNew     bool    // the chart has no day before the note
		says      map[int64]float64
		want      string
		unasked   bool // the chart's range isn't looked for
	}{
		{name: "on the low end of it", chart: signUps(total), low: 20, high: 36, says: figures(20, 38, 47, 33, 40), want: "20 after, 38, 47, 33, 40: usual, 20 to 36"},
		{name: "on the high end", chart: signUps(total), low: 60, high: 80, says: figures(80, 38, 47, 33, 40), want: "80 after, 38, 47, 33, 40: usual, 60 to 80"},
		{name: "under it, though like the weeks before", chart: signUps(total), low: 41, high: 60, says: figures(40, 38, 47, 33, 40), want: "40 after, 38, 47, 33, 40: unusual, 41 to 60"},
		{name: "above it, though like the weeks before", chart: signUps(total), low: 20, high: 39, says: figures(40, 38, 47, 33, 40), want: "40 after, 38, 47, 33, 40: unusual, 20 to 39"},
		{name: "sessions", chart: sessions(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, ""), low: 60, high: 80, says: figures(80, 38, 47, 33, 40), want: "80 after, 38, 47, 33, 40: usual, 60 to 80"},
		{name: "none is drawn there", chart: signUps(total), says: figures(80, 38, 47, 33, 40), want: "80 after, 38, 47, 33, 40: unusual"},
		{name: "no week before it counts", chart: signUps(total), low: 20, high: 60, isNew: true, says: figures(40, 0, 0, 0, 0), want: "40 after, 0 (NO_DATA_YET), 0 (NO_DATA_YET), 0 (NO_DATA_YET), 0 (NO_DATA_YET): no verdict"},
		{name: "a sum", chart: signUps(sum), low: 20, high: 60, says: figures(40, 38, 47, 33, 40), want: "40 after, 38, 47, 33, 40: no verdict", unasked: true},
		{name: "a rate", chart: sessions(insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE, ""), low: 20, high: 60, says: figures(40, 38, 47, 33, 40), want: "40 after, 38, 47, 33, 40: no verdict", unasked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeCounter{figures: tt.says, low: tt.low, high: tt.high, isNew: tt.isNew}
			if got := told(compare(t, f, tt.chart, asked(nil))); got != tt.want {
				t.Errorf("said %q, want %q", got, tt.want)
			}
			want := after
			if tt.unasked {
				want = insights.TimeWindow{}
			}
			if f.ranged != want || f.rangedOf != nil {
				t.Errorf("asked for the range of %v in %v, want that of the whole chart in %v", f.rangedOf, f.ranged, want)
			}
		})
	}
}

// Where pug notes that the visitors fell, a count of them isn't usual, even within the range.
func TestCompare_AFallThatPugNoted(t *testing.T) {
	const byRange, byWeeks = ", 2 to 30", ""
	fall := func(from, to int) *annotationsv1.Annotation {
		return pugNote("fall", annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, december(from, 15, 0), december(to, 15, 0))
	}
	onePage := visitorsOf("page_view")
	onePage.SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{onPage("/pricing")}}.Build()})
	for _, tt := range []struct {
		name    string
		chart   *insightsv1.InsightQuerySpec // the visitors unless set
		note    *annotationsv1.Annotation
		figure  float64
		noRange bool
		want    string
	}{
		{name: "a fall", note: fall(2, 7), figure: 18, want: "18 after, 20, 20, 20, 20: unusual" + byRange},
		{name: "beside the weeks before alone", note: fall(2, 7), figure: 18, noRange: true, want: "18 after, 20, 20, 20, 20: unusual" + byWeeks},
		{name: "in less than half of the days", note: fall(2, 5), figure: 18, want: "18 after, 20, 20, 20, 20: usual" + byRange},
		{name: "as many as in the weeks before", note: fall(2, 7), figure: 20, want: "20 after, 20, 20, 20, 20: usual" + byRange},
		{name: "another note", note: pugNote("fall", annotationsv1.Origin_ORIGIN_RELEASE, december(2, 15, 0), december(7, 15, 0)), figure: 18, want: "18 after, 20, 20, 20, 20: usual" + byRange},
		{name: "another event", note: fall(2, 7), chart: signUps(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS), figure: 18, want: "18 after, 20, 20, 20, 20: usual" + byRange},
		{name: "one page's visitors", note: fall(2, 7), chart: onePage, figure: 18, want: "18 after, 20, 20, 20, 20: usual" + byRange},
		{name: "sessions", note: fall(2, 7), chart: sessions(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, ""), figure: 18, want: "18 after, 20, 20, 20, 20: usual" + byRange},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeCounter{figures: figures(tt.figure, 20, 20, 20, 20), low: 2, high: 30}
			if tt.noRange {
				f.low, f.high = 0, 0
			}
			if tt.chart == nil {
				tt.chart = visitorsOf("page_view")
			}
			if got := told(compare(t, f, tt.chart, asked(nil), tt.note)); got != tt.want {
				t.Errorf("said %q, want %q", got, tt.want)
			}
		})
	}
}

// All of a chart's series count together, and a chart without breakdowns may have no limit of them.
func TestCompare_CountsTheWholeChart(t *testing.T) {
	f := &fakeCounter{figures: figures(51, 38, 47, 33, 40)}
	chart := signUps(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL)
	compare(t, f, chart, asked(nil))
	want := proto.CloneOf(chart)
	want.SetBreakdowns(nil)
	want.ClearBreakdownLimit()
	if !proto.Equal(f.req.GetSpec(), want) {
		t.Errorf("counted %v, want %v", f.req.GetSpec(), want)
	}
	if len(chart.GetBreakdowns()) != 1 {
		t.Error("the request lost its breakdown")
	}
}

// A chart's weeks start to count with the first day of what it counts. A session starts with any
// event, or with one of the kind the chart looks at.
func TestCompare_LooksForItsOwnFirstDay(t *testing.T) {
	for name, tc := range map[string]struct {
		chart *insightsv1.InsightQuerySpec
		want  string // the kind; empty for every event
	}{
		"an event":                 {signUps(insightsv1.AggregationType_AGGREGATION_TYPE_SUM), "sign_up"},
		"sessions":                 {sessions(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, ""), ""},
		"sessions with page views": {sessions(insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE, "page_view"), "page_view"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeCounter{figures: figures(51, 38, 47, 33, 40)}
			compare(t, f, tc.chart, asked(nil))
			if !slices.Equal(f.kinds, []string{tc.want}) {
				t.Errorf("looked for the first day of %q, want %q", f.kinds, tc.want)
			}
			// 28 days before the oldest of the four weeks, up to the note.
			if want := (insights.TimeWindow{From: december(1, 15, 0).AddDate(0, 0, -56), To: december(1, 15, 0)}); !f.days.From.Equal(want.From) || !f.days.To.Equal(want.To) {
				t.Errorf("looked over %v, want %v", f.days, want)
			}
		})
	}
}

// What else was noted around then comes along, as it can be what changed the figure. The note itself
// isn't news to whoever has it open, and takes none of the 20 places.
func TestCompare_OtherNotesNear(t *testing.T) {
	notes := []*annotationsv1.Annotation{
		note("before", commonannotationsv1.Category_CATEGORY_CAMPAIGN, "two days before", december(-1, 15, 0), time.Time{}),
		asked(nil),
	}
	for i := range 21 {
		notes = append(notes, note(fmt.Sprintf("near%02d", i), commonannotationsv1.Category_CATEGORY_OTHER, "x", december(1, 15, i), time.Time{}))
	}
	var got []string
	for _, n := range compare(t, &fakeCounter{figures: figures(51, 38, 47, 33, 40)}, signUps(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL), notes...).GetAnnotations() {
		got = append(got, n.GetId())
	}
	if want := numbered("near", 20); !slices.Equal(got, want) {
		t.Errorf("notes near %v, want %v", got, want)
	}
}

// A note that has no days to compare, or none yet, costs no count.
func TestCompare_NothingToCompare(t *testing.T) {
	for name, n := range map[string]*annotationsv1.Annotation{
		"half a day old": note(noteID, release, "iOS 2.4.0", december(19, 12, 0), time.Time{}),
		"not over yet":   ongoing(noteID, release, december(1, 15, 0)),
		"a burst":        pugNote(noteID, annotationsv1.Origin_ORIGIN_BURST, december(1, 15, 0), december(1, 15, 30)),
	} {
		f := &fakeCounter{figures: figures(51, 38, 47, 33, 40)}
		if c := compare(t, f, signUps(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL), n); c != nil || f.req != nil {
			t.Errorf("%s: %v, counted %v; want nothing, and no count", name, told(c), f.req)
		}
	}
}

// The days and the notes say which weeks count, so an answer without either could be wrong.
func TestCompare_Fails(t *testing.T) {
	broken := errors.New("broken")
	weeks, notes := figures(51, 38, 47, 33, 40), []*annotationsv1.Annotation{asked(nil)}
	req := annotationsv1.CompareRequest_builder{Id: proto.String(noteID), ChartQuery: signUps(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL)}.Build()
	for name, tc := range map[string]struct {
		counts *fakeCounter
		notes  *fakeNotes
		want   error
	}{
		"no such note":        {&fakeCounter{}, &fakeNotes{}, annotations.ErrNotFound},
		"a count that failed": {&fakeCounter{figures: weeks, err: broken}, &fakeNotes{notes: notes}, broken},
		"days that failed":    {&fakeCounter{figures: weeks, daysErr: broken}, &fakeNotes{notes: notes}, broken},
		"notes that failed":   {&fakeCounter{figures: weeks}, &fakeNotes{notes: notes, err: broken}, broken},
		"a range that failed": {&fakeCounter{figures: weeks, rangeErr: broken}, &fakeNotes{notes: notes}, broken},
	} {
		s := &Service{counts: tc.counts, notes: tc.notes}
		if resp, err := s.Compare(t.Context(), "proj", "", req, december(20, 0, 0)); !errors.Is(err, tc.want) || resp != nil {
			t.Errorf("%s: %v, %v; want %v", name, resp, err, tc.want)
		}
	}
}
