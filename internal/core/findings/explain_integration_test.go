package findings_test

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/findings"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/releases"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

const total = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL

func stored(project, kind string, at time.Time, auto map[string]string) testutil.Event {
	return testutil.Event{
		EventID: uuid.NewString(), ProjectID: project, DistinctID: "u1", Kind: kind,
		SessionID: uuid.NewString(), Auto: auto, OccurTime: at,
	}
}

// chart is a trends chart of sign_up's count, or with people of who signed up. With total it is its
// segmentation: one number for the whole window.
type chart struct {
	people      bool
	total       bool
	tz          string
	granularity insightsv1.Granularity
	from, to    time.Time
	bots        bool
	filter      *commonv1.PropertyFilter
	notes       *annotations.Service // the project's notes; none when nil
}

func (c chart) spec(breakdown string) *insightsv1.InsightQuerySpec {
	b := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events:      []*insightsv1.EventQuery{event("sign_up", total)},
		IncludeBots: proto.Bool(c.bots),
	}
	if c.people {
		b.Events[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)
	}
	if c.total {
		b.InsightType = insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum()
	}
	if c.filter != nil {
		b.FilterGroups = []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{c.filter}}.Build()}
	}
	if breakdown != "" {
		b.Breakdowns = []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: &breakdown}.Build()}
	}
	return b.Build()
}

// bars draws the chart: each series' value at each bucket.
func (c chart) bars(ctx context.Context, t *testing.T, x *insights.Executor, project, breakdown string, now time.Time) map[string]map[int64]int64 {
	t.Helper()
	resp, err := insights.ExecuteQuery(ctx, x, project, insightsv1.QueryRequest_builder{
		Spec: c.spec(breakdown), Granularity: c.granularity.Enum(), Timezone: &c.tz,
		TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(c.from), To: timestamppb.New(c.to)}.Build(),
	}.Build(), now)
	if err != nil {
		t.Fatalf("draw the chart: %v", err)
	}
	if c.total {
		return map[string]map[int64]int64{"": {c.from.Unix(): int64(resp.GetSegmentation().GetTotal())}}
	}
	out := map[string]map[int64]int64{}
	for _, s := range resp.GetTrends().GetSeries() {
		points := map[int64]int64{}
		for _, p := range s.GetPoints() {
			points[p.GetTime().AsTime().Unix()] += int64(p.GetValue())
		}
		out[s.GetBreakdown()[breakdown]] = points
	}
	return out
}

// of returns the trends chart over one window, a single bucket of it, and with series only of that $os value.
func (c chart) of(series *string, window *commonv1.TimeRange) chart {
	c.total, c.from, c.to = false, window.GetFrom().AsTime(), window.GetTo().AsTime()
	if series != nil {
		f := commonv1.PropertyFilter_builder{Property: proto.String("$os"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: series}
		if *series == "" {
			f.Operator, f.Value = commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET.Enum(), nil
		}
		c.filter = f.Build()
	}
	return c
}

// usual returns the ends of the usual range that the chart draws, one for each bucket.
func (c chart) usual(ctx context.Context, t *testing.T, x *insights.Executor, project string, now time.Time) (ranges [][2]int64) {
	t.Helper()
	spec := c.spec("")
	spec.SetIncludeUsualRange(true)
	resp, err := insights.ExecuteQuery(ctx, x, project, insightsv1.QueryRequest_builder{
		Spec: spec, Granularity: c.granularity.Enum(), Timezone: &c.tz,
		TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(c.from), To: timestamppb.New(c.to)}.Build(),
	}.Build(), now)
	if err != nil || resp.GetTrends().GetUsualRange().GetFailed() {
		t.Fatalf("draw the chart's usual range: %v, %v", resp.GetTrends().GetUsualRange(), err)
	}
	for _, p := range resp.GetTrends().GetUsualRange().GetPoints() {
		ranges = append(ranges, [2]int64{int64(p.GetLow()), int64(p.GetHigh())})
	}
	return ranges
}

// barsOf draws the chart over one window, a single bucket of it, broken down by property: how many
// people each value has there, or with series each of that $os value's people.
func (c chart) barsOf(ctx context.Context, t *testing.T, x *insights.Executor, project, property string, series *string, window *commonv1.TimeRange, now time.Time) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for value, points := range c.of(series, window).bars(ctx, t, x, project, property, now) {
		if len(points) != 1 {
			t.Fatalf("%s by %s has %d buckets, want 1", value, property, len(points))
		}
		for _, n := range points {
			out[value] = n
		}
	}
	return out
}

func (c chart) explain(ctx context.Context, t *testing.T, x *insights.Executor, project string, series *findingsv1.Series, from, to, now time.Time) *findingsv1.Finding {
	t.Helper()
	notes := c.notes
	if notes == nil {
		notes = annotations.NewService(testutil.SetupPostgres(t).PgW)
	}
	got, err := findings.NewService(x, notes, nil).Explain(ctx, project, c.tz, findingsv1.ExplainRequest_builder{
		Spec: c.spec(""), Series: series, Granularity: c.granularity.Enum(),
		TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build(),
	}.Build(), now)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	return got
}

// A finding's count is the bar it explains, its windows are the bars of the weeks before, and its usual
// range is the one the chart draws there, of events and of people, whatever the zone, the rollups, the
// settings and the filters. Every property's values make up the same count of events, and each value's
// people are its bar.
func TestIntegration_FindingEqualsItsChart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	const (
		hour = insightsv1.Granularity_GRANULARITY_HOUR
		day  = insightsv1.Granularity_GRANULARITY_DAY
		week = insightsv1.Granularity_GRANULARITY_WEEK
	)
	now := time.Date(2026, 12, 15, 12, 20, 0, 0, time.UTC)

	// Nine weeks of sign-ups, so that the first day of data is long before the oldest window, and
	// half the Indian ones gone from the 14th on.
	var events []testutil.Event
	for at, i := now.AddDate(0, 0, -63).Truncate(time.Hour), 0; at.Before(now); at, i = at.Add(19*time.Minute), i+1 {
		auto := map[string]string{
			"$country":  []string{"IN", "US", "DE"}[i%3],
			"$os":       []string{"iOS", "Android", "iOS", "Windows", ""}[i%5],
			"$city":     fmt.Sprintf("City%d", i%8),
			"$hostname": "shop.example",
		}
		if auto["$country"] == "IN" && i%2 == 0 && !at.Before(time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)) {
			continue
		}
		if i%9 == 4 {
			auto["$bot"] = "true"
		}
		e := stored("proj", "sign_up", at, auto)
		e.DistinctID = fmt.Sprintf("u%d", i%23)
		if i%7 == 0 {
			e.DistinctID = "cookieless-c1"
		}
		events = append(events, e)
		if i%4 == 0 {
			events = append(events, stored("proj", "page_view", at, auto), stored("proj_other", "sign_up", at, auto))
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	// The day's last millisecond, which a preset that ends 23:59:59.999 covers on the rollup.
	testutil.InsertEvents(ctx, t, ch.Conn, stored("proj", "sign_up", time.Date(2026, 12, 14, 23, 59, 59, 999_000_000, time.UTC), map[string]string{"$os": "iOS", "$country": "US"}))
	// One sign-up on iOS stored twice. Merged, events hold it once, and the rollups twice.
	twice := stored("proj", "sign_up", time.Date(2026, 12, 10, 10, 7, 0, 0, time.UTC), map[string]string{"$os": "iOS", "$country": "US"})
	testutil.InsertEvents(ctx, t, ch.Conn, twice)
	testutil.InsertEvents(ctx, t, ch.Conn, twice)
	if err := ch.Conn.Exec(ctx, "OPTIMIZE TABLE events FINAL"); err != nil {
		t.Fatal(err)
	}

	zone := func(name string) *time.Location {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		return loc
	}
	local := func(tz string, d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, zone(tz)) }
	whole := func(tz string, granularity insightsv1.Granularity) chart {
		return chart{tz: tz, granularity: granularity, from: local(tz, 1, 0).AddDate(0, 0, -28), to: local(tz, 15, 0)}
	}
	hourly := func(tz string, d int) chart {
		return chart{tz: tz, granularity: hour, from: local(tz, d, 0), to: local(tz, d+1, 0)}
	}

	notes := annotations.NewService(testutil.SetupPostgres(t).PgW)
	for _, tc := range []struct {
		name     string
		rollup   bool
		chart    chart
		series   *string // a value of $os
		from, to time.Time
		weeks    bool // whether the chart shows the weeks before too
		gap      bool // whether the twice-stored event sits between the count and its rows
	}{
		{name: "a day in Kolkata", rollup: true, chart: whole("Asia/Kolkata", day), from: local("Asia/Kolkata", 14, 0), to: local("Asia/Kolkata", 15, 0), weeks: true},
		{name: "an hour", rollup: true, chart: hourly("", 14), from: local("", 14, 9), to: local("", 14, 10)},
		{name: "a day in Kathmandu, from events", rollup: true, chart: whole("Asia/Kathmandu", day), from: local("Asia/Kathmandu", 14, 0), to: local("Asia/Kathmandu", 15, 0), weeks: true},
		{name: "the hour still open", rollup: true, chart: chart{granularity: hour, from: local("", 15, 0), to: now}, from: local("", 15, 12), to: local("", 15, 13)},
		{name: "the hour still open, without the 30-minute rollup", chart: chart{granularity: hour, from: local("", 15, 0), to: now}, from: local("", 15, 12), to: local("", 15, 13)},
		{name: "yesterday, as the app ends it", rollup: true, chart: chart{granularity: day, from: local("", 14, 0), to: local("", 15, 0).Add(-time.Millisecond)}, from: local("", 14, 0), to: local("", 15, 0).Add(-time.Millisecond)},
		{name: "yesterday, as the app ends it, without the 30-minute rollup", chart: chart{granularity: day, from: local("", 14, 0), to: local("", 15, 0).Add(-time.Millisecond)}, from: local("", 14, 0), to: local("", 15, 0).Add(-time.Millisecond)},
		{name: "with bots", rollup: true, chart: func() chart { c := whole("", day); c.bots = true; return c }(), from: local("", 14, 0), to: local("", 15, 0), weeks: true},
		{name: "one country", rollup: true, chart: func() chart {
			c := whole("", day)
			c.filter = commonv1.PropertyFilter_builder{Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("IN")}.Build()
			return c
		}(), from: local("", 14, 0), to: local("", 15, 0), weeks: true},
		{name: "the day with an event stored twice", rollup: true, chart: whole("", day), from: local("", 10, 0), to: local("", 11, 0), weeks: true},
		{name: "that day's total", rollup: true, chart: chart{total: true, granularity: day, from: local("", 10, 0), to: local("", 11, 0)}, from: local("", 10, 0), to: local("", 11, 0)},
		{name: "that day's total, from events", rollup: true, chart: chart{total: true, tz: "Asia/Kathmandu", granularity: day, from: local("Asia/Kathmandu", 10, 0), to: local("Asia/Kathmandu", 11, 0)}, from: local("Asia/Kathmandu", 10, 0), to: local("Asia/Kathmandu", 11, 0)},
		{name: "iOS on that day", rollup: true, chart: whole("", day), series: proto.String("iOS"), from: local("", 10, 0), to: local("", 11, 0), weeks: true, gap: true},
		{name: "iOS on that day in Kathmandu, from events", rollup: true, chart: whole("Asia/Kathmandu", day), series: proto.String("iOS"), from: local("Asia/Kathmandu", 10, 0), to: local("Asia/Kathmandu", 11, 0), weeks: true},
		{name: "the sign-ups without an OS", rollup: true, chart: whole("", day), series: proto.String(""), from: local("", 14, 0), to: local("", 15, 0), weeks: true},
		{name: "a week from Monday", rollup: true, chart: chart{granularity: week, from: local("", 7, 0).AddDate(0, 0, -28), to: local("", 14, 0)}, from: local("", 7, 0), to: local("", 14, 0), weeks: true},
		{name: "a day on the daily rollup", chart: whole("", day), from: local("", 14, 0), to: local("", 15, 0), weeks: true},
		{name: "a day without a rollup", chart: whole("Asia/Kolkata", day), from: local("Asia/Kolkata", 14, 0), to: local("Asia/Kolkata", 15, 0), weeks: true},
	} {
		for _, people := range []bool{false, true} {
			name := tc.name + "/events"
			if people {
				name = tc.name + "/people"
			}
			t.Run(name, func(t *testing.T) {
				c := tc.chart
				c.people, c.notes = people, notes
				x := insights.NewExecutor(ch.Conn, insights.WithRollup30m(tc.rollup))
				breakdown, seriesValue := "", ""
				var series *findingsv1.Series
				if tc.series != nil {
					breakdown, seriesValue = "$os", *tc.series
					series = findingsv1.Series_builder{Property: &breakdown, Value: tc.series}.Build()
				}
				bars := c.bars(ctx, t, x, "proj", breakdown, now)[seriesValue]
				got := c.explain(ctx, t, x, "proj", series, tc.from, tc.to, now)
				o := got.GetObserved()
				count := o.GetEventCount()
				if people {
					count = o.GetUserCount()
				}
				if want := bars[tc.from.Unix()]; count != want || want == 0 || o.HasUserCount() != people || o.HasEventCount() == people {
					t.Errorf("counted %d, its bar is %d: %v", count, want, o)
				}
				if len(got.GetBaselineWindows()) != 4 {
					t.Fatalf("%d baseline windows", len(got.GetBaselineWindows()))
				}
				sum, kept := 0.0, 0.0
				for i, w := range got.GetBaselineWindows() {
					n := w.GetEventCount() + w.GetUserCount() // one of them is unset
					if want := bars[w.GetTimeRange().GetFrom().AsTime().Unix()]; tc.weeks && (n != want || want == 0) || w.HasUserCount() != people || w.HasEventCount() == people {
						t.Errorf("window %d counts %d, its bar is %d: %v", i+1, n, want, w)
					}
					if w.HasExclusion() {
						t.Errorf("window %d is left out: %s", i+1, w.GetExclusion())
					}
					sum, kept = sum+float64(n), kept+1
				}
				if math.Abs(o.GetBaseline()-sum/kept) > 1e-9 {
					t.Errorf("baseline %v, want the windows' mean %v", o.GetBaseline(), sum/kept)
				}
				low, high := o.GetUsualLow(), o.GetUsualHigh()
				drawn := c.of(tc.series, got.GetTimeRange()).usual(ctx, t, x, "proj", now)
				if over := !tc.to.After(now); over && !slices.Equal(drawn, [][2]int64{{low, high}}) || !over && len(drawn) > 0 {
					t.Errorf("usual from %d to %d, and the chart draws %v", low, high, drawn)
				}
				if o.GetUsual() != (low <= count && count <= high) || !o.HasUsual() || high == 0 {
					t.Errorf("%d is usual: %v, going by %d to %d", count, o.GetUsual(), low, high)
				}
				if len(o.GetDimensions()) < 3 {
					t.Errorf("%d dimensions: %v", len(o.GetDimensions()), o.GetDimensions())
				}
				for _, d := range o.GetDimensions() {
					if people {
						checkPeople(ctx, t, c, x, d, tc.series, got, now)
						continue
					}
					// What every property's rows add up to, with the events no value of the fixture
					// accounts for in other: all of it where nothing sits between the count and its rows.
					count, baseline := d.GetOther().GetEventCount(), d.GetOther().GetBaseline()
					for _, v := range d.GetValues() {
						count, baseline = count+v.GetEventCount(), baseline+v.GetBaseline()
					}
					if count != o.GetEventCount() || math.Abs(baseline-o.GetBaseline()) > 1e-9 {
						t.Errorf("%s adds up to %d and %v, want %d and %v", d.GetProperty(), count, baseline, o.GetEventCount(), o.GetBaseline())
					}
					if few := d.GetProperty() == "$country" || d.GetProperty() == "$hostname"; few && d.HasOther() != tc.gap {
						t.Errorf("%s has every value listed, and other = %v", d.GetProperty(), d.GetOther())
					}
				}
			})
		}
	}
}

// checkPeople checks that each of d's values has as many people as its own bar, in the window and on
// average over the weeks before, and that nothing is said to be the rest.
func checkPeople(ctx context.Context, t *testing.T, c chart, x *insights.Executor, d *findingsv1.DimensionChange, series *string, f *findingsv1.Finding, now time.Time) {
	t.Helper()
	if d.HasOther() {
		t.Errorf("%s has other = %v", d.GetProperty(), d.GetOther())
	}
	window := c.barsOf(ctx, t, x, "proj", d.GetProperty(), series, f.GetTimeRange(), now)
	weeks := map[string]int64{}
	for _, w := range f.GetBaselineWindows() {
		for value, n := range c.barsOf(ctx, t, x, "proj", d.GetProperty(), series, w.GetTimeRange(), now) {
			weeks[value] += n
		}
	}
	for _, v := range d.GetValues() {
		if want := window[v.GetValue()]; v.GetUserCount() != want || v.HasEventCount() || v.HasChangeShare() {
			t.Errorf("%s %q = %v, its bar is %d", d.GetProperty(), v.GetValue(), v, want)
		}
		if want := float64(weeks[v.GetValue()]) / 4; math.Abs(v.GetBaseline()-want) > 1e-9 {
			t.Errorf("%s %q has a baseline of %v, its bars' mean is %v", d.GetProperty(), v.GetValue(), v.GetBaseline(), want)
		}
	}
}

// Over several bars each person counts once, so a finding holds fewer people than its bars added
// up: the number the same span shows as one total.
func TestIntegration_PeopleOverSeveralBars(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	from := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	now := from.AddDate(0, 0, 4)
	// Ann comes every day, and one other person a day, who sees two pages.
	var events []testutil.Event
	for d := range 63 {
		at := from.AddDate(0, 0, 2-d)
		for i, who := range []string{"ann", fmt.Sprintf("day%d", d), fmt.Sprintf("day%d", d)} {
			e := stored("proj", "sign_up", at.Add(time.Duration(i+1)*time.Hour), map[string]string{"$pathname": []string{"/", "/", "/pricing"}[i]})
			e.DistinctID = who
			events = append(events, e)
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	x := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
	c := chart{people: true, granularity: insightsv1.Granularity_GRANULARITY_DAY, from: from, to: from.AddDate(0, 0, 3)}
	o := c.explain(ctx, t, x, "proj", nil, c.from, c.to, now).GetObserved()

	var bars int64
	for _, n := range c.bars(ctx, t, x, "proj", "", now)[""] {
		bars += n
	}
	c.total = true
	if all := c.bars(ctx, t, x, "proj", "", now)[""][from.Unix()]; bars != 6 || all != 4 || o.GetUserCount() != all || o.GetBaseline() != 4 || !o.GetUsual() {
		t.Errorf("observed %v, want 4 people: three bars of 2 add up to %d, and their total is %d", o, bars, all)
	}
	for _, d := range o.GetDimensions() {
		for _, v := range d.GetValues() {
			if want := map[string]int64{"/": 4, "/pricing": 3}[v.GetValue()]; d.GetProperty() == "$pathname" && (v.GetUserCount() != want || v.GetBaseline() != float64(want)) {
				t.Errorf("%q = %v, want %d people both times", v.GetValue(), v, want)
			}
		}
	}
}

// India's drop is found, and said to be India's.
func TestIntegration_ExplainFindsADrop(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	from := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	now := from.AddDate(0, 0, 2)
	var events []testutil.Event
	for d := range 63 {
		for i := range 400 {
			country := []string{"IN", "US"}[i%2]
			if d == 0 && country == "IN" && i%10 != 0 {
				continue
			}
			events = append(events, stored("proj", "sign_up", from.AddDate(0, 0, -d).Add(time.Duration(i)*3*time.Minute),
				map[string]string{"$country": country, "$os": []string{"iOS", "Android", "Windows"}[i%3]}))
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	c := chart{granularity: insightsv1.Granularity_GRANULARITY_DAY}
	x := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
	o := c.explain(ctx, t, x, "proj", nil, from, from.AddDate(0, 0, 1), now).GetObserved()
	if o.GetEventCount() != 240 || o.GetBaseline() != 400 || o.GetChangeRatio() != -0.4 || o.GetUsual() {
		t.Errorf("observed %v", o)
	}
	l := o.GetLead()
	if l.GetProperty() != "$country" || l.GetValue().GetValue() != "IN" || l.GetValue().GetChangeShare() != 1 ||
		len(l.GetControls()) != 1 || l.GetControls()[0].GetValue() != "US" || l.GetControls()[0].GetChange() != 0 {
		t.Errorf("lead = %v", l)
	}
	if o := c.explain(ctx, t, x, "proj", nil, from.AddDate(0, 0, -1), from, now).GetObserved(); !o.GetUsual() || o.GetChange() != 0 {
		t.Errorf("an ordinary day: %v", o)
	}
}

// Nothing caps occur_time, so a device with a wrong clock dates an event years back, or ahead.
// The first must not make a new event look old, nor the second the data look current.
func TestIntegration_ExplainWithWrongClocks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	from := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	now := from.AddDate(0, 0, 1).Add(6 * time.Hour)
	var events []testutil.Event
	for i := range 11 * 200 { // the ten days before, and the day asked about
		events = append(events, stored("proj", "sign_up", from.AddDate(0, 0, -10).Add(time.Duration(i)*7*time.Minute+12*time.Second), nil))
	}
	newest := events[len(events)-1].OccurTime
	events = append(events,
		stored("proj", "sign_up", time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC), nil),
		stored("proj", "sign_up", from.AddDate(0, 0, -40), nil),
		stored("proj", "sign_up", now.AddDate(0, 1, 0), nil),
	)
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	c := chart{granularity: insightsv1.Granularity_GRANULARITY_DAY}
	got := c.explain(ctx, t, insights.NewExecutor(ch.Conn, insights.WithRollup30m(true)), "proj", nil, from, from.AddDate(0, 0, 1), now)
	var exclusions []findingsv1.Exclusion
	for _, w := range got.GetBaselineWindows() {
		exclusions = append(exclusions, w.GetExclusion())
	}
	if want := []findingsv1.Exclusion{0, findingsv1.Exclusion_EXCLUSION_NO_DATA_YET, findingsv1.Exclusion_EXCLUSION_NO_DATA_YET, findingsv1.Exclusion_EXCLUSION_NO_DATA_YET}; !slices.Equal(exclusions, want) {
		t.Errorf("left out %v, want the three weeks before the event began", exclusions)
	}
	if !got.GetNewestEventTime().AsTime().Equal(newest) {
		t.Errorf("newest event at %v, want %v", got.GetNewestEventTime().AsTime(), newest)
	}
}

// Notes stored through the notes service reach a finding: an incident over a baseline day leaves
// it out, and a release just before the window is named near it.
func TestIntegration_ExplainReadsStoredNotes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	pg := testutil.SetupPostgres(t).PgW
	project, org, author := xid.New().String(), xid.New().String(), xid.New().String()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Ada', 'ada@example.com', '', '')", []any{author}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
	} {
		if _, err := pg.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}
	notes := annotations.NewService(pg)
	from := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	weekAgo := from.AddDate(0, 0, -7)
	incident, err := notes.Create(ctx, project, author, annotations.PersonNote{
		Text: "API down", Start: weekAgo.Add(9 * time.Hour), End: weekAgo.Add(12 * time.Hour), Category: commonannotationsv1.Category_CATEGORY_INCIDENT,
	})
	if err != nil {
		t.Fatal(err)
	}
	release, err := notes.Create(ctx, project, author, annotations.PersonNote{
		Text: "iOS 2.4.0\nPhased rollout", Start: from.Add(-40 * time.Minute), Category: commonannotationsv1.Category_CATEGORY_RELEASE,
	})
	if err != nil {
		t.Fatal(err)
	}
	var events []testutil.Event
	for d := range 63 {
		for i := range 100 {
			events = append(events, stored(project, "sign_up", from.AddDate(0, 0, -d).Add(time.Duration(i)*13*time.Minute), nil))
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	c := chart{granularity: insightsv1.Granularity_GRANULARITY_DAY, notes: notes}
	got := c.explain(ctx, t, insights.NewExecutor(ch.Conn, insights.WithRollup30m(true)), project, nil, from, from.AddDate(0, 0, 1), from.AddDate(0, 0, 2))
	if w := got.GetBaselineWindows()[0]; w.GetExclusion() != findingsv1.Exclusion_EXCLUSION_NOTE || w.GetAnnotationId() != incident.GetId() {
		t.Errorf("week 1 = %v, want left out for the incident", w)
	}
	if n := got.GetNearby(); len(n) != 1 || n[0].GetAnnotationId() != release.GetId() || n[0].GetTitle() != "iOS 2.4.0" || n[0].GetBeforeWindow().AsDuration() != 40*time.Minute {
		t.Errorf("nearby %v, want the release, 40 minutes before", n)
	}
}

// After a note, the comparison on it says what an assistant would: the same five counts Explain
// gives, and for a figure Explain can't count, what a query over Explain's windows gives.
func TestIntegration_CompareAgreesWithExplain(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	pg := testutil.SetupPostgres(t).PgW
	project, org, author := xid.New().String(), xid.New().String(), xid.New().String()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Ada', 'ada@example.com', '', '')", []any{author}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
	} {
		if _, err := pg.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}
	notes := annotations.NewService(pg)
	at := time.Date(2026, 12, 1, 15, 20, 0, 0, time.UTC)
	release, err := notes.Create(ctx, project, author, annotations.PersonNote{Text: "iOS 2.4.0", Start: at, Category: commonannotationsv1.Category_CATEGORY_RELEASE})
	if err != nil {
		t.Fatal(err)
	}
	campaign, err := notes.Create(ctx, project, author, annotations.PersonNote{Text: "Winter sale", Start: at.AddDate(0, 0, 2), Category: commonannotationsv1.Category_CATEGORY_CAMPAIGN})
	if err != nil {
		t.Fatal(err)
	}

	// Six visits a day for eight weeks before the release, half of them of one page. After it ten a
	// day, two of them of one page.
	var events []testutil.Event
	for d := range 63 {
		visits, bounces := 6, 3
		if d < 7 {
			visits, bounces = 10, 2
		}
		for i := range visits {
			e := stored(project, "page_view", at.AddDate(0, 0, 6-d).Add(time.Duration(i)*2*time.Hour), nil)
			e.DistinctID = fmt.Sprintf("d%d-%d", d, i)
			events = append(events, e)
			if i >= bounces {
				e.EventID, e.OccurTime = uuid.NewString(), e.OccurTime.Add(time.Minute)
				events = append(events, e)
			}
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	now := at.AddDate(0, 0, 20)

	visitors := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events:      []*insightsv1.EventQuery{event("page_view", insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)},
	}.Build()
	bounceRate := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Session:     insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE.Enum()}.Build(),
	}.Build()
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("rollup=%v", on), func(t *testing.T) {
			x := insights.NewExecutor(ch.Conn, insights.WithRollup30m(on))
			service := findings.NewService(x, notes, nil)
			compare := func(chart *insightsv1.InsightQuerySpec) *annotationsv1.Comparison {
				t.Helper()
				resp, err := service.Compare(ctx, project, "", annotationsv1.CompareRequest_builder{Id: proto.String(release.GetId()), ChartQuery: chart}.Build(), now)
				if err != nil {
					t.Fatalf("compare: %v", err)
				}
				return resp.GetComparison()
			}
			explained, err := service.Explain(ctx, project, "", findingsv1.ExplainRequest_builder{AnnotationId: proto.String(release.GetId())}.Build(), now)
			if err != nil {
				t.Fatalf("explain: %v", err)
			}

			people, rate := compare(visitors), compare(bounceRate)
			if got := people.GetAfter(); got.GetValue() != 70 || int64(got.GetValue()) != explained.GetObserved().GetUserCount() || !proto.Equal(got.GetTimeRange(), explained.GetTimeRange()) {
				t.Errorf("%v after the release, want 70, as Explain says: %v over %v", got, explained.GetObserved().GetUserCount(), explained.GetTimeRange())
			}
			if len(people.GetEarlier()) != 4 || len(rate.GetEarlier()) != 4 || len(explained.GetBaselineWindows()) != 4 {
				t.Fatalf("weeks before it: %d and %d, and Explain's %d, want 4", len(people.GetEarlier()), len(rate.GetEarlier()), len(explained.GetBaselineWindows()))
			}
			for i, w := range explained.GetBaselineWindows() {
				got := people.GetEarlier()[i]
				if got.GetValue() != 42 || int64(got.GetValue()) != w.GetUserCount() || !proto.Equal(got.GetTimeRange(), w.GetTimeRange()) || got.HasExclusion() || w.HasExclusion() {
					t.Errorf("week %d before it: %v, want 42, as Explain says: %v", i+1, got, w)
				}
			}
			if !people.HasUsual() || people.GetUsual() || people.GetUsual() != explained.GetObserved().GetUsual() {
				t.Errorf("70 against four weeks of 42: usual %v, and Explain's %v, want neither", people.GetUsual(), explained.GetObserved().GetUsual())
			}
			if n := people.GetAnnotations(); len(n) != 1 || n[0].GetId() != campaign.GetId() {
				t.Errorf("notes near it: %v, want the campaign alone", n)
			}

			if rate.HasUsual() {
				t.Errorf("a bounce rate is called usual: %v", rate.GetUsual())
			}
			windows := []*commonv1.TimeRange{explained.GetTimeRange()}
			for _, w := range explained.GetBaselineWindows() {
				windows = append(windows, w.GetTimeRange())
			}
			asked := proto.CloneOf(bounceRate)
			asked.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
			for i, got := range append([]*annotationsv1.ComparedWindow{rate.GetAfter()}, rate.GetEarlier()...) {
				resp, err := insights.ExecuteQuery(ctx, x, project, insightsv1.QueryRequest_builder{
					Spec: asked, TimeRange: windows[i], Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
				}.Build(), now)
				if err != nil {
					t.Fatalf("query: %v", err)
				}
				want := 50.0
				if i == 0 {
					want = 20
				}
				if got.GetValue() != want || resp.GetSegmentation().GetTotal() != want {
					t.Errorf("bounce rate over %v: compared %v, queried %v, want %v", windows[i], got.GetValue(), resp.GetSegmentation().GetTotal(), want)
				}
			}
		})
	}

	// Where the time that a note is about is one bar of a chart, the comparison and Explain go by the range that the chart draws
	// there. Two days aren't one, and neither is the week after a note on a Sunday.
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	sessions := proto.CloneOf(bounceRate)
	sessions.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION) // as one number, which goes by the same range
	sessions.GetSession().SetMetric(insightsv1.SessionMetric_SESSION_METRIC_SESSIONS)
	for _, about := range []struct {
		name       string
		start, end time.Time              // no end for a moment, which is about the week after it
		bar        insightsv1.Granularity // unspecified where there is none
	}{
		{"a day", monday.AddDate(0, 0, 7), monday.AddDate(0, 0, 8), insightsv1.Granularity_GRANULARITY_DAY},
		{"two days", monday.AddDate(0, 0, 7), monday.AddDate(0, 0, 9), insightsv1.Granularity_GRANULARITY_UNSPECIFIED},
		{"the week after a Monday begins", monday, time.Time{}, insightsv1.Granularity_GRANULARITY_WEEK},
		{"the week after a Sunday begins", monday.AddDate(0, 0, -1), time.Time{}, insightsv1.Granularity_GRANULARITY_UNSPECIFIED},
	} {
		isBar := about.bar != insightsv1.Granularity_GRANULARITY_UNSPECIFIED
		fair, err := notes.Create(ctx, project, author, annotations.PersonNote{
			Text: "Fair", Start: about.start, End: about.end, Category: commonannotationsv1.Category_CATEGORY_OTHER,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, on := range []bool{true, false} {
			for name, chart := range map[string]*insightsv1.InsightQuerySpec{"visitors": visitors, "sessions": sessions} {
				t.Run(fmt.Sprintf("%s/rollup=%v/%s", about.name, on, name), func(t *testing.T) {
					x := insights.NewExecutor(ch.Conn, insights.WithRollup30m(on))
					service := findings.NewService(x, notes, nil)
					resp, err := service.Compare(ctx, project, "", annotationsv1.CompareRequest_builder{Id: proto.String(fair.GetId()), ChartQuery: chart}.Build(), now)
					if err != nil {
						t.Fatalf("compare: %v", err)
					}
					got := resp.GetComparison()
					if !got.HasUsual() || got.HasUsualLow() != isBar || got.HasUsualHigh() != isBar {
						t.Fatalf("usual %t, from %v to %v", got.GetUsual(), got.GetUsualLow(), got.GetUsualHigh())
					}
					if name == "visitors" {
						explained, err := service.Explain(ctx, project, "", findingsv1.ExplainRequest_builder{AnnotationId: proto.String(fair.GetId()), Spec: chart}.Build(), now)
						if err != nil {
							t.Fatalf("explain: %v", err)
						}
						if o := explained.GetObserved(); got.GetUsual() != o.GetUsual() || isBar && (int64(got.GetUsualLow()) != o.GetUsualLow() || int64(got.GetUsualHigh()) != o.GetUsualHigh()) {
							t.Errorf("usual %t, from %v to %v; Explain says %t, from %d to %d", got.GetUsual(), got.GetUsualLow(), got.GetUsualHigh(), o.GetUsual(), o.GetUsualLow(), o.GetUsualHigh())
						}
					}
					if !isBar {
						return
					}
					drawn := proto.CloneOf(chart)
					drawn.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
					drawn.SetIncludeUsualRange(true)
					bar := got.GetAfter().GetTimeRange()
					days := int(bar.GetTo().AsTime().Sub(about.start).Hours() / 24)
					answer, err := insights.ExecuteQuery(ctx, x, project, insightsv1.QueryRequest_builder{
						Spec: drawn, Granularity: about.bar.Enum(),
						TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(about.start.AddDate(0, 0, -6*days)), To: bar.GetTo()}.Build(),
					}.Build(), now)
					if err != nil {
						t.Fatalf("query: %v", err)
					}
					points := answer.GetTrends().GetUsualRange().GetPoints()
					last := points[max(len(points)-1, 0):]
					if len(last) == 0 || !last[0].GetTime().AsTime().Equal(about.start) || got.GetUsualLow() != last[0].GetLow() || got.GetUsualHigh() != last[0].GetHigh() {
						t.Errorf("usual from %v to %v, and the chart draws %v", got.GetUsualLow(), got.GetUsualHigh(), points)
					}
				})
			}
		}
	}
}

// The versions come from the reader's table, and their notes by the key that the notes pass writes them under, whose date
// is in the zone the project had then.
func TestExplainNamesTheStoredVersions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch, pg := testutil.SetupClickHouse(t), testutil.SetupPostgres(t).PgW
	project, org := xid.New().String(), xid.New().String()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pg.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec("insert into orgs (id, display_name) values ($1, 'org')", org)
	exec("insert into projects (id, org_id, display_name) values ($1, $2, 'project')", project, org)
	seen := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC) // 01:30 on the 15th in Kolkata
	version := func(kind, target, version string, seen time.Time) {
		t.Helper()
		exec(`insert into releases (id, project_id, kind, target, version, after_time, seen_time, last_seen_time)
			values ($1, $2, $3, $4, $5, $6, $7, $7)`, xid.New().String(), project, kind, target, version, seen.Add(-15*time.Minute), seen)
	}
	version("website", "example.com", "0123456789abcdef", seen)
	version("app", "android", "2.4.0-beta.3", seen.Add(8*time.Hour))
	notes := annotations.NewService(pg)
	note, _, err := notes.WritePugNote(ctx, annotations.PugNoteWrite{
		ProjectID: project, Origin: annotationsv1.Origin_ORIGIN_RELEASE, GroupKey: "website:example.com:2026-12-15", EndedAfter: seen,
		Span: annotations.Span{Start: seen.Add(-15 * time.Minute), End: seen}, Text: "New version of example.com, seen at 01:30.",
		Details: annotationsv1.ReleaseDetails_builder{Website: annotationsv1.WebsiteRelease_builder{
			Hostname: proto.String("example.com"), VersionCount: proto.Int64(1),
		}.Build()}.Build(),
		Emoji: string(rune(0x1F4E6)), Category: commonannotationsv1.Category_CATEGORY_RELEASE,
	})
	if err != nil {
		t.Fatal(err)
	}

	from := seen.Add(10 * time.Hour)
	testutil.InsertEvents(ctx, t, ch.Conn, stored(project, "sign_up", from, nil))
	want := []string{`android 2.4.0-beta.3 ""`, fmt.Sprintf("example.com %q", note)}
	for name, c := range map[string]struct {
		versions *releases.Service
		zone     string
		want     []string
	}{
		"on":                  {releases.NewService(ch.Conn, pg), "Asia/Kolkata", want},
		"on, in another zone": {releases.NewService(ch.Conn, pg), "UTC", want},
		"off":                 {nil, "Asia/Kolkata", nil},
	} {
		got, err := findings.NewService(insights.NewExecutor(ch.Conn, insights.WithRollup30m(true)), notes, c.versions).Explain(ctx, project, c.zone, findingsv1.ExplainRequest_builder{
			Spec: chart{}.spec(""), Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
			TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(from.Add(time.Hour))}.Build(),
		}.Build(), from.AddDate(0, 0, 2))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var named []string
		for _, r := range got.GetReleases() {
			what := r.GetHostname()
			if r.HasPlatform() {
				what = r.GetPlatform() + " " + r.GetVersion()
			}
			named = append(named, fmt.Sprintf("%s %q", what, r.GetAnnotationId()))
		}
		if !slices.Equal(named, c.want) {
			t.Errorf("with the versions %s: %q, want %q", name, named, c.want)
		}
	}
}
