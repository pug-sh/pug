package findings

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// fakeCounter answers from what a test gives it, and keeps what it was asked.
type fakeCounter struct {
	counts  []int64 // the window's, then each earlier one's, nearest first
	total   insights.ValueCount
	dims    []insights.DimensionCounts
	all     map[string][]insights.ValueCount // every value of a property, to pick its standouts from
	newest  time.Time
	isNew   bool              // the event has no day before the window
	daily   map[string]int64  // what an event has each day, by its kind; nil for one of every event
	figures map[int64]float64 // Total's, by when its window starts; none where there is none
	err     error
	dimErr  error // CountDimensions'
	daysErr error // DailyCounts'

	low, high float64 // UsualOfWindow's; no range while both are 0
	rangeErr  error

	mu       sync.Mutex
	req      *insightsv1.QueryRequest
	windows  []insights.TimeWindow // CountWindows'
	baseline []insights.TimeWindow // CountDimensions'
	apart    []insights.TimeWindow // CountDimensions'
	chart    insights.ValueCount   // CountDimensions'
	moved    int                   // CountDimensions'
	days     insights.TimeWindow   // DailyCounts'
	kinds    []string              // DailyCounts'
	ranged   insights.TimeWindow   // UsualOfWindow's
	rangedOf *insights.SeriesValue // UsualOfWindow's
}

func (f *fakeCounter) CountWindows(_ context.Context, _ string, req *insightsv1.QueryRequest, _ *insights.SeriesValue, windows []insights.TimeWindow, _ time.Time) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.req, f.windows = req, windows
	return f.counts[:len(windows)], f.err
}

func (f *fakeCounter) CountDimensions(_ context.Context, _ string, _ *insightsv1.QueryRequest, _ *insights.SeriesValue, _ insights.TimeWindow, baseline, apart []insights.TimeWindow, moved, _ int, chart insights.ValueCount, _ time.Time) (insights.ValueCount, []insights.DimensionCounts, error) {
	f.baseline, f.apart, f.chart, f.moved = baseline, apart, chart, moved
	var factor float64
	if chart.Baseline > 0 {
		factor = float64(chart.Count) / float64(chart.Baseline)
	}
	dims := slices.Clone(f.dims)
	for i, d := range dims {
		// The values furthest from the chart's change, as the query picks them, from every value
		// given.
		if values, ok := f.all[d.Property]; ok {
			off := func(v insights.ValueCount) float64 { return math.Abs(float64(v.Count) - factor*float64(v.Baseline)) }
			n := float64(max(len(baseline), 1))
			change := func(v insights.ValueCount) float64 { return math.Abs(float64(v.Count) - float64(v.Baseline)/n) }
			standout := slices.SortedFunc(slices.Values(values), func(a, b insights.ValueCount) int {
				return cmp.Or(cmp.Compare(off(b), off(a)), cmp.Compare(change(b), change(a)), cmp.Compare(a.Value, b.Value))
			})
			dims[i].Standout = standout[:min(moved, len(standout))]
		}
	}
	return f.total, dims, f.dimErr
}

func (f *fakeCounter) UsualOfWindow(_ context.Context, _ string, _ *insightsv1.QueryRequest, series *insights.SeriesValue, window insights.TimeWindow, _ time.Time) (low, high float64, ok bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ranged, f.rangedOf = window, series
	return f.low, f.high, f.high > 0, f.rangeErr
}

func (f *fakeCounter) DailyCounts(_ context.Context, _, kind string, span insights.TimeWindow) ([]insights.DayCount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.days = span
	f.kinds = append(f.kinds, kind)
	if f.daysErr != nil {
		return nil, f.daysErr
	}
	count := int64(1)
	if f.daily != nil {
		count = f.daily[kind]
	}
	if f.isNew || count == 0 {
		return nil, nil
	}
	return []insights.DayCount{{Day: insights.TimeWindow{From: span.From, To: span.From.AddDate(0, 0, 1)}, Count: count}}, nil
}

func (f *fakeCounter) Total(_ context.Context, _ string, req *insightsv1.QueryRequest, w insights.TimeWindow, _ time.Time) (float64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.req = req
	figure, ok := f.figures[w.From.Unix()]
	if !ok {
		return 0, false, fmt.Errorf("the test has no figure for %v", w)
	}
	return figure, !math.IsNaN(figure), f.err
}

func (f *fakeCounter) NewestEvent(context.Context, string, time.Time) (time.Time, bool, error) {
	return f.newest, !f.newest.IsZero(), nil
}

// dim is a property whose every value is given, as CountDimensions returns one with few: over
// four weeks, since baseline counts are the weeks' together.
func dim(property string, values ...insights.ValueCount) insights.DimensionCounts {
	by := func(rank func(insights.ValueCount) float64) []insights.ValueCount {
		return slices.SortedFunc(slices.Values(values), func(a, b insights.ValueCount) int {
			return cmp.Or(cmp.Compare(rank(b), rank(a)), cmp.Compare(a.Value, b.Value))
		})
	}
	moved := by(func(v insights.ValueCount) float64 { return math.Abs(float64(v.Count) - float64(v.Baseline)/4) })
	largest := by(func(v insights.ValueCount) float64 { return float64(v.Baseline) })
	return insights.DimensionCounts{Property: property, Moved: moved[:min(5, len(moved))], Largest: largest[:min(4, len(largest))]}
}

func value(name string, count, weekly int64) insights.ValueCount {
	return insights.ValueCount{Value: name, Count: count, Baseline: 4 * weekly}
}

var (
	noon    = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	longAgo = noon.AddDate(0, 0, 2) // now, with the window over
)

// anHour asks about 12:00 to 13:00 on a chart of sign_up's count.
func anHour() findingsv1.ExplainRequest_builder {
	return findingsv1.ExplainRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("sign_up")}.Build(),
			}.Build()},
		}.Build(),
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(noon), To: timestamppb.New(noon.Add(time.Hour))}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
	}
}

// anHoursPeople asks about the same hour on a chart of who signed up.
func anHoursPeople() findingsv1.ExplainRequest_builder {
	req := anHour()
	req.Spec.GetEvents()[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)
	return req
}

// visitorsOf is the chart of a project's visitors: who viewed a page, or a screen.
func visitorsOf(kind string) *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event:       commonv1.EventFilter_builder{Kind: &kind}.Build(),
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
		}.Build()},
		IncludeCookieless: proto.Bool(true),
	}.Build()
}

func onPage(path string) *commonv1.PropertyFilter {
	return commonv1.PropertyFilter_builder{
		Property: proto.String("$pathname"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: &path,
	}.Build()
}

func explain(t *testing.T, f *fakeCounter, req *findingsv1.ExplainRequest, tz string, now time.Time) *findingsv1.Finding {
	t.Helper()
	finding, err := (&Service{counts: f, notes: &fakeNotes{}}).Explain(t.Context(), "proj", tz, req, now)
	if err != nil {
		t.Fatal(err)
	}
	return finding
}

// Count says what Explain does about the weeks, and doesn't read what moved.
func TestCountIsExplainWithoutTheValues(t *testing.T) {
	f := &fakeCounter{counts: []int64{90, 240, 250, 230, 20}, total: insights.ValueCount{Count: 90, Baseline: 720}, dims: []insights.DimensionCounts{
		dim("$os", value("iOS", 30, 140), value("Android", 60, 100)),
	}, newest: noon}
	want := explain(t, f, anHoursPeople().Build(), "", longAgo)
	want.GetObserved().SetDimensions(nil)
	want.GetObserved().ClearLead()
	if want.GetObserved().GetUserCount() != 90 || want.GetObserved().GetBaseline() != 240 {
		t.Fatalf("explained %v, want 90 people beside 240", want.GetObserved())
	}
	f.dimErr = errors.New("read what moved")
	got, err := (&Service{counts: f, notes: &fakeNotes{}}).Count(t.Context(), "proj", "", anHoursPeople().Build(), longAgo, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, want) {
		t.Errorf("Count = %v\nwant    %v", got, want)
	}
}

// A caller of Count shows no usual range, so the chart's own one isn't read for it: eight more weeks for a count of a week.
func TestCountReadsNoUsualRange(t *testing.T) {
	f := &fakeCounter{counts: []int64{1099, 1000, 1000, 1000, 1000}, total: value("", 1099, 1000), rangeErr: errors.New("read the chart's usual range")}
	got, err := (&Service{counts: f, notes: &fakeNotes{}}).Count(t.Context(), "proj", "", anHour().Build(), longAgo, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := usualOrNot(got.GetObserved()), "usual, 834 to 1200"; got != want {
		t.Errorf("%s, want %s by the weeks before", got, want)
	}
}

func TestHowManyValuesAPropertyLists(t *testing.T) {
	f := &fakeCounter{counts: []int64{90, 240, 250, 230, 20}, newest: noon}
	explain(t, f, anHour().Build(), "", longAgo)
	if f.moved != 5 {
		t.Errorf("Explain asked for %d, want 5", f.moved)
	}
	if _, err := (&Service{counts: f, notes: &fakeNotes{}}).Count(t.Context(), "proj", "", anHour().Build(), longAgo, 50); err != nil {
		t.Fatal(err)
	}
	if f.moved != 50 {
		t.Errorf("Count of 50 asked for %d", f.moved)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// checkAddsUp checks that every property's values and other make the whole.
func checkAddsUp(t *testing.T, o *findingsv1.Observed) {
	t.Helper()
	if !near(float64(o.GetEventCount())-o.GetBaseline(), o.GetChange()) {
		t.Errorf("change %v isn't %d less %v", o.GetChange(), o.GetEventCount(), o.GetBaseline())
	}
	for _, d := range o.GetDimensions() {
		count, baseline, change := d.GetOther().GetEventCount(), d.GetOther().GetBaseline(), d.GetOther().GetChange()
		if count < 0 || baseline < 0 {
			t.Errorf("%s: other is negative: %v", d.GetProperty(), d.GetOther())
		}
		for _, v := range d.GetValues() {
			count, baseline, change = count+v.GetEventCount(), baseline+v.GetBaseline(), change+v.GetChange()
		}
		if count != o.GetEventCount() || !near(baseline, o.GetBaseline()) || !near(change, o.GetChange()) {
			t.Errorf("%s adds up to %d, %v and %v, want %d, %v and %v", d.GetProperty(), count, baseline, change, o.GetEventCount(), o.GetBaseline(), o.GetChange())
		}
	}
}

func properties(o *findingsv1.Observed) []string {
	var names []string
	for _, d := range o.GetDimensions() {
		names = append(names, d.GetProperty())
	}
	return names
}

func valuesOf(vs []*findingsv1.ValueChange) []string {
	var names []string
	for _, v := range vs {
		names = append(names, v.GetValue())
	}
	return names
}

// iOS had half the sign-ups and took 80% of the drop, so it stands out, and the one hostname,
// which had and lost everything, doesn't.
func TestExplain_LeadsWithWhatStandsOut(t *testing.T) {
	f := &fakeCounter{
		counts: []int64{1000, 2000, 2100, 1900, 2000},
		total:  value("", 1000, 2000),
		dims: []insights.DimensionCounts{
			dim("$country", value("", 1000, 2000)), // no event has one
			dim("$hostname", value("shop.example", 1000, 2000)),
			dim("$os", value("Android", 800, 1000), value("iOS", 200, 1000)),
		},
		newest: longAgo.Add(-time.Minute),
	}
	got := explain(t, f, anHour().Build(), "Asia/Kolkata", longAgo)
	o := got.GetObserved()
	if o.GetEventCount() != 1000 || o.GetBaseline() != 2000 || o.GetChange() != -1000 || o.GetChangeRatio() != -0.5 || o.GetUsual() || !o.HasUsual() {
		t.Errorf("observed %v", o)
	}
	checkAddsUp(t, o)
	if want := []string{"$os", "$hostname"}; !slices.Equal(properties(o), want) {
		t.Errorf("dimensions %v, want %v", properties(o), want)
	}
	if vs := o.GetDimensions()[0].GetValues(); !slices.Equal(valuesOf(vs), []string{"iOS", "Android"}) || vs[0].GetChangeShare() != 0.8 || o.GetDimensions()[0].HasOther() {
		t.Errorf("$os = %v", o.GetDimensions()[0])
	}
	if l := o.GetLead(); l.GetProperty() != "$os" || l.GetValue().GetValue() != "iOS" || !slices.Equal(valuesOf(l.GetControls()), []string{"Android"}) {
		t.Errorf("lead = %v", o.GetLead())
	}
	if got.GetTimeZone() != "Asia/Kolkata" || got.GetFilling() || !got.GetComputeTime().AsTime().Equal(longAgo) ||
		!got.GetNewestEventTime().AsTime().Equal(f.newest) || got.GetGranularity() != insightsv1.Granularity_GRANULARITY_HOUR || !proto.Equal(got.GetSpec(), anHour().Spec) {
		t.Errorf("finding = %v", got)
	}
	if len(got.GetBaselineWindows()) != 4 {
		t.Fatalf("%d baseline windows, want 4", len(got.GetBaselineWindows()))
	}
	for i, w := range got.GetBaselineWindows() {
		if from := noon.AddDate(0, 0, -7*(i+1)); !w.GetTimeRange().GetFrom().AsTime().Equal(from) || w.GetEventCount() != f.counts[i+1] || w.HasExclusion() {
			t.Errorf("baseline window %d = %v", i+1, w)
		}
	}
	if f.req.GetTimezone() != "Asia/Kolkata" || f.req.GetGranularity() != insightsv1.Granularity_GRANULARITY_HOUR {
		t.Errorf("counted %v, want the chart's zone and granularity", f.req)
	}
}

// People from t.co went from 1 to 80, and most people saw the home page both times. The parts
// overlap, so nothing in the finding invites adding them up: no share, and no other.
func TestExplain_CountsPeople(t *testing.T) {
	f := &fakeCounter{
		counts: []int64{150, 60, 50, 40, 50},
		total:  value("", 150, 50),
		dims: []insights.DimensionCounts{
			dim("$pathname", value("/", 140, 45), value("/pricing", 60, 20)),
			dim("$referrerDomain", value("t.co", 80, 1), value("", 72, 49)),
		},
	}
	got := explain(t, f, anHoursPeople().Build(), "", longAgo)
	o := got.GetObserved()
	if o.GetUserCount() != 150 || o.HasEventCount() || o.GetBaseline() != 50 || o.GetChange() != 100 || o.GetChangeRatio() != 2 || !o.HasUsual() || o.GetUsual() {
		t.Errorf("observed %v", o)
	}
	type row struct {
		value            string
		count            int64
		baseline, change float64
	}
	rowOf := func(where string, v *findingsv1.ValueChange) row {
		t.Helper()
		if !v.HasUserCount() || v.HasEventCount() || v.HasChangeShare() {
			t.Errorf("%s: %v, want people alone, and no share", where, v)
		}
		return row{v.GetValue(), v.GetUserCount(), v.GetBaseline(), v.GetChange()}
	}
	rows := map[string][]row{}
	for _, d := range o.GetDimensions() {
		if d.HasOther() {
			t.Errorf("%s has other = %v", d.GetProperty(), d.GetOther())
		}
		for _, v := range d.GetValues() {
			rows[d.GetProperty()] = append(rows[d.GetProperty()], rowOf(d.GetProperty(), v))
		}
	}
	if want := map[string][]row{
		"$pathname":       {{"/", 140, 45, 95}, {"/pricing", 60, 20, 40}},
		"$referrerDomain": {{"t.co", 80, 1, 79}, {"", 72, 49, 23}},
	}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows %v, want %v", rows, want)
	}
	if l := o.GetLead(); l.GetProperty() != "$referrerDomain" || rowOf("lead", l.GetValue()).value != "t.co" || len(l.GetControls()) != 1 || rowOf("control", l.GetControls()[0]).value != "" {
		t.Errorf("lead = %v", l)
	}
	for i, w := range got.GetBaselineWindows() {
		if w.GetUserCount() != f.counts[i+1] || w.HasEventCount() {
			t.Errorf("baseline window %d = %v, want %d people", i+1, w, f.counts[i+1])
		}
	}
}

// Of one iOS series, every one of whose people is on iOS, the bar and the rows can count a few apart
// while the window fills, as for events.
func TestExplain_ASeriesOfPeople(t *testing.T) {
	f := &fakeCounter{
		counts: []int64{100, 50, 50, 50, 50},
		total:  insights.ValueCount{Count: 103, Baseline: 200},
		dims: []insights.DimensionCounts{
			{Property: "$country", Moved: []insights.ValueCount{{Value: "IN", Count: 103, Baseline: 200}}},
			{Property: "$os", Moved: []insights.ValueCount{{Value: "iOS", Count: 103, Baseline: 200}}},
		},
	}
	req := anHoursPeople()
	req.Series = findingsv1.Series_builder{Property: proto.String("$os"), Value: proto.String("iOS")}.Build()
	o := explain(t, f, req.Build(), "", longAgo).GetObserved()
	if o.GetUserCount() != 103 || o.GetBaseline() != 50 || !slices.Equal(properties(o), []string{"$country"}) || o.GetDimensions()[0].HasOther() {
		t.Errorf("observed %v, want 103 people by $country, with no other", o)
	}
}

// Browsers update themselves, so the version is often what moved furthest from the whole. It is
// listed, after what a person can act on, and never leads.
func TestExplain_VersionsComeLastAndNeverLead(t *testing.T) {
	versions := []insights.DimensionCounts{
		dim("$browserVersion", value("142", 0, 1000), value("143", 1010, 0)),
		dim("$osVersion", value("26.2", 900, 100), value("26.1", 110, 900)),
		dim("$screenSize", value("390x844", 1010, 980), value("393x852", 0, 20)),
	}
	flat := dim("$os", value("iOS", 505, 500), value("Android", 505, 500))
	// Of two values that make up the whole, each is as far off it as the other. Hence a third.
	india := dim("$country", value("IN", 540, 480), value("US", 280, 300), value("GB", 190, 220))
	for name, tc := range map[string]struct {
		dims []insights.DimensionCounts
		want []string
		lead string // its value; none if empty
	}{
		"nothing else moved":  {append(slices.Clone(versions), flat), []string{"$os", "$browserVersion", "$osVersion", "$screenSize"}, ""},
		"a country did":       {append(slices.Clone(versions), flat, india), []string{"$country", "$os", "$browserVersion", "$osVersion", "$screenSize"}, "IN"},
		"only versions exist": {versions, []string{"$browserVersion", "$osVersion", "$screenSize"}, ""},
	} {
		for counted, req := range map[string]findingsv1.ExplainRequest_builder{"events": anHour(), "people": anHoursPeople()} {
			t.Run(name+"/"+counted, func(t *testing.T) {
				o := explain(t, &fakeCounter{counts: []int64{1010, 1000, 1000, 1000, 1000}, total: value("", 1010, 1000), dims: slices.Clone(tc.dims)}, req.Build(), "", longAgo).GetObserved()
				if !slices.Equal(properties(o), tc.want) {
					t.Errorf("dimensions %v, want %v", properties(o), tc.want)
				}
				if o.HasLead() != (tc.lead != "") || o.GetLead().GetValue().GetValue() != tc.lead {
					t.Errorf("lead = %v, want %q", o.GetLead(), tc.lead)
				}
			})
		}
	}
}

// Five cities doubled and Pune stayed flat, so Pune stands out, though it moved least and is
// smallest: neither the values that moved most nor the largest hold it.
func TestExplain_LeadIsFurthestFromTheWhole(t *testing.T) {
	values := []insights.ValueCount{
		value("Agra", 360, 180), value("Delhi", 360, 180), value("Goa", 360, 180),
		value("Mumbai", 360, 180), value("Surat", 360, 180), value("Pune", 100, 100),
	}
	f := &fakeCounter{
		counts: []int64{1900, 1000, 1000, 1000, 1000},
		total:  value("", 1900, 1000),
		dims:   []insights.DimensionCounts{dim("$city", values...)},
		all:    map[string][]insights.ValueCount{"$city": values},
		newest: longAgo.Add(-time.Minute),
	}
	if d := f.dims[0]; slices.ContainsFunc(slices.Concat(d.Moved, d.Largest), func(v insights.ValueCount) bool { return v.Value == "Pune" }) {
		t.Fatalf("Pune is among %v, so the case tests nothing", d)
	}
	o := explain(t, f, anHour().Build(), "UTC", longAgo).GetObserved()
	if want := value("", 1900, 1000); f.chart != want {
		t.Errorf("asked for values off %+v, want the chart's %+v", f.chart, want)
	}
	if l := o.GetLead(); l.GetProperty() != "$city" || l.GetValue().GetValue() != "Pune" {
		t.Errorf("lead = %v, want Pune", l)
	}
	if vs := valuesOf(o.GetDimensions()[0].GetValues()); slices.Contains(vs, "Pune") {
		t.Errorf("values %v hold Pune, want the five that moved most", vs)
	}
}

// The window's count went from 1000 to 1100 between the two reads, as events came in. The read
// picked the values furthest from the chart's change, so the lead is judged by that change too:
// A is furthest from it, though B is from the later count's.
func TestExplain_LeadIsJudgedByTheChartsChange(t *testing.T) {
	values := []insights.ValueCount{value("A", 620, 500), value("B", 210, 300), value("C", 270, 200)}
	f := &fakeCounter{
		counts: []int64{1000, 1000, 1000, 1000, 1000},
		total:  value("", 1100, 1000),
		dims:   []insights.DimensionCounts{dim("$os", values...)},
		all:    map[string][]insights.ValueCount{"$os": values},
		newest: longAgo.Add(-time.Minute),
	}
	o := explain(t, f, anHour().Build(), "UTC", longAgo).GetObserved()
	if want := value("", 1000, 1000); f.chart != want {
		t.Errorf("asked for values off %+v, want the chart's %+v", f.chart, want)
	}
	if l := o.GetLead(); l.GetValue().GetValue() != "A" {
		t.Errorf("lead = %v, want A", l)
	}
	if got := o.GetEventCount(); got != 1100 {
		t.Errorf("event count %d, want the later read's 1100", got)
	}
}

func TestExplain_ValuesThatMovedAgainstEachOther(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dims     []insights.DimensionCounts
		total    insights.ValueCount
		lead     string
		share    float64
		hasShare bool
	}{
		{
			"a small change", []insights.DimensionCounts{
				dim("$hostname", value("shop.example", 1998, 2000)),
				dim("$os", value("iOS", 900, 1000), value("Android", 1098, 1000)),
			}, value("", 1998, 2000), "iOS", 50, true,
		},
		{
			"no change", []insights.DimensionCounts{
				dim("$hostname", value("shop.example", 2000, 2000)),
				dim("$os", value("iOS", 900, 1000), value("Android", 1101, 1000), value("Windows", 999, 1000)),
			}, value("", 3000, 3000), "Android", 0, false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := tc.total.Baseline / 4
			o := explain(t, &fakeCounter{counts: []int64{tc.total.Count, n, n, n, n}, total: tc.total, dims: tc.dims}, anHour().Build(), "", longAgo).GetObserved()
			if o.GetDimensions()[0].GetProperty() != "$os" || o.GetLead().GetValue().GetValue() != tc.lead {
				t.Fatalf("leads with %s by %s, want %s by $os", o.GetLead().GetValue().GetValue(), o.GetDimensions()[0].GetProperty(), tc.lead)
			}
			if v := o.GetLead().GetValue(); v.HasChangeShare() != tc.hasShare || v.GetChangeShare() != tc.share {
				t.Errorf("its share is %v (set: %v), want %v (%v)", v.GetChangeShare(), v.HasChangeShare(), tc.share, tc.hasShare)
			}
		})
	}
}

// Without a baseline to compare with, nothing stands out: the rollup's order stays.
func TestExplain_WithoutABaseline(t *testing.T) {
	dims := func(weekly int64) []insights.DimensionCounts {
		return []insights.DimensionCounts{dim("$country", value("IN", 30, weekly), value("US", 20, weekly)), dim("$os", value("iOS", 50, weekly))}
	}
	t.Run("weeks of nothing", func(t *testing.T) {
		f := &fakeCounter{counts: []int64{50, 0, 0, 0, 0}, total: value("", 50, 0), dims: dims(0)}
		got := explain(t, f, anHour().Build(), "", longAgo)
		o := got.GetObserved()
		checkAddsUp(t, o)
		if o.GetBaseline() != 0 || o.HasChangeRatio() || !o.HasUsual() || o.GetUsual() || o.HasLead() || len(f.baseline) != 4 {
			t.Errorf("observed %v against %d windows", o, len(f.baseline))
		}
		if !slices.Equal(properties(o), []string{"$country", "$os"}) || o.GetDimensions()[0].GetValues()[0].GetChangeShare() != 0.6 {
			t.Errorf("dimensions %v", o.GetDimensions())
		}
		if got.GetTimeZone() != "UTC" {
			t.Errorf("a project without a zone has %q, want UTC", got.GetTimeZone())
		}
	})
	t.Run("a new event", func(t *testing.T) {
		f := &fakeCounter{counts: []int64{50, 1, 0, 0, 0}, total: insights.ValueCount{Count: 50}, dims: dims(0), isNew: true}
		got := explain(t, f, anHour().Build(), "", longAgo)
		o := got.GetObserved()
		checkAddsUp(t, o)
		if o.GetBaseline() != 0 || !o.HasBaseline() || o.HasChangeRatio() || o.HasUsual() || o.HasLead() || len(f.baseline) != 0 {
			t.Errorf("observed %v against %d windows", o, len(f.baseline))
		}
		for i, w := range got.GetBaselineWindows() {
			if w.GetExclusion() != findingsv1.Exclusion_EXCLUSION_NO_DATA_YET || w.GetEventCount() != f.counts[i+1] {
				t.Errorf("baseline window %d = %v", i+1, w)
			}
		}
	})
}

// A count is usual where its chart draws a range that holds it. Without one, the weeks it is compared with say what is.
func TestExplain_WhatIsUsual(t *testing.T) {
	for _, c := range []struct {
		name      string
		count     int64
		low, high float64 // the chart's range
		isNew     bool    // no week counts
		want      string
	}{
		{"on the low end of its range", 1100, 1100, 1300, false, "usual, 1100 to 1300"},
		{"on the high end", 1300, 1100, 1300, false, "usual, 1100 to 1300"},
		{"under it, though like the weeks before", 1099, 1100, 1300, false, "not usual, 1100 to 1300"},
		{"over it, though like the weeks before", 1050, 800, 1049, false, "not usual, 800 to 1049"},
		{"within it, though far from the weeks before", 2000, 1900, 2100, false, "usual, 1900 to 2100"},
		{"no range, like the weeks before", 834, 0, 0, false, "usual, 834 to 1200"},
		{"no range, under the weeks before", 833, 0, 0, false, "not usual, 834 to 1200"},
		{"no week that counts", 1000, 900, 1100, true, "nothing to go by"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeCounter{counts: []int64{c.count, 1000, 1000, 1000, 1000}, total: value("", c.count, 1000), low: c.low, high: c.high, isNew: c.isNew}
			if c.isNew {
				f.total.Baseline = 0
			}
			o := explain(t, f, anHour().Build(), "", longAgo).GetObserved()
			if got := usualOrNot(o); got != c.want {
				t.Errorf("%s, want %s", got, c.want)
			}
			if want := (insights.TimeWindow{From: noon, To: noon.Add(time.Hour)}); f.ranged != want {
				t.Errorf("asked for the range of %v, want %v", f.ranged, want)
			}
		})
	}
}

func usualOrNot(o *findingsv1.Observed) string {
	if !o.HasUsual() && !o.HasUsualLow() && !o.HasUsualHigh() {
		return "nothing to go by"
	}
	word := "not usual"
	if o.GetUsual() {
		word = "usual"
	}
	return fmt.Sprintf("%s, %d to %d", word, o.GetUsualLow(), o.GetUsualHigh())
}

// A small site can have had a day with 2 visitors in the four weeks before, so its range holds one. But where pug notes that the
// visitors fell, that day isn't usual.
func TestExplain_AFallThatPugNoted(t *testing.T) {
	day := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	hours := func(from, to int) (time.Time, time.Time) {
		return day.Add(time.Duration(from) * time.Hour), day.Add(time.Duration(to) * time.Hour)
	}
	note := func(origin annotationsv1.Origin, from, to int) *annotationsv1.Annotation {
		start, end := hours(from, to)
		return pugNote("fall", origin, start, end)
	}
	gap := note(annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, 1, 49)
	const usual, not = "usual, 2 to 30", "not usual, 2 to 30"
	for _, c := range []struct {
		name  string
		note  *annotationsv1.Annotation
		count int64 // beside 20 on the four weeks before; 2 unless set
		hours int   // the window's; 24 unless set
		set   func(*findingsv1.ExplainRequest)
		want  string
	}{
		{name: "a fall", note: gap, want: not},
		{name: "one that goes on", note: func() *annotationsv1.Annotation {
			n := proto.CloneOf(gap)
			n.ClearEndTime()
			n.SetOngoing(true)
			return n
		}(), want: not},
		{name: "an app's visitors", note: gap, set: func(r *findingsv1.ExplainRequest) { r.GetSpec().GetEvents()[0].GetEvent().SetKind("screen_view") }, want: not},
		{name: "a day on which the clocks went forward", note: gap, hours: 23, want: not},
		{name: "no note", want: usual},
		{name: "another note", note: note(annotationsv1.Origin_ORIGIN_RELEASE, 1, 49), want: usual},
		{name: "half of the day", note: note(annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, 12, 60), want: not},
		{name: "less of it", note: note(annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, 13, 61), want: usual},
		{name: "half of the usual visitors came", note: gap, count: 10, want: not},
		{name: "as many as in the weeks before", note: gap, count: 20, want: usual},
		{name: "one hour of it", note: gap, hours: 1, set: func(r *findingsv1.ExplainRequest) {
			from, to := hours(3, 4)
			r.SetTimeRange(timeRange(insights.TimeWindow{From: from, To: to}))
		}, want: usual},
		{name: "another event", note: gap, set: func(r *findingsv1.ExplainRequest) { r.GetSpec().GetEvents()[0].GetEvent().SetKind("sign_up") }, want: usual},
		{name: "pageviews", note: gap, set: func(r *findingsv1.ExplainRequest) {
			r.GetSpec().GetEvents()[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL)
		}, want: usual},
		{name: "one page's visitors", note: gap, set: func(r *findingsv1.ExplainRequest) {
			r.GetSpec().GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{onPage("/pricing")})
		}, want: usual},
		{name: "one page's visitors, by a filter on the chart", note: gap, set: func(r *findingsv1.ExplainRequest) {
			r.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{onPage("/pricing")}}.Build()})
		}, want: usual},
		{name: "one country's visitors", note: gap, set: func(r *findingsv1.ExplainRequest) {
			r.SetSeries(findingsv1.Series_builder{Property: proto.String("$country"), Value: proto.String("IN")}.Build())
		}, want: usual},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.count == 0 {
				c.count = 2
			}
			req := anHoursPeople().Build()
			req.SetSpec(visitorsOf("page_view"))
			req.SetGranularity(insightsv1.Granularity_GRANULARITY_DAY)
			req.SetTimeRange(timeRange(insights.TimeWindow{From: day, To: day.Add(time.Duration(cmp.Or(c.hours, 24)) * time.Hour)}))
			if c.set != nil {
				c.set(req)
			}
			notes := &fakeNotes{}
			if c.note != nil {
				notes.notes = append(notes.notes, c.note)
			}
			f := &fakeCounter{counts: []int64{c.count, 20, 20, 20, 20}, total: value("", c.count, 20), low: 2, high: 30}
			got, err := (&Service{counts: f, notes: notes}).Explain(t.Context(), "proj", "", req, longAgo)
			if err != nil {
				t.Fatal(err)
			}
			if got := usualOrNot(got.GetObserved()); got != c.want {
				t.Errorf("%s, want %s", got, c.want)
			}
		})
	}
}

// A week left out is in the record with its reason, and in no number.
func TestExplain_LeavesOutAnOddWeek(t *testing.T) {
	f := &fakeCounter{
		counts: []int64{1000, 1000, 1100, 100, 900},
		total:  insights.ValueCount{Count: 1000, Baseline: 3000},
		dims:   []insights.DimensionCounts{{Property: "$os", Moved: []insights.ValueCount{{Value: "iOS", Count: 1000, Baseline: 3000}}}},
	}
	got := explain(t, f, anHour().Build(), "", longAgo)
	o := got.GetObserved()
	checkAddsUp(t, o)
	if o.GetBaseline() != 1000 || !o.GetUsual() {
		t.Errorf("observed %v, want a baseline of 1000 and a usual count", o)
	}
	if w := got.GetBaselineWindows()[2]; w.GetExclusion() != findingsv1.Exclusion_EXCLUSION_UNUSUAL || w.GetEventCount() != 100 {
		t.Errorf("the odd week = %v", w)
	}
	for i, week := range []int{1, 2, 4} {
		if len(f.baseline) != 3 || !f.baseline[i].From.Equal(noon.AddDate(0, 0, -7*week)) {
			t.Fatalf("counted dimensions over %v, want weeks 1, 2 and 4", f.baseline)
		}
	}
	// Week 3 still bounds week 4, as it did when the windows were counted.
	if len(f.apart) != 1 || !f.apart[0].From.Equal(noon.AddDate(0, 0, -21)) {
		t.Errorf("counted dimensions apart from %v, want week 3", f.apart)
	}
}

// The biggest other values of the leading property show whether they moved with it.
func TestExplain_Controls(t *testing.T) {
	f := &fakeCounter{
		counts: []int64{700, 1000, 1000, 1000, 1000},
		total:  value("", 700, 1000),
		dims: []insights.DimensionCounts{{
			Property: "$city",
			Moved:    []insights.ValueCount{value("Pune", 0, 300), value("Delhi", 350, 350), value("Goa", 200, 200), value("Agra", 110, 110), value("Surat", 40, 40)},
			Largest:  []insights.ValueCount{value("Delhi", 350, 350), value("Pune", 0, 300), value("Goa", 200, 200), value("Agra", 110, 110)},
		}},
	}
	if l := explain(t, f, anHour().Build(), "", longAgo).GetObserved().GetLead(); l.GetValue().GetValue() != "Pune" || !slices.Equal(valuesOf(l.GetControls()), []string{"Delhi", "Goa", "Agra"}) {
		t.Errorf("lead = %v", l)
	}
	// A value that was small before isn't among the largest, and still there are three.
	f.total = value("", 1390, 1000)
	f.dims[0].Moved = []insights.ValueCount{value("Surat", 400, 10)}
	f.dims[0].Largest = []insights.ValueCount{value("Delhi", 360, 360), value("Pune", 300, 300), value("Goa", 200, 200), value("Agra", 130, 130)}
	if l := explain(t, f, anHour().Build(), "", longAgo).GetObserved().GetLead(); l.GetValue().GetValue() != "Surat" || !slices.Equal(valuesOf(l.GetControls()), []string{"Delhi", "Pune", "Goa"}) {
		t.Errorf("lead = %v", l)
	}
	// Under 5% of the baseline a value says little about the rest.
	f.total = value("", 700, 1000)
	f.dims[0].Moved = []insights.ValueCount{value("Pune", 0, 300)}
	f.dims[0].Largest = []insights.ValueCount{value("Delhi", 350, 660), value("Pune", 0, 300), value("Surat", 40, 40)}
	if l := explain(t, f, anHour().Build(), "", longAgo).GetObserved().GetLead(); !slices.Equal(valuesOf(l.GetControls()), []string{"Delhi"}) {
		t.Errorf("controls = %v, want Delhi alone", valuesOf(l.GetControls()))
	}
}

// A series' own number is its bar's, and its breakdowns come from events. Whichever holds more,
// the count is at least the rows beside it, and the difference is other's.
func TestExplain_ASeriesCountsAsItsBar(t *testing.T) {
	series := findingsv1.Series_builder{Property: proto.String("$os"), Value: proto.String("iOS")}.Build()
	for name, tc := range map[string]struct {
		bar, events       int64
		wantCount, wantIn int64 // the count, and what of it is in $country's other
	}{
		"the bar counts an event stored twice":  {1000, 997, 1000, 3},
		"events came while the window was open": {1000, 1003, 1003, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeCounter{
				counts: []int64{tc.bar, 2000, 2000, 2000, 2000},
				total:  insights.ValueCount{Count: tc.events, Baseline: 7990},
				dims: []insights.DimensionCounts{
					{Property: "$country", Moved: []insights.ValueCount{{Value: "IN", Count: tc.events, Baseline: 7990}}},
					{Property: "$os", Moved: []insights.ValueCount{{Value: "iOS", Count: tc.events, Baseline: 7990}}},
				},
			}
			req := anHour()
			req.Series = series
			got := explain(t, f, req.Build(), "", longAgo)
			o := got.GetObserved()
			checkAddsUp(t, o)
			if o.GetEventCount() != tc.wantCount || o.GetBaseline() != 2000 || o.GetDimensions()[0].GetOther().GetEventCount() != tc.wantIn {
				t.Errorf("observed %v, want %d with %d in other", o, tc.wantCount, tc.wantIn)
			}
			if !slices.Equal(properties(o), []string{"$country"}) {
				t.Errorf("dimensions %v: the series' own property says nothing about it", properties(o))
			}
			if !proto.Equal(got.GetSeries(), series) {
				t.Errorf("series = %v", got.GetSeries())
			}
			if want := (insights.SeriesValue{Property: "$os", Value: "iOS"}); f.rangedOf == nil || *f.rangedOf != want {
				t.Errorf("asked for the usual range of %v, want that of %v", f.rangedOf, want)
			}
		})
	}
}

// A person sees only "internal error" for this, so the log has to name the zone.
func TestExplain_LogsAZoneThatWontLoad(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	if _, err := (&Service{counts: &fakeCounter{}, notes: &fakeNotes{}}).Explain(t.Context(), "proj", "Mars/Olympus", anHour().Build(), time.Now()); err == nil {
		t.Error("explained a window in a zone that doesn't exist")
	}
	for _, want := range []string{"level=ERROR", "Mars/Olympus", "project_id=proj"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logged %q, want %s in it", logs.String(), want)
		}
	}
}

// A window that isn't over is compared with as much of the weeks before, at the same local time.
func TestExplain_CutsAnOpenWindowAtNow(t *testing.T) {
	now := noon.Add(20*time.Minute + 1234567*time.Nanosecond)
	f := &fakeCounter{counts: []int64{10, 10, 10, 10, 10}, total: value("", 10, 10)}
	got := explain(t, f, anHour().Build(), "", now)
	cut := noon.Add(20*time.Minute + time.Millisecond)
	if tr := got.GetTimeRange(); !tr.GetFrom().AsTime().Equal(noon) || !tr.GetTo().AsTime().Equal(cut) || !got.GetFilling() {
		t.Errorf("explained %v (filling: %v), want up to %v", tr, got.GetFilling(), cut)
	}
	for i, w := range f.windows {
		if !w.From.Equal(noon.AddDate(0, 0, -7*i)) || !w.To.Equal(cut.AddDate(0, 0, -7*i)) {
			t.Errorf("window %d is %v", i, w)
		}
	}
	if want := (insights.TimeWindow{From: noon.AddDate(0, 0, -28-28), To: noon}); !f.days.From.Equal(want.From) || !f.days.To.Equal(want.To) {
		t.Errorf("looked for the first day in %v, want %v", f.days, want)
	}

	for after, filling := range map[time.Duration]bool{3*time.Hour - time.Second: true, 3 * time.Hour: false} {
		if got := explain(t, f, anHour().Build(), "", noon.Add(time.Hour+after)); got.GetFilling() != filling {
			t.Errorf("%s after its end, filling is %v", after, got.GetFilling())
		}
	}
	for _, now := range []time.Time{noon.Add(30 * time.Second), noon.AddDate(0, 0, -1)} {
		if _, err := (&Service{counts: f, notes: &fakeNotes{}}).Explain(t.Context(), "proj", "", anHour().Build(), now); !errors.Is(err, ErrTooEarly) {
			t.Errorf("at %v: %v, want ErrTooEarly", now, err)
		}
	}
}

func TestExplain_ComparesWithAsManyWindowsAsAsked(t *testing.T) {
	f := &fakeCounter{counts: []int64{10, 10, 10}, total: insights.ValueCount{Count: 10, Baseline: 20}}
	req := anHour()
	req.BaselineWindowCount = proto.Int32(2)
	if got := explain(t, f, req.Build(), "", longAgo); len(got.GetBaselineWindows()) != 2 || got.GetObserved().GetBaseline() != 10 {
		t.Errorf("compared with %v, baseline %v", got.GetBaselineWindows(), got.GetObserved().GetBaseline())
	}
}

// The week before New York's clocks went back, 12:00 UTC was 8:00, not 7:00.
func TestExplain_WeeksKeepTheProjectsLocalTime(t *testing.T) {
	f := &fakeCounter{counts: []int64{10, 10, 10, 10, 10}, total: value("", 10, 10)}
	from := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	req := anHour()
	req.TimeRange = commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(from.Add(time.Hour))}.Build()
	explain(t, f, req.Build(), "America/New_York", longAgo)
	if want := time.Date(2026, 10, 27, 11, 0, 0, 0, time.UTC); !f.windows[1].From.Equal(want) {
		t.Errorf("a week earlier starts at %v, want %v", f.windows[1].From.UTC(), want)
	}
}

// The handler tells a count that is too large by its error. A rollup can serve a series' own count
// and not its breakdowns, so either read can be the one that fails.
func TestExplain_ReturnsWhatTheCountsFailedWith(t *testing.T) {
	for name, f := range map[string]*fakeCounter{
		"the windows":    {counts: []int64{0, 0, 0, 0, 0}, err: insights.ErrTooManyRows},
		"the dimensions": {counts: []int64{0, 0, 0, 0, 0}, dimErr: insights.ErrTooManyRows},
		"the days":       {counts: []int64{0, 0, 0, 0, 0}, daysErr: insights.ErrTooManyRows},
		"the range":      {counts: []int64{0, 0, 0, 0, 0}, rangeErr: insights.ErrTooManyRows},
	} {
		got, err := (&Service{counts: f, notes: &fakeNotes{}}).Explain(t.Context(), "proj", "", anHour().Build(), longAgo)
		if !errors.Is(err, insights.ErrTooManyRows) || got != nil {
			t.Errorf("%s: %v, %v, want ErrTooManyRows", name, got, err)
		}
	}
}
