package insights_test

import (
	"context"
	"slices"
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

// toStartOfWeek and toStartOfMonth return a Date, which the driver reads as the server's midnight, not
// the project's: west of the server, a month then reads as the one before.
func TestIntegration_WeekAndMonthBucketsStartAtTheProjectsMidnight(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn)
	const projectID = "proj_week_month_zone"

	// Tuesday 12 March 2024, 17:30 in Kolkata.
	at := time.Date(2024, 3, 12, 12, 0, 0, 0, time.UTC)
	if err := insertAutoEvent(ctx, ch.Conn, projectID, uuid.NewString(), "page_view", "anon-1", at, nil); err != nil {
		t.Fatalf("seed: %v", err)
	}

	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name        string
		granularity insightsv1.Granularity
		want        time.Time
	}{
		{"week", insightsv1.Granularity_GRANULARITY_WEEK, time.Date(2024, 3, 10, 0, 0, 0, 0, kolkata)},
		{"month", insightsv1.Granularity_GRANULARITY_MONTH, time.Date(2024, 3, 1, 0, 0, 0, 0, kolkata)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, err := insights.ExecuteQuery(ctx, executor, projectID, insightsv1.QueryRequest_builder{
				Spec: insightsv1.InsightQuerySpec_builder{
					InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
					Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()}.Build()},
				}.Build(),
				TimeRange: commonv1.TimeRange_builder{
					From: timestamppb.New(time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)),
					To:   timestamppb.New(time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC)),
				}.Build(),
				Granularity: c.granularity.Enum(),
				Timezone:    proto.String("Asia/Kolkata"),
			}.Build(), time.Now())
			if err != nil {
				t.Fatalf("ExecuteQuery: %v", err)
			}

			series := resp.GetTrends().GetSeries()
			if len(series) != 1 || len(series[0].GetPoints()) != 1 {
				t.Fatalf("want one series with one point, got %v", series)
			}
			if got := series[0].GetPoints()[0].GetTime().AsTime(); !got.Equal(c.want) {
				t.Errorf("bucket = %s, want %s", got.UTC().Format(time.RFC3339), c.want.UTC().Format(time.RFC3339))
			}
		})
	}
}

// An empty reporting timezone and "UTC" bucket in UTC on a server in Asia/Kolkata,
// the same buckets as Etc/UTC, rather than following the server's zone. The
// window starts mid-day so the raw path answers.
func TestIntegration_EmptyTimezoneBucketsInUTCOnNonUTCServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ch := testutil.SetupClickHouseIST(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn)
	const projectID = "proj_empty_zone"

	// 20:00 UTC on 12 March 2024, 01:30 on the 13th in Kolkata.
	at := time.Date(2024, 3, 12, 20, 0, 0, 0, time.UTC)
	if err := insertAutoEvent(ctx, ch.Conn, projectID, uuid.NewString(), "page_view", "anon-1", at, nil); err != nil {
		t.Fatalf("seed: %v", err)
	}

	want := time.Date(2024, 3, 12, 0, 0, 0, 0, time.UTC)
	for _, tz := range []string{"", "UTC", "Etc/UTC"} {
		resp, err := insights.ExecuteQuery(ctx, executor, projectID, insightsv1.QueryRequest_builder{
			Spec: insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
				Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()}.Build()},
			}.Build(),
			TimeRange: commonv1.TimeRange_builder{
				From: timestamppb.New(time.Date(2024, 3, 11, 1, 0, 0, 0, time.UTC)),
				To:   timestamppb.New(time.Date(2024, 3, 15, 0, 0, 0, 0, time.UTC)),
			}.Build(),
			Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
			Timezone:    proto.String(tz),
		}.Build(), time.Now())
		if err != nil {
			t.Fatalf("timezone %q: ExecuteQuery: %v", tz, err)
		}
		series := resp.GetTrends().GetSeries()
		if len(series) != 1 || len(series[0].GetPoints()) != 1 {
			t.Fatalf("timezone %q: want one series with one point, got %v", tz, series)
		}
		if got := series[0].GetPoints()[0].GetTime().AsTime(); !got.Equal(want) {
			t.Errorf("timezone %q: bucket = %s, want %s", tz, got.UTC().Format(time.RFC3339), want.Format(time.RFC3339))
		}
	}
}

// The buckets Go lists for a cohort are the ones ClickHouse puts events in, on the days the clocks
// change too. Go's time zone data and ClickHouse's can differ on a new rule, so the year is over.
func TestIntegration_ChartBucketsAreClickHouses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ch := testutil.SetupClickHouse(t)
	for tz, year := range map[string]int{
		"UTC": 2025, "Asia/Kolkata": 2025, "America/New_York": 2025,
		"America/Santiago":    2025, // skips midnight on 7 September
		"America/Havana":      2025, // has midnight twice on 2 November
		"Australia/Lord_Howe": 2025, // moves its clocks by half an hour
		"Pacific/Apia":        2011, // skips 30 December
	} {
		from := time.Date(year, 1, 10, 10, 30, 0, 0, time.UTC)
		loc, err := time.LoadLocation(tz)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			granularity insightsv1.Granularity
			step        time.Duration // no bucket is shorter
			to          time.Time
		}{
			{insightsv1.Granularity_GRANULARITY_MINUTE, time.Minute, from.Add(6 * time.Hour)},
			{insightsv1.Granularity_GRANULARITY_HOUR, 30 * time.Minute, from.AddDate(1, 0, 0)},
			{insightsv1.Granularity_GRANULARITY_DAY, 30 * time.Minute, from.AddDate(1, 0, 0)},
			{insightsv1.Granularity_GRANULARITY_WEEK, 30 * time.Minute, from.AddDate(1, 0, 0)},
			{insightsv1.Granularity_GRANULARITY_MONTH, 30 * time.Minute, from.AddDate(1, 0, 0)},
		} {
			bucket, err := insights.BucketExpr(c.granularity, "at", tz)
			if err != nil {
				t.Fatal(err)
			}
			var want []int64
			if err := ch.Conn.QueryRow(t.Context(), `SELECT arraySort(groupUniqArray(toInt64(toUnixTimestamp(`+bucket+`)))) FROM (
				SELECT fromUnixTimestamp64Milli(toInt64(?) + number * ?) AS at FROM numbers(?))`,
				from.UnixMilli(), c.step.Milliseconds(), int(c.to.Sub(from)/c.step)).Scan(&want); err != nil {
				t.Fatalf("%s in %s: %v", c.granularity, tz, err)
			}
			var got []int64
			for _, start := range insights.ChartBuckets(c.granularity, from.In(loc), c.to) {
				got = append(got, start.Unix())
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s in %s: Go's %d buckets aren't ClickHouse's %d", c.granularity, tz, len(got), len(want))
			}
		}
	}
}
