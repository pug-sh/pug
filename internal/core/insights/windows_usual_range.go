package insights

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

// UsualOfWindow returns the lowest and the highest count that is usual in window for req's chart, or for one series of its
// breakdown: the range that a trend with include_usual_range has there. ok is false for a window that isn't exactly one hour,
// day or week of the chart, or isn't over, for one with too little before it, and when what came before is more than a count may
// read. req's own time range, granularity, breakdowns and formulas are ignored.
func (e *Executor) UsualOfWindow(ctx context.Context, projectID string, req *insightsv1.QueryRequest, series *SeriesValue, window TimeWindow, now time.Time) (low, high float64, ok bool, err error) {
	u, err := usualOfBucket(req, window, now)
	if err != nil || u == nil {
		return 0, 0, false, err
	}
	bucket := u.buckets[0]
	days := u.daysBefore(bucket)
	like, windows := days, days // like are the ones that the range goes by
	if u.by == insightsv1.Granularity_GRANULARITY_HOUR {
		like = u.hoursBefore(bucket)
		windows = slices.Concat(days, like)
	}
	counts, err := e.CountWindows(ctx, projectID, req, series, windows, now)
	if OnlyWarned(err) {
		slog.WarnContext(ctx, "a count goes out without its usual range", slogx.Error(err), slog.String("project_id", projectID))
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("UsualOfWindow: %w", err)
	}

	var happened []int
	for i, day := range days {
		if counts[i] != 0 {
			happened = append(happened, dayOf(day.From))
		}
	}
	numbers := map[int64]float64{}
	for i, n := range counts[len(counts)-len(like):] {
		numbers[like[i].From.Unix()] = float64(n)
	}
	low, high, ok = u.rangeOf(bucket, happened, []map[int64]float64{numbers})
	return low, high, ok, nil
}

// usualOfBucket returns what works out the usual range of window, and nil when window isn't exactly one hour, day or week of
// the chart, or isn't over.
func usualOfBucket(req *insightsv1.QueryRequest, window TimeWindow, now time.Time) (*trendUsual, error) {
	req = proto.CloneOf(req)
	req.GetSpec().SetFormulas(nil)
	req.SetTimeRange(commonv1.TimeRange_builder{From: timestamppb.New(window.From), To: timestamppb.New(window.To)}.Build())
	for _, by := range []insightsv1.Granularity{
		insightsv1.Granularity_GRANULARITY_HOUR, insightsv1.Granularity_GRANULARITY_DAY, insightsv1.Granularity_GRANULARITY_WEEK,
	} {
		req.SetGranularity(by)
		u, err := newTrendUsual(req, now)
		if err != nil {
			return nil, err
		}
		if len(u.buckets) == 1 && len(chartBuckets(by, window.From.In(u.loc), window.To)) == 1 {
			return u, nil
		}
	}
	return nil, nil
}

// daysBefore returns the days before bucket's that are read for its range, or the weeks, the oldest first.
func (u *trendUsual) daysBefore(bucket time.Time) []TimeWindow {
	by := insightsv1.Granularity_GRANULARITY_DAY
	if u.by == insightsv1.Granularity_GRANULARITY_WEEK {
		by = u.by
	}
	y, m, d := bucket.Date()
	today := tzx.DayStart(u.loc, y, m, d)
	starts := append(chartBuckets(by, tzx.DayStart(u.loc, y, m, d-u.days), today), today)
	days := make([]TimeWindow, len(starts)-1)
	for i := range days {
		days[i] = TimeWindow{From: starts[i], To: starts[i+1]}
	}
	return days
}

// hoursBefore returns the same hour as bucket of each day before it that has one.
func (u *trendUsual) hoursBefore(bucket time.Time) []TimeWindow {
	var hours []TimeWindow
	for back := 1; back <= u.rule.Back; back++ {
		if at, ok := u.earlier(bucket, back); ok {
			hours = append(hours, TimeWindow{From: at, To: hourStart(at.Add(time.Hour))})
		}
	}
	return hours
}
