package insights

import (
	"context"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// weekdayHour answers a WEEKDAY_HOUR request: the average of an event's hourly counts for each hour of the
// week. See docs/architecture/insights.md (Weekday and hour).
func (e *Executor) weekdayHour(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.WeekdayHourResult, error) {
	hours, err := countedHours(req, now)
	if err != nil {
		return nil, &InvalidQueryError{Message: err.Error(), err: err}
	}
	counts := map[int64]float64{}
	if len(hours) > 0 {
		sql, args, usedRollup, err := e.hourCountsQuery(projectID, req, hours, now)
		if err != nil {
			return nil, buildQueryError(ctx, projectID, "weekday and hour", usedRollup, err)
		}
		err = e.ch.eachRow(ctx, "count hours", projectID, sql, args, func(rows driver.Rows) error {
			var hour time.Time
			var count float64
			if err := rows.Scan(&hour, &count); err != nil {
				return err
			}
			counts[hour.Unix()] = count
			return nil
		})
		if err != nil {
			return nil, queryFailed(err)
		}
	}
	return insightsv1.WeekdayHourResult_builder{Hours: weekdayHours(hours, counts)}.Build(), nil
}

// countedHours returns the hours that count: the whole ones of req's time_range that are over, by the
// project's clock.
func countedHours(req *insightsv1.QueryRequest, now time.Time) ([]time.Time, error) {
	loc, err := tzx.Load(req.GetTimezone())
	if err != nil {
		return nil, err
	}
	from, to := req.GetTimeRange().GetFrom().AsTime().In(loc), req.GetTimeRange().GetTo().AsTime().In(loc)
	// The app ends a range on its last millisecond. normalizeInclusiveEnd moves such an end only on the
	// 30-minute grid, where no hour of a zone 45 minutes off ends.
	if end := to.Add(time.Millisecond); hourStart(end).Equal(end) {
		to = end
	}
	if to.After(now) {
		to = now.In(loc)
	}
	return wholeHours(from, to), nil
}

// wholeHours returns the start of each of the chart's hours that lie in [from, to) as a whole.
func wholeHours(from, to time.Time) []time.Time {
	var hours []time.Time
	for _, hour := range chartHours(from, to) {
		if !hour.Before(from) && !hourStart(hour.Add(time.Hour)).After(to) {
			hours = append(hours, hour)
		}
	}
	return hours
}

// hourCountsQuery counts req's event in each of hours. Its rows are (hour, count), and an hour without events
// has none. It reads the 30-minute rollup where that serves an hourly chart, whose half hours these hours
// always hold whole, and reports whether it does.
func (e *Executor) hourCountsQuery(projectID string, req *insightsv1.QueryRequest, hours []time.Time, now time.Time) (string, []any, bool, error) {
	from, to := hours[0], hourStart(hours[len(hours)-1].Add(time.Hour))
	req = proto.CloneOf(req)
	req.SetGranularity(insightsv1.Granularity_GRANULARITY_HOUR)
	req.SetTimeRange(commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build())

	if src, ok := eventRollupFor(req, now, e.rollup); ok {
		hour, err := src.bucket(req)
		if err != nil {
			return "", nil, true, err
		}
		count, _ := rollupAggExpr(aggregationType(req), src.count()) // eventRollupFor takes no other aggregation
		sql, args, err := chq.NewQuery().
			Select(hour+" AS hour", count+" AS count").
			From(src.table).
			Where(
				chq.Eq("project_id", projectID),
				chq.Eq("dim_name", totalDimName),
				rollupKind(req),
				src.window(req),
				rollupCookieless(req),
				botExclusionCond(excludeBots(req.GetSpec()), ""),
			).
			GroupBy("hour").
			Having(src.hasEvents()).
			WithQueryCache(analyticsCacheTTL).
			Build()
		return sql, args, true, err
	}

	hour, err := bucketExpr(req.GetGranularity(), "occur_time", req.GetTimezone())
	if err != nil {
		return "", nil, false, err
	}
	count, err := aggregationExpr(aggregationType(req), "")
	if err != nil {
		return "", nil, false, err
	}
	conds, err := eventConditions(req, projectID, chq.Span{From: from, To: to})
	if err != nil {
		return "", nil, false, err
	}
	sql, args, err := chq.NewQuery().
		Select(hour+" AS hour", count+" AS count").
		From("events").
		Where(chq.Eq("project_id", projectID), chq.Gte("occur_time", from), chq.Lt("occur_time", to)).
		Where(conds...).
		GroupBy("hour").
		WithQueryCache(analyticsCacheTTL).
		Build()
	return sql, args, false, err
}

// weekdayHours returns the 168 hours of the week, each with the average count of those of hours that are one of
// it. counts are by an hour's start in Unix seconds, and one that isn't there is 0. On a day that the clocks go
// back, two of hours can be the same hour of the week.
func weekdayHours(hours []time.Time, counts map[int64]float64) []*insightsv1.WeekdayHour {
	const day = 24
	week := make([]*insightsv1.WeekdayHour, 7*day)
	for i := range week {
		week[i] = insightsv1.WeekdayHour_builder{
			Weekday: proto.Int32(int32(i/day + 1)), Hour: proto.Int32(int32(i % day)), HourCount: proto.Int32(0),
		}.Build()
	}
	sums := make([]float64, len(week))
	for _, hour := range hours {
		i := (int(hour.Weekday())+6)%7*day + hour.Hour() // Monday first
		sums[i] += counts[hour.Unix()]
		week[i].SetHourCount(week[i].GetHourCount() + 1)
	}
	for i, hour := range week {
		if n := hour.GetHourCount(); n > 0 {
			hour.SetValue(sums[i] / float64(n))
		}
	}
	return week
}
