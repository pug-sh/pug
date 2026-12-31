package insights_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// countReads asks a project every question that an event rollup's counts answer, over April 1 to 7: the charts,
// from the 30-minute rollup or the daily one, the counts of a finding about April 7, and the filter picker's.
// It returns the answers as text, by the question's name.
func countReads(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, project string, rollup30m bool) map[string]string {
	t.Helper()
	executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(rollup30m))
	from, to, now := utc(4, 1, 0, 0), utc(4, 8, 0, 0), utc(4, 10, 0, 0)

	trend := func(agg insightsv1.AggregationType, breakdown string) *insightsv1.QueryRequest {
		req := over(countsReq("", false, breakdown), from, to)
		req.GetSpec().GetEvents()[0].SetAggregation(agg)
		return req
	}
	segmentation := trend(aggTotal, "")
	segmentation.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
	ranking := func(spec *insightsv1.InsightQuerySpec) *insightsv1.QueryRequest {
		req := trend(aggTotal, "")
		req.SetSpec(spec)
		return req
	}
	pageViews := commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()
	charts := map[string]*insightsv1.QueryRequest{
		"trend":                        trend(aggTotal, ""),
		"trend of events per person":   trend(insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG, ""),
		"trend by country":             trend(aggTotal, "$country"),
		"trend of visitors by country": trend(aggUnique, "$country"),
		"segmentation":                 segmentation,
		"top countries": ranking(insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
			TopK: insightsv1.TopKQuery_builder{
				Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(), Property: proto.String("$country"), Limit: proto.Int32(1),
			}.Build(),
		}.Build()),
		"top events, no others": ranking(insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
			TopK: insightsv1.TopKQuery_builder{
				Dimension: insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(), OmitOthers: proto.Bool(true),
			}.Build(),
		}.Build()),
		"map": ranking(insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_MAP.Enum(),
			Map:         insightsv1.MapQuery_builder{Scope: pageViews}.Build(),
		}.Build()),
	}
	if rollup30m {
		// These read no daily rollup. The trend starts within a half hour, whose events come from events.
		charts["trend from 10:10 by country"] = over(countsReq("", false, "$country"), utc(4, 1, 10, 10), to)
		charts["weekday and hour"] = weekdayHourReq("page_view", "UTC", aggTotal, from, to)
		charts["usual range"] = usualRangeReq(parityTrendsSpec(aggTotal, "", false, false), "UTC", utc(4, 7, 0, 0), to)
	}

	answers := map[string]string{}
	add := func(name string, answer any, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s of %s: %v", name, project, err)
		}
		answers[name] = fmt.Sprint(answer)
	}
	for name, req := range charts {
		resp, err := insights.ExecuteQuery(ctx, executor, project, req, now)
		add(name, resp, err)
	}

	selected := insights.TimeWindow{From: utc(4, 7, 0, 0), To: to}
	windows := []insights.TimeWindow{selected}
	for week := 1; week <= 4; week++ {
		windows = append(windows, insights.TimeWindow{From: selected.From.AddDate(0, 0, -7*week), To: selected.To.AddDate(0, 0, -7*week)})
	}
	req := countsReq("", false, "")
	counts, err := executor.CountWindows(ctx, project, req, nil, windows, now)
	add("windows", counts, err)
	counts, err = executor.CountWindows(ctx, project, req, &insights.SeriesValue{Property: "$country", Value: "DE"}, windows, now)
	add("windows of a country", counts, err)
	total, dims, err := executor.CountDimensions(ctx, project, req, nil, selected, windows[1:], nil, 5, 4, flat, now)
	add("dimensions", fmt.Sprintf("%+v of %+v", dims, total), err)

	days, err := executor.DailyCounts(ctx, project, "page_view", insights.TimeWindow{From: from, To: to})
	add("days", days, err)
	sql, args, err := insights.BuildPromotedAutoPropertyKeysQuery(project, "page_view")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := executor.QueryAggregateKeys(ctx, project, sql, args)
	add("filter picker", keys, err)
	return answers
}

// A rollup's counts are what its view counted plus their corrections, in every read.
func TestIntegration_RollupCorrections(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	exec := func(query string) {
		t.Helper()
		if err := ch.Conn.Exec(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	// onBoth runs query, about a table and its time column, for both rollups.
	onBoth := func(query string) {
		t.Helper()
		exec(fmt.Sprintf(query, "dashboard_event_rollup_30m", "bucket"))
		exec(fmt.Sprintf(query, "dashboard_event_rollup_daily", "day"))
	}
	// same fails unless project's answers are those of like, or, with only, the ones of these names.
	same := func(when, project, like string, only ...string) {
		t.Helper()
		exec("SYSTEM DROP QUERY CACHE") // or it answers as before the last insert
		for _, rollup30m := range []bool{false, true} {
			got, want := countReads(ctx, t, ch, project, rollup30m), countReads(ctx, t, ch, like, rollup30m)
			names := only
			if len(names) == 0 {
				names = slices.Sorted(maps.Keys(want))
			}
			for _, name := range names {
				if got[name] != want[name] {
					t.Errorf("%s, %s, 30-minute rollup %t:\n got %s\nwant %s", when, name, rollup30m, got[name], want[name])
				}
			}
		}
	}

	seedVisits(ctx, t, ch, "once")
	seedVisits(ctx, t, ch, "twice")
	// A tenth of twice's events had come before, every third of those from a country that nobody else is in.
	exec(`INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, country, bot, insert_time)
		SELECT event_id, project_id, distinct_id, kind, session_id, occur_time,
			if(cityHash64(session_id, occur_time, 1) % 3 = 0, 'FR', country), bot, insert_time - INTERVAL 1 DAY
		FROM events WHERE project_id = 'twice' AND cityHash64(session_id, occur_time) % 10 = 0`)
	mergeEvents(ctx, t, ch)
	for _, rollup30m := range []bool{false, true} {
		once := countReads(ctx, t, ch, "once", rollup30m)
		for name, got := range countReads(ctx, t, ch, "twice", rollup30m) {
			if got == once[name] {
				t.Fatalf("%s, 30-minute rollup %t: a copy counts nowhere, so it reads no rollup", name, rollup30m)
			}
		}
	}

	onBoth("SYSTEM STOP MERGES %[1]s")
	onBoth(`INSERT INTO %[1]s (project_id, %[2]s, kind, dim_name, dim_value, cookieless, bot, correction)
		SELECT 'twice', %[2]s, kind, dim_name, dim_value, cookieless, bot,
			sumIf(toInt64(cnt), project_id = 'once') - sumIf(toInt64(cnt), project_id = 'twice') AS off
		FROM %[1]s
		WHERE project_id IN ('once', 'twice')
		GROUP BY %[2]s, kind, dim_name, dim_value, cookieless, bot
		HAVING off != 0`)
	same("in parts of their own", "twice", "once")

	// Corrections can outlive the rows that they are about, such as when those are deleted meanwhile.
	onBoth(`INSERT INTO %[1]s (project_id, %[2]s, kind, dim_name, dim_value, cookieless, bot, correction)
		SELECT DISTINCT 'deleted', %[2]s, kind, dim_name, dim_value, cookieless, bot, -3
		FROM %[1]s
		WHERE project_id = 'once'`)
	same("without rows", "deleted", "no events")

	// The same, but only before the day that the finding is about, and then only on that day.
	for _, c := range []struct{ when, project, has, hasnt string }{
		{"without rows in the earlier weeks", "one day", "=", "<"},
		{"without rows on the day itself", "earlier weeks", "<", "="},
	} {
		for _, project := range []string{c.project, c.project + " left"} {
			onBoth(`INSERT INTO %[1]s (project_id, %[2]s, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state)
				SELECT '` + project + `', %[2]s, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state
				FROM %[1]s
				WHERE project_id = 'once' AND toDate(%[2]s) ` + c.has + ` '2026-04-07'`)
		}
		onBoth(`INSERT INTO %[1]s (project_id, %[2]s, kind, dim_name, dim_value, cookieless, bot, correction)
			SELECT DISTINCT '` + c.project + ` left', %[2]s, kind, dim_name, dim_value, cookieless, bot, -3
			FROM %[1]s
			WHERE project_id = 'once' AND toDate(%[2]s) ` + c.hasnt + ` '2026-04-07'`)
		same(c.when, c.project+" left", c.project, "windows", "windows of a country", "dimensions")
	}

	onBoth("SYSTEM START MERGES %[1]s")
	onBoth("OPTIMIZE TABLE %[1]s FINAL")
	same("merged into the rows", "twice", "once")
}
