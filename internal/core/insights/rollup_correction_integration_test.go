package insights_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// countReads asks a project every question that an event rollup answers, over April 1 to 7: the charts, from the
// 30-minute rollup or the daily one, the counts of a finding about April 7, and the filter picker's. Those about
// visitors say so. Of the 30-minute rollup it asks them again about April 7 from 10:10 to 11:00, whose first
// half hour comes from events. It returns the answers as text, by the question's name.
func countReads(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, project string, rollup30m bool) map[string]string {
	t.Helper()
	executor := insights.NewExecutor(ch.Conn, insights.WithRollup30m(rollup30m))
	from, to, now := utc(4, 1, 0, 0), utc(4, 8, 0, 0), utc(4, 10, 0, 0)
	day := insights.TimeWindow{From: utc(4, 7, 0, 0), To: to}
	split := insights.TimeWindow{From: utc(4, 7, 10, 10), To: utc(4, 7, 11, 0)}

	answers := map[string]string{}
	add := func(name string, answer any, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s of %s: %v", name, project, err)
		}
		answers[name] = fmt.Sprint(answer)
	}
	ask := func(name string, req *insightsv1.QueryRequest) {
		t.Helper()
		resp, err := insights.ExecuteQuery(ctx, executor, project, req, now)
		add(name, resp, err)
	}

	trend := func(agg insightsv1.AggregationType, breakdown string) *insightsv1.QueryRequest {
		req := countsReq("", false, breakdown)
		req.GetSpec().GetEvents()[0].SetAggregation(agg)
		return req
	}
	withUsualRange := func(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
		req.GetSpec().SetIncludeUsualRange(true)
		return req
	}
	segmentation := func(agg insightsv1.AggregationType) *insightsv1.QueryRequest {
		req := trend(agg, "")
		req.GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
		return req
	}
	ranking := func(spec *insightsv1.InsightQuerySpec) *insightsv1.QueryRequest {
		req := trend(aggTotal, "")
		req.SetSpec(spec)
		return req
	}
	pageViews := commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()
	for name, req := range map[string]*insightsv1.QueryRequest{
		"trend":                        trend(aggTotal, ""),
		"trend of events per person":   trend(aggPerUser, ""),
		"trend of visitors":            trend(aggUnique, ""),
		"trend by country":             trend(aggTotal, "$country"),
		"trend of visitors by country": trend(aggUnique, "$country"),
		"trend and what is usual":      withUsualRange(trend(aggTotal, "")),
		"trend of visitors and usual":  withUsualRange(trend(aggUnique, "")),
		"segmentation":                 segmentation(aggTotal),
		"segmentation of visitors":     segmentation(aggUnique),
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
	} {
		ask(name, over(req, from, to))
		if rollup30m {
			ask(name+fromTenPastTen, over(req, split.From, split.To))
		}
	}

	finding := func(of string, agg insightsv1.AggregationType, selected insights.TimeWindow, when string) {
		t.Helper()
		windows := []insights.TimeWindow{selected}
		for week := 1; week <= 4; week++ {
			windows = append(windows, insights.TimeWindow{From: selected.From.AddDate(0, 0, -7*week), To: selected.To.AddDate(0, 0, -7*week)})
		}
		counts, err := executor.CountWindows(ctx, project, trend(agg, ""), nil, windows, now)
		add("windows"+of+when, counts, err)
		for _, country := range []string{"DE", "FR"} {
			counts, err = executor.CountWindows(ctx, project, trend(agg, ""), &insights.SeriesValue{Property: "$country", Value: country}, windows, now)
			add("windows"+of+" in "+country+when, counts, err)
		}
		total, dims, err := executor.CountDimensions(ctx, project, trend(agg, ""), nil, selected, windows[1:], nil, 5, 4, flat, now)
		add("dimensions"+of+when, fmt.Sprintf("%+v of %+v", dims, total), err)
	}
	for of, agg := range map[string]insightsv1.AggregationType{"": aggTotal, " of visitors": aggUnique} {
		finding(of, agg, day, "")
		low, high, ok, err := executor.UsualOfWindow(ctx, project, trend(agg, ""), nil, day, now)
		add("windows"+of+" and what is usual", fmt.Sprint(low, high, ok), err)
		if rollup30m { // the daily rollup serves none of these
			finding(of, agg, split, fromTenPastTen)
			ask("weekday and hour"+of, weekdayHourReq("page_view", "UTC", agg, from, to))
			usual := parityTrendsSpec(agg, "", false, false)
			ask("usual range"+of, usualRangeReq(usual, "UTC", day.From, day.To))
			ask("usual range"+of+fromTenPastTen, usualRangeReq(usual, "UTC", split.From, split.To))
		}
	}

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

const fromTenPastTen = " from 10:10"

// A rollup's counts are what its view counted plus their corrections, in every read, and where they leave no
// events there are no visitors either.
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
	// same fails unless project's answers are those of like, to the questions that about picks.
	same := func(when, project, like string, about func(question string) bool) {
		t.Helper()
		exec("SYSTEM DROP QUERY CACHE") // or it answers as before the last insert
		for _, rollup30m := range []bool{false, true} {
			got, want := countReads(ctx, t, ch, project, rollup30m), countReads(ctx, t, ch, like, rollup30m)
			for _, name := range slices.Sorted(maps.Keys(want)) {
				if about(name) && got[name] != want[name] {
					t.Errorf("%s, %s, 30-minute rollup %t:\n got %s\nwant %s", when, name, rollup30m, got[name], want[name])
				}
			}
		}
	}
	anything := func(string) bool { return true }
	aFinding := func(name string) bool {
		return strings.HasPrefix(name, "windows") || strings.HasPrefix(name, "dimensions")
	}
	aSplitHalfHour := func(name string) bool { return strings.HasSuffix(name, fromTenPastTen) }

	seedVisits(ctx, t, ch, "once")
	seedVisits(ctx, t, ch, "twice")
	// A tenth of twice's events had come before, every third of those from a country that nobody else is in.
	exec(`INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, country, bot, insert_time)
		SELECT event_id, project_id, distinct_id, kind, session_id, occur_time,
			if(cityHash64(session_id, occur_time, 1) % 3 = 0, 'FR', country), bot, insert_time - INTERVAL 1 DAY
		FROM events WHERE project_id = 'twice' AND cityHash64(session_id, occur_time) % 10 = 0`)
	// These have no events from 10:30 to 11:00.
	exec(`INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, country, bot)
		SELECT generateUUIDv4(), project, distinct_id, kind, session_id, occur_time, country, bot
		FROM events ARRAY JOIN ['a gap', 'a gap left'] AS project
		WHERE project_id = 'once' AND NOT (toHour(occur_time) = 10 AND toMinute(occur_time) >= 30)`)
	mergeEvents(ctx, t, ch)
	// All of twice's rows, and none of its events.
	onBoth(`INSERT INTO %[1]s (project_id, %[2]s, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state)
		SELECT 'erased', %[2]s, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state
		FROM %[1]s
		WHERE project_id = 'twice'`)
	for _, rollup30m := range []bool{false, true} {
		once, twice := countReads(ctx, t, ch, "once", rollup30m), countReads(ctx, t, ch, "twice", rollup30m)
		erased, nothing := countReads(ctx, t, ch, "erased", rollup30m), countReads(ctx, t, ch, "no events", rollup30m)
		for name := range once {
			if erased[name] == nothing[name] {
				t.Fatalf("%s, 30-minute rollup %t: it reads no rollup", name, rollup30m)
			}
			if !strings.Contains(name, "visitors") && twice[name] == once[name] {
				t.Fatalf("%s, 30-minute rollup %t: a copy counts nowhere", name, rollup30m)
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
	same("in parts of their own", "twice", "once", anything)

	onBoth(`INSERT INTO %[1]s (project_id, %[2]s, kind, dim_name, dim_value, cookieless, bot, correction)
		SELECT 'erased', %[2]s, kind, dim_name, dim_value, cookieless, bot, -toInt64(sum(cnt))
		FROM %[1]s
		WHERE project_id = 'erased'
		GROUP BY %[2]s, kind, dim_name, dim_value, cookieless, bot`)
	same("with no events left", "erased", "no events", anything)

	// Corrections can outlive the rows that they are about, such as when those are deleted meanwhile.
	onBoth(`INSERT INTO %[1]s (project_id, %[2]s, kind, dim_name, dim_value, cookieless, bot, correction)
		SELECT DISTINCT 'deleted', %[2]s, kind, dim_name, dim_value, cookieless, bot, -3
		FROM %[1]s
		WHERE project_id = 'once'`)
	same("without rows", "deleted", "no events", anything)

	// The same in some of the weeks that a finding compares, April 7 being its day.
	for _, c := range []struct{ when, project, rows, noRows string }{
		{"without rows in the earlier weeks", "one day", "= '2026-04-07'", "< '2026-04-07'"},
		{"without rows on the day itself", "earlier weeks", "< '2026-04-07'", "= '2026-04-07'"},
		{"without rows in one earlier week", "other weeks", "!= '2026-03-24'", "= '2026-03-24'"},
	} {
		for _, project := range []string{c.project, c.project + " left"} {
			onBoth(`INSERT INTO %[1]s (project_id, %[2]s, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state)
				SELECT '` + project + `', %[2]s, kind, dim_name, dim_value, cookieless, bot, cnt, uniq_state
				FROM %[1]s
				WHERE project_id = 'once' AND toDate(%[2]s) ` + c.rows)
		}
		onBoth(`INSERT INTO %[1]s (project_id, %[2]s, kind, dim_name, dim_value, cookieless, bot, correction)
			SELECT DISTINCT '` + c.project + ` left', %[2]s, kind, dim_name, dim_value, cookieless, bot, -3
			FROM %[1]s
			WHERE project_id = 'once' AND toDate(%[2]s) ` + c.noRows)
		same(c.when, c.project+" left", c.project, aFinding)
	}

	// And beside the events of a half hour that a window splits, which come from events.
	exec(`INSERT INTO dashboard_event_rollup_30m (project_id, bucket, kind, dim_name, dim_value, cookieless, bot, correction)
		SELECT DISTINCT 'a gap left', bucket, kind, dim_name, dim_value, cookieless, bot, -1000
		FROM dashboard_event_rollup_30m
		WHERE project_id = 'once' AND toHour(bucket) = 10 AND toMinute(bucket) = 30`)
	same("beside events", "a gap left", "a gap", aSplitHalfHour)

	onBoth("SYSTEM START MERGES %[1]s")
	onBoth("OPTIMIZE TABLE %[1]s FINAL")
	same("merged into the rows", "twice", "once", anything)
	same("merged into rows with no events left", "erased", "no events", anything)
}
