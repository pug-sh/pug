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
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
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

// chart is a trends chart of sign_up's count, or with total its segmentation: one number for the
// whole window.
type chart struct {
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

func (c chart) explain(ctx context.Context, t *testing.T, x *insights.Executor, project string, series *findingsv1.Series, from, to, now time.Time) *findingsv1.Finding {
	t.Helper()
	notes := c.notes
	if notes == nil {
		notes = annotations.NewService(testutil.SetupPostgres(t).PgW)
	}
	got, err := findings.NewService(x, notes).Explain(ctx, project, c.tz, findingsv1.ExplainRequest_builder{
		Spec: c.spec(""), Series: series, Granularity: c.granularity.Enum(),
		TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build(),
	}.Build(), now)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	return got
}

// A finding's count is the bar it explains, and its windows are the bars of the weeks before,
// whatever the zone, the rollups, the settings and the filters. Every property's values make up
// the same count.
func TestIntegration_FindingEqualsItsChart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	const (
		hour = insightsv1.Granularity_GRANULARITY_HOUR
		day  = insightsv1.Granularity_GRANULARITY_DAY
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
		{name: "a day on the daily rollup", chart: whole("", day), from: local("", 14, 0), to: local("", 15, 0), weeks: true},
		{name: "a day without a rollup", chart: whole("Asia/Kolkata", day), from: local("Asia/Kolkata", 14, 0), to: local("Asia/Kolkata", 15, 0), weeks: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := insights.NewExecutor(ch.Conn, insights.WithRollup30m(tc.rollup))
			breakdown, seriesValue := "", ""
			var series *findingsv1.Series
			if tc.series != nil {
				breakdown, seriesValue = "$os", *tc.series
				series = findingsv1.Series_builder{Property: &breakdown, Value: tc.series}.Build()
			}
			bars := tc.chart.bars(ctx, t, x, "proj", breakdown, now)[seriesValue]
			got := tc.chart.explain(ctx, t, x, "proj", series, tc.from, tc.to, now)
			o := got.GetObserved()
			if want := bars[tc.from.Unix()]; o.GetEventCount() != want || want == 0 {
				t.Errorf("counted %d, its bar is %d", o.GetEventCount(), want)
			}
			if len(got.GetBaselineWindows()) != 4 {
				t.Fatalf("%d baseline windows", len(got.GetBaselineWindows()))
			}
			sum, kept := 0.0, 0.0
			for i, w := range got.GetBaselineWindows() {
				if want := bars[w.GetTimeRange().GetFrom().AsTime().Unix()]; tc.weeks && (w.GetEventCount() != want || want == 0) {
					t.Errorf("window %d counts %d, its bar is %d", i+1, w.GetEventCount(), want)
				}
				if w.HasExclusion() {
					t.Errorf("window %d is left out: %s", i+1, w.GetExclusion())
				}
				sum, kept = sum+float64(w.GetEventCount()), kept+1
			}
			if math.Abs(o.GetBaseline()-sum/kept) > 1e-9 {
				t.Errorf("baseline %v, want the windows' mean %v", o.GetBaseline(), sum/kept)
			}

			// What every property's rows add up to, with the events no value of the fixture accounts
			// for in other: all of it where nothing sits between the count and its rows.
			for _, d := range o.GetDimensions() {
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
			if len(o.GetDimensions()) < 3 {
				t.Errorf("%d dimensions: %v", len(o.GetDimensions()), o.GetDimensions())
			}
		})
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
