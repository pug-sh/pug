package notes

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// chartColumns is how many columns a traffic source note's chart has.
const chartColumns = 12

// columnLength returns how long the columns are for a surge that began age ago:
// the shortest that leave two of them before it, or else the longest.
func columnLength(age time.Duration) time.Duration {
	for _, length := range []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour} {
		if age <= (chartColumns-2)*length {
			return length
		}
	}
	return 4 * time.Hour
}

// sourceChart returns the project's visitors from domain beside everyone else's,
// in columns that end at end, for a surge that began at began. It reads events,
// since the rollup holds whole half hours.
func (r reader) sourceChart(ctx context.Context, projectID, domain string, began, end time.Time) (*annotationsv1.TrafficSourceChart, error) {
	end = end.Truncate(time.Second) // A query's times have no fraction.
	length := columnLength(end.Sub(began))
	start := end.Add(-chartColumns * length)
	query, args, err := chq.NewQuery().
		SelectExpr("toInt64(intDiv(toUnixTimestamp(occur_time) - ?, ?)) AS chart_column", start.Unix(), int64(length/time.Second)).
		SelectExpr("uniqExactIf(distinct_id, referrer_domain = ?)", domain).
		Select("uniqExact(distinct_id)").
		From("events").
		Where(
			chq.Eq("project_id", projectID),
			chq.Eq("kind", "page_view"),
			chq.BotFilter(false, ""),
			chq.Gte("occur_time", start.UTC()),
			chq.Lt("occur_time", end.UTC()),
		).
		GroupBy("chart_column").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the traffic source chart query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read a traffic source's chart: %w", err)
	}
	defer rows.Close()
	visitors, others := make([]int64, chartColumns), make([]int64, chartColumns) // A column with nobody has no row.
	for rows.Next() {
		var (
			column           int64
			source, everyone uint64
		)
		if err := rows.Scan(&column, &source, &everyone); err != nil {
			return nil, fmt.Errorf("scan a traffic source's chart: %w", err)
		}
		visitors[column], others[column] = int64(source), int64(everyone-source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read a traffic source's chart: %w", err)
	}
	return annotationsv1.TrafficSourceChart_builder{
		StartTime:          timestamppb.New(start),
		ColumnDuration:     durationpb.New(length),
		VisitorCounts:      visitors,
		OtherVisitorCounts: others,
	}.Build(), nil
}
