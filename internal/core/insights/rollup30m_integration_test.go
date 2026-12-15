package insights_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// parityZone is one reporting timezone and the local days its window covers.
type parityZone struct {
	name     string
	tz       string
	loc      *time.Location
	from, to time.Time // local midnights
}

func (z parityZone) project() string { return "proj_30m_" + z.name }

// seedParity writes events a minute either side of each local midnight, of a
// local hour and of a local half hour, plus one just outside each end of the
// window. Users, countries, cookieless and bot vary across them, so a wrong
// boundary, a missed key column or a zone bucketed wrongly changes a number.
func seedParity(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, z parityZone) {
	t.Helper()
	users := []string{"u0", "u1", "u2", "cookieless-c0", "u3"}
	countries := []string{"US", "DE", "IN"}
	var events []testutil.Event
	i := 0
	add := func(at time.Time) {
		auto := map[string]string{"$country": countries[i%len(countries)]}
		if i%7 == 3 {
			auto["$bot"] = "true"
		}
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: z.project(), DistinctID: users[i%len(users)],
			Kind: "page_view", SessionID: uuid.NewString(), Auto: auto, OccurTime: at,
		})
		i++
	}
	for d := z.from; !d.After(z.to); d = d.AddDate(0, 0, 1) {
		for _, at := range []time.Time{d, d.Add(13 * time.Hour), d.Add(13*time.Hour + 30*time.Minute)} {
			add(at.Add(-time.Minute))
			add(at.Add(time.Minute))
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
}

func parityReq(z parityZone, spec *insightsv1.InsightQuerySpec, g insightsv1.Granularity, to time.Time) *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: spec,
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(z.from), To: timestamppb.New(to),
		}.Build(),
		Granularity: g.Enum(),
		Timezone:    proto.String(z.tz),
	}.Build()
}

func parityTrendsSpec(agg insightsv1.AggregationType, breakdown string, cookieless, bots bool) *insightsv1.InsightQuerySpec {
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event:       commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			Aggregation: agg.Enum(),
		}.Build()},
		IncludeCookieless: proto.Bool(cookieless),
		IncludeBots:       proto.Bool(bots),
	}.Build()
	if breakdown != "" {
		spec.SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String(breakdown)}.Build()})
	}
	return spec
}

// flattenTrendsAt keys every point by kind, breakdown and instant. A series
// holds two points at an instant when its kind is named twice; they are keyed
// in the order of their values, the second and later with "#" and their rank,
// so that one point and two differ, whatever order a path gives them in.
func flattenTrendsAt(series []*insightsv1.TrendSeries) map[string]float64 {
	values := map[string][]float64{}
	for _, s := range series {
		bd := fmt.Sprint(s.GetBreakdown())
		for _, p := range s.GetPoints() {
			k := s.GetEventKind() + "|" + bd + "|" + p.GetTime().AsTime().UTC().Format(time.RFC3339)
			values[k] = append(values[k], p.GetValue())
		}
	}
	out := make(map[string]float64, len(values))
	for k, vs := range values {
		slices.Sort(vs)
		for i, v := range vs {
			if i > 0 {
				out[k+"#"+strconv.Itoa(i)] = v
				continue
			}
			out[k] = v
		}
	}
	return out
}

// TestFlattenTrendsAtCountsPoints checks that the parity tests' flatten tells
// two points at one instant from one, as a kind named twice gives.
func TestFlattenTrendsAtCountsPoints(t *testing.T) {
	at := timestamppb.New(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	series := func(values ...float64) []*insightsv1.TrendSeries {
		s := insightsv1.TrendSeries_builder{EventKind: proto.String("play")}.Build()
		for _, v := range values {
			s.SetPoints(append(s.GetPoints(), insightsv1.DataPoint_builder{Time: at, Value: proto.Float64(v)}.Build()))
		}
		return []*insightsv1.TrendSeries{s}
	}
	if one, two := flattenTrendsAt(series(0)), flattenTrendsAt(series(0, 0)); reflect.DeepEqual(one, two) {
		t.Errorf("one point and two flatten alike: %v", one)
	}
	if a, b := flattenTrendsAt(series(1, 2)), flattenTrendsAt(series(2, 1)); !reflect.DeepEqual(a, b) {
		t.Errorf("two points flatten by their order: %v and %v", a, b)
	}
}

// parityZones are the reporting zones the 30-minute rollups' parity tests run
// in, each over nine local days: whole, half-hour and DST-shifting offsets, and
// the two names of UTC.
func parityZones(t *testing.T) []parityZone {
	t.Helper()
	zone := func(name, tz string, y int, m time.Month, d, days int) parityZone {
		loc, err := time.LoadLocation(tz)
		if tz == "" {
			loc, err = time.UTC, nil
		}
		if err != nil {
			t.Fatal(err)
		}
		from := time.Date(y, m, d, 0, 0, 0, 0, loc)
		return parityZone{name: name, tz: tz, loc: loc, from: from, to: from.AddDate(0, 0, days)}
	}
	return []parityZone{
		zone("kolkata", "Asia/Kolkata", 2026, 11, 26, 9),
		zone("helsinki", "Europe/Helsinki", 2026, 11, 26, 9),
		zone("ny_spring", "America/New_York", 2026, 3, 4, 9),
		zone("ny_fall", "America/New_York", 2026, 10, 28, 9),
		// Lord Howe moves between +11 and +10:30 on 2026-04-05.
		zone("lord_howe", "Australia/Lord_Howe", 2026, 4, 1, 9),
		zone("etc_utc", "Etc/UTC", 2026, 11, 26, 9),
		zone("empty", "", 2026, 11, 26, 9),
	}
}

// TestIntegration_Rollup30mMatchesRaw runs every query shape the 30-minute
// rollup serves against raw events, on a server whose zone isn't UTC, in zones
// with whole, half-hour and DST-shifting offsets. Each case first checks that
// the rollup served it, so a fall to raw can't pass unnoticed.
func TestIntegration_Rollup30mMatchesRaw(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	// Migration 019 built the 30-minute rollup over the harness's empty events
	// table, so every event seeded below reaches it.
	ch := testutil.SetupClickHouseIST(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
	now := time.Now()
	zones := parityZones(t)

	total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	unique := insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	perUser := insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG
	for _, z := range zones {
		seedParity(ctx, t, ch, z)
		t.Run(z.name, func(t *testing.T) {
			trendCases := []struct {
				name string
				spec *insightsv1.InsightQuerySpec
				gran insightsv1.Granularity
			}{
				{"day", parityTrendsSpec(total, "", false, false), insightsv1.Granularity_GRANULARITY_DAY},
				{"hour", parityTrendsSpec(total, "", false, false), insightsv1.Granularity_GRANULARITY_HOUR},
				{"week", parityTrendsSpec(total, "", false, false), insightsv1.Granularity_GRANULARITY_WEEK},
				{"month", parityTrendsSpec(total, "", false, false), insightsv1.Granularity_GRANULARITY_MONTH},
				{"day unique", parityTrendsSpec(unique, "", false, false), insightsv1.Granularity_GRANULARITY_DAY},
				{"day per user", parityTrendsSpec(perUser, "", false, false), insightsv1.Granularity_GRANULARITY_DAY},
				{"day by country", parityTrendsSpec(total, "$country", false, false), insightsv1.Granularity_GRANULARITY_DAY},
				{"hour unique by country", parityTrendsSpec(unique, "$country", false, false), insightsv1.Granularity_GRANULARITY_HOUR},
				{"day unique with cookieless", parityTrendsSpec(unique, "", true, false), insightsv1.Granularity_GRANULARITY_DAY},
				{"day with bots", parityTrendsSpec(total, "", false, true), insightsv1.Granularity_GRANULARITY_DAY},
			}
			for _, c := range trendCases {
				t.Run(c.name, func(t *testing.T) {
					req := parityReq(z, c.spec, c.gran, z.to)
					assertRollupServed(t, req, now)
					resp, err := insights.ExecuteQuery(ctx, executor, z.project(), req, now)
					if err != nil {
						t.Fatalf("ExecuteQuery: %v", err)
					}
					rawQ, err := insights.BuildTrendsQuery(req, z.project())
					if err != nil {
						t.Fatalf("BuildTrendsQuery: %v", err)
					}
					rawRows, err := executor.QueryTrends(ctx, z.project(), rawQ)
					if err != nil {
						t.Fatalf("QueryTrends: %v", err)
					}
					rawSeries, err := insights.GroupSeries(ctx, rawRows, rawQ.Properties(), rawQ.BreakdownLimit())
					if err != nil {
						t.Fatalf("GroupSeries: %v", err)
					}
					got, want := flattenTrendsAt(resp.GetTrends().GetSeries()), flattenTrendsAt(rawSeries)
					if len(want) == 0 {
						t.Fatal("raw returned nothing: the seed misses the window")
					}
					if !reflect.DeepEqual(got, want) {
						t.Errorf("rollup and raw differ:\nrollup %v\n   raw %v", got, want)
					}
				})
			}

			for _, agg := range []insightsv1.AggregationType{total, unique} {
				t.Run("segmentation "+agg.String(), func(t *testing.T) {
					spec := parityTrendsSpec(agg, "", false, false)
					spec.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
					req := parityReq(z, spec, insightsv1.Granularity_GRANULARITY_DAY, z.to)
					assertRollupServed(t, req, now)
					resp, err := insights.ExecuteQuery(ctx, executor, z.project(), req, now)
					if err != nil {
						t.Fatalf("ExecuteQuery: %v", err)
					}
					rawQ, err := insights.BuildSegmentationQuery(req, z.project())
					if err != nil {
						t.Fatalf("BuildSegmentationQuery: %v", err)
					}
					want, err := executor.QueryScalar(ctx, z.project(), rawQ)
					if err != nil {
						t.Fatalf("QueryScalar: %v", err)
					}
					if got := resp.GetSegmentation().GetTotal(); got != want || want == 0 {
						t.Errorf("rollup %v, raw %v", got, want)
					}
				})
			}

			for _, dim := range []insightsv1.TopKQuery_Dimension{insightsv1.TopKQuery_DIMENSION_PROPERTY, insightsv1.TopKQuery_DIMENSION_EVENT_KIND} {
				t.Run("top k "+dim.String(), func(t *testing.T) {
					tk := insightsv1.TopKQuery_builder{Dimension: dim.Enum(), Metric: total.Enum(), Limit: proto.Int32(2)}.Build()
					if dim == insightsv1.TopKQuery_DIMENSION_PROPERTY {
						tk.SetProperty("$country")
					}
					req := parityReq(z, insightsv1.InsightQuerySpec_builder{
						InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
						TopK:        tk,
					}.Build(), insightsv1.Granularity_GRANULARITY_DAY, z.to)
					assertRollupServed(t, req, now)
					resp, err := insights.ExecuteQuery(ctx, executor, z.project(), req, now)
					if err != nil {
						t.Fatalf("ExecuteQuery: %v", err)
					}
					rawQ, err := insights.BuildTopKQuery(req, z.project())
					if err != nil {
						t.Fatalf("BuildTopKQuery: %v", err)
					}
					want, err := executor.QueryTopK(ctx, z.project(), rawQ)
					if err != nil {
						t.Fatalf("QueryTopK: %v", err)
					}
					var got []insights.TopKRow
					for _, r := range resp.GetTopK().GetRows() {
						got = append(got, insights.TopKRow{DimensionValue: r.GetDimensionValue(), IsOthers: r.GetIsOthers(), Value: r.GetValue()})
					}
					if len(want) == 0 || !reflect.DeepEqual(got, want) {
						t.Errorf("rollup %+v, raw %+v", got, want)
					}
				})
			}
		})
	}

	// A closed preset ends at 23:59:59.999 local. ExecuteQuery moves it to midnight
	// on both paths, so the window's last bucket counts on both. The case
	// seeds its own project: the parity cases above ran this window's queries for
	// theirs, and a query repeated within analyticsCacheTTL is answered from
	// ClickHouse's query cache, which an insert doesn't invalidate.
	t.Run("inclusive end", func(t *testing.T) {
		z := zones[0]
		z.name = "inclusive"
		// The request ends on the window's last millisecond, as a picker's
		// inclusive end does.
		end := z.to.Add(-time.Millisecond)
		// The window's last millisecond holds an event, and so does the minute
		// before it. They go in one insert, so in one part. ClickHouse prunes
		// parts by a whole-second bound on to as if it were a second earlier, so
		// a part whose rows all sat in the last second would make the raw
		// reference test how to is bound rather than where the inclusive end
		// falls.
		var events []testutil.Event
		for i, at := range []time.Time{z.from, z.from.Add(36 * time.Hour), z.to.Add(-time.Minute), end, z.to} {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: z.project(), DistinctID: "u" + strconv.Itoa(i), Kind: "page_view",
				SessionID: uuid.NewString(), OccurTime: at,
			})
		}
		testutil.InsertEvents(ctx, t, ch.Conn, events...)
		// Every event but the one at z.to, the first instant past the window.
		const inWindow = 4
		req := parityReq(z, parityTrendsSpec(total, "", false, false), insightsv1.Granularity_GRANULARITY_DAY, end)
		resp, err := insights.ExecuteQuery(ctx, executor, z.project(), req, now)
		if err != nil {
			t.Fatalf("ExecuteQuery: %v", err)
		}
		closed := parityReq(z, parityTrendsSpec(total, "", false, false), insightsv1.Granularity_GRANULARITY_DAY, z.to)
		assertRollupServed(t, closed, now)
		rawQ, err := insights.BuildTrendsQuery(closed, z.project())
		if err != nil {
			t.Fatalf("BuildTrendsQuery: %v", err)
		}
		rawRows, err := executor.QueryTrends(ctx, z.project(), rawQ)
		if err != nil {
			t.Fatalf("QueryTrends: %v", err)
		}
		rawSeries, err := insights.GroupSeries(ctx, rawRows, rawQ.Properties(), rawQ.BreakdownLimit())
		if err != nil {
			t.Fatalf("GroupSeries: %v", err)
		}
		got, want := flattenTrendsAt(resp.GetTrends().GetSeries()), flattenTrendsAt(rawSeries)
		sum := func(points map[string]float64) (n float64) {
			for _, v := range points {
				n += v
			}
			return n
		}
		if sum(got) != inWindow || sum(want) != inWindow {
			t.Errorf("rollup counts %v and raw %v, want %d each", sum(got), sum(want), inWindow)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("rollup and raw differ:\nrollup %v\n   raw %v", got, want)
		}
		// A row only the rollup holds shows which path served the inclusive end.
		if err := ch.Conn.Exec(ctx,
			`INSERT INTO dashboard_event_rollup_30m (project_id, bucket, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state)
			 SELECT ?, ?, 'rollup_only', '$__total__', '', 0, 0, 1, uniqState('m')`, z.project(), z.from); err != nil {
			t.Fatalf("insert marker: %v", err)
		}
		marker := insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("rollup_only")}.Build(),
			}.Build()},
		}.Build()
		mresp, err := insights.ExecuteQuery(ctx, executor, z.project(),
			parityReq(z, marker, insightsv1.Granularity_GRANULARITY_DAY, end), now)
		if err != nil {
			t.Fatalf("ExecuteQuery (marker): %v", err)
		}
		if mresp.GetSegmentation().GetTotal() != 1 {
			t.Errorf("a window ending 23:59:59.999 went raw; want it read from the 30-minute rollup")
		}
		lastDay := "page_view|map[]|" + time.Date(z.to.Year(), z.to.Month(), z.to.Day()-1, 0, 0, 0, 0, z.loc).UTC().Format(time.RFC3339)
		// The minute before the end and its last millisecond.
		if got[lastDay] != 2 || want[lastDay] != 2 {
			t.Errorf("last day: rollup %v, raw %v, want 2 each", got[lastDay], want[lastDay])
		}
	})

	// A live window: to is now, off the grid, and rounded up to the next bucket.
	t.Run("live window", func(t *testing.T) {
		loc, err := time.LoadLocation("Asia/Kolkata")
		if err != nil {
			t.Fatal(err)
		}
		local := now.In(loc)
		z := parityZone{name: "live", tz: "Asia/Kolkata", loc: loc,
			from: time.Date(local.Year(), local.Month(), local.Day()-2, 0, 0, 0, 0, loc), to: now.Add(-300 * time.Millisecond)}
		var events []testutil.Event
		for i, ago := range []time.Duration{time.Minute, 29 * time.Minute, 31 * time.Minute, 5 * time.Hour, 30 * time.Hour} {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: z.project(), DistinctID: "u" + strconv.Itoa(i), Kind: "page_view",
				SessionID: uuid.NewString(), OccurTime: now.Add(-ago),
			})
		}
		testutil.InsertEvents(ctx, t, ch.Conn, events...)
		// The browser's clock: behind the server's now by the request's flight time.
		req := parityReq(z, parityTrendsSpec(total, "", false, false), insightsv1.Granularity_GRANULARITY_HOUR, z.to)
		assertRollupServed(t, req, now)
		resp, err := insights.ExecuteQuery(ctx, executor, z.project(), req, now)
		if err != nil {
			t.Fatalf("ExecuteQuery: %v", err)
		}
		rawQ, err := insights.BuildTrendsQuery(req, z.project())
		if err != nil {
			t.Fatalf("BuildTrendsQuery: %v", err)
		}
		rawRows, err := executor.QueryTrends(ctx, z.project(), rawQ)
		if err != nil {
			t.Fatalf("QueryTrends: %v", err)
		}
		rawSeries, err := insights.GroupSeries(ctx, rawRows, rawQ.Properties(), rawQ.BreakdownLimit())
		if err != nil {
			t.Fatalf("GroupSeries: %v", err)
		}
		if got, want := flattenTrendsAt(resp.GetTrends().GetSeries()), flattenTrendsAt(rawSeries); len(want) == 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("rollup and raw differ:\nrollup %v\n   raw %v", got, want)
		}
	})
}

// TestIntegration_Rollup30mEdgesMatchRaw checks windows off the 30-minute grid,
// whose partial buckets come from events: the app's previous-period comparison
// (from anywhere, to on the grid), a past to off the grid, and both. Events sit
// on each side of each edge, of the window's ends and of the buckets next to
// them, so an edge counted twice, dropped or bucketed in the wrong hour changes
// a number.
func TestIntegration_Rollup30mEdgesMatchRaw(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouseIST(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
	now := time.Now()
	const tz = "Asia/Kolkata"

	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	type window struct {
		name     string
		from, to time.Time
		gran     insightsv1.Granularity
	}
	windows := []window{
		// Last 24 hours compared with the 24 hours before: a live to shifted back.
		{"previous period", at("2026-11-27T11:13:27.300Z"), at("2026-11-28T11:00:00Z"), insightsv1.Granularity_GRANULARITY_HOUR},
		{"past to off the grid", at("2026-11-26T18:30:00Z"), at("2026-11-29T09:47:12.500Z"), insightsv1.Granularity_GRANULARITY_DAY},
		{"both ends off the grid", at("2026-11-26T20:05:00Z"), at("2026-11-28T04:44:59.999Z"), insightsv1.Granularity_GRANULARITY_HOUR},
	}
	req := func(w window, spec *insightsv1.InsightQuerySpec) *insightsv1.QueryRequest {
		return insightsv1.QueryRequest_builder{
			Spec:        spec,
			TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(w.from), To: timestamppb.New(w.to)}.Build(),
			Granularity: w.gran.Enum(),
			Timezone:    proto.String(tz),
		}.Build()
	}
	trendsMatch := func(t *testing.T, project string, r *insightsv1.QueryRequest) {
		t.Helper()
		assertRollupServed(t, r, now)
		resp, err := insights.ExecuteQuery(ctx, executor, project, r, now)
		if err != nil {
			t.Fatalf("ExecuteQuery: %v", err)
		}
		rawQ, err := insights.BuildTrendsQuery(r, project)
		if err != nil {
			t.Fatalf("BuildTrendsQuery: %v", err)
		}
		rawRows, err := executor.QueryTrends(ctx, project, rawQ)
		if err != nil {
			t.Fatalf("QueryTrends: %v", err)
		}
		rawSeries, err := insights.GroupSeries(ctx, rawRows, rawQ.Properties(), rawQ.BreakdownLimit())
		if err != nil {
			t.Fatalf("GroupSeries: %v", err)
		}
		got, want := flattenTrendsAt(resp.GetTrends().GetSeries()), flattenTrendsAt(rawSeries)
		if len(want) == 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("rollup and raw differ:\nrollup %v\n   raw %v", got, want)
		}
	}
	topKMatch := func(t *testing.T, project string, r *insightsv1.QueryRequest) {
		t.Helper()
		assertRollupServed(t, r, now)
		resp, err := insights.ExecuteQuery(ctx, executor, project, r, now)
		if err != nil {
			t.Fatalf("ExecuteQuery: %v", err)
		}
		rawQ, err := insights.BuildTopKQuery(r, project)
		if err != nil {
			t.Fatalf("BuildTopKQuery: %v", err)
		}
		want, err := executor.QueryTopK(ctx, project, rawQ)
		if err != nil {
			t.Fatalf("QueryTopK: %v", err)
		}
		var got []insights.TopKRow
		for _, row := range resp.GetTopK().GetRows() {
			got = append(got, insights.TopKRow{DimensionValue: row.GetDimensionValue(), IsOthers: row.GetIsOthers(), Value: row.GetValue()})
		}
		if len(want) == 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("rollup %+v, raw %+v", got, want)
		}
	}
	topKSpec := func(dim insightsv1.TopKQuery_Dimension, metric insightsv1.AggregationType, limit int32, omitOthers bool) *insightsv1.InsightQuerySpec {
		tk := insightsv1.TopKQuery_builder{Dimension: dim.Enum(), Metric: metric.Enum(), Limit: proto.Int32(limit), OmitOthers: proto.Bool(omitOthers)}.Build()
		if dim == insightsv1.TopKQuery_DIMENSION_PROPERTY {
			tk.SetProperty("$country")
		}
		return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(), TopK: tk}.Build()
	}
	total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	unique := insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	perUser := insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG
	twoEvents := func(breakdown string) *insightsv1.InsightQuerySpec {
		spec := parityTrendsSpec(total, breakdown, false, false)
		spec.SetEvents(append(spec.GetEvents(), insightsv1.EventQuery_builder{
			Event:       commonv1.EventFilter_builder{Kind: proto.String("click")}.Build(),
			Aggregation: unique.Enum(),
		}.Build()))
		return spec
	}

	users := []string{"u0", "u1", "cookieless-c0", "u2", "u3", "u4"}
	countries := []string{"US", "DE", "IN", "FR"}
	for wi, w := range windows {
		project := "proj_30m_edges_" + strconv.Itoa(wi)
		var events []testutil.Event
		i := 0
		add := func(ts time.Time, kind string) {
			auto := map[string]string{"$country": countries[i%len(countries)]}
			if i%5 == 4 {
				auto["$bot"] = "true"
			}
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: project, DistinctID: users[i%len(users)],
				Kind: kind, SessionID: uuid.NewString(), Auto: auto, OccurTime: ts,
			})
			i++
		}
		const grain = 30 * time.Minute
		head := w.from.Truncate(grain).Add(grain)
		tail := w.to.Truncate(grain)
		for _, edge := range []time.Time{w.from, head, tail, w.to} {
			for _, d := range []time.Duration{-time.Minute, -time.Millisecond, 0, time.Millisecond, time.Minute} {
				// Both kinds, so a query of either reads every instant.
				add(edge.Add(d), "page_view")
				add(edge.Add(d), "click")
			}
		}
		for ts := head; ts.Before(tail); ts = ts.Add(97 * time.Minute) {
			add(ts.Add(11*time.Minute), "page_view")
		}
		testutil.InsertEvents(ctx, t, ch.Conn, events...)

		t.Run(w.name, func(t *testing.T) {
			for _, c := range []struct {
				name string
				spec *insightsv1.InsightQuerySpec
			}{
				{"total", parityTrendsSpec(total, "", false, false)},
				{"unique", parityTrendsSpec(unique, "", false, false)},
				{"per user", parityTrendsSpec(perUser, "", false, false)},
				{"unique by country", parityTrendsSpec(unique, "$country", false, false)},
				{"total with cookieless and bots", parityTrendsSpec(total, "$country", true, true)},
				{"two events", twoEvents("")},
				{"two events by country", twoEvents("$country")},
			} {
				t.Run("trends "+c.name, func(t *testing.T) { trendsMatch(t, project, req(w, c.spec)) })
			}

			for _, agg := range []insightsv1.AggregationType{total, unique} {
				t.Run("segmentation "+agg.String(), func(t *testing.T) {
					spec := parityTrendsSpec(agg, "", false, false)
					spec.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
					r := req(w, spec)
					assertRollupServed(t, r, now)
					resp, err := insights.ExecuteQuery(ctx, executor, project, r, now)
					if err != nil {
						t.Fatalf("ExecuteQuery: %v", err)
					}
					rawQ, err := insights.BuildSegmentationQuery(r, project)
					if err != nil {
						t.Fatalf("BuildSegmentationQuery: %v", err)
					}
					want, err := executor.QueryScalar(ctx, project, rawQ)
					if err != nil {
						t.Fatalf("QueryScalar: %v", err)
					}
					if got := resp.GetSegmentation().GetTotal(); got != want || want == 0 {
						t.Errorf("rollup %v, raw %v", got, want)
					}
				})
			}

			for _, dim := range []insightsv1.TopKQuery_Dimension{insightsv1.TopKQuery_DIMENSION_PROPERTY, insightsv1.TopKQuery_DIMENSION_EVENT_KIND} {
				for _, metric := range []insightsv1.AggregationType{total, unique} {
					for _, omit := range []bool{false, true} {
						name := "top k " + dim.String() + " " + metric.String()
						if omit {
							name += " omit others"
						}
						t.Run(name, func(t *testing.T) { topKMatch(t, project, req(w, topKSpec(dim, metric, 2, omit))) })
					}
				}
			}
		})
	}

	// An edge alone decides which value makes the top 1: the body has more of
	// US, the head edge more of DE. Dropping the edge, or reading it outside
	// the CTE that ranks the values, would rank US first.
	t.Run("edge decides top n", func(t *testing.T) {
		const project = "proj_30m_edges_rank"
		w := window{"rank", at("2026-11-27T11:13:27.300Z"), at("2026-11-28T11:00:00Z"), insightsv1.Granularity_GRANULARITY_HOUR}
		var events []testutil.Event
		add := func(ts time.Time, user, country string) {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: project, DistinctID: user, Kind: "page_view",
				SessionID: uuid.NewString(), Auto: map[string]string{"$country": country}, OccurTime: ts,
			})
		}
		body := at("2026-11-27T15:10:00Z")
		add(body, "b0", "US")
		add(body.Add(time.Minute), "b1", "US")
		add(body.Add(2*time.Minute), "b2", "DE")
		for i, d := range []time.Duration{time.Second, 2 * time.Second, 3 * time.Second} {
			add(w.from.Add(d), "h"+strconv.Itoa(i), "DE")
		}
		testutil.InsertEvents(ctx, t, ch.Conn, events...)

		for _, metric := range []insightsv1.AggregationType{total, unique} {
			t.Run("top k "+metric.String(), func(t *testing.T) {
				topKMatch(t, project, req(w, topKSpec(insightsv1.TopKQuery_DIMENSION_PROPERTY, metric, 1, true)))
			})
		}
		t.Run("trends top 1", func(t *testing.T) {
			spec := parityTrendsSpec(unique, "$country", false, false)
			spec.SetBreakdownLimit(1)
			trendsMatch(t, project, req(w, spec))
		})
	})
}

// assertRollupServed fails unless the 30-minute rollup serves req.
func assertRollupServed(t *testing.T, req *insightsv1.QueryRequest, now time.Time) {
	t.Helper()
	if !insights.Rollup30mServes(req, now) {
		t.Fatal("the 30-minute rollup does not serve this request; it would compare raw with raw")
	}
}
