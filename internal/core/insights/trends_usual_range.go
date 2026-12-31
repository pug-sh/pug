package insights

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights/formula"
	"github.com/pug-sh/pug/internal/core/insights/usual"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

// trendWithUsualRange answers a trend with include_usual_range. It asks its question twice, side by
// side: over the chart, and over the days before it. The chart stands when the second one fails.
func (e *Executor) trendWithUsualRange(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.TrendsResult, error) {
	u, err := newTrendUsual(req, now)
	if err != nil {
		return nil, err
	}
	var chart, before []*insightsv1.TrendSeries
	var failed error
	eg, egCtx := e.group(ctx)
	eg.Go(func() (err error) {
		chart, err = e.trendSeries(egCtx, projectID, req, now)
		return err
	})
	if len(u.buckets) > 0 {
		eg.Go(func() error {
			before, failed = e.trendSeries(egCtx, projectID, u.before(req), now)
			if isContextError(failed) {
				return failed
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}

	result := insightsv1.TrendsResult_builder{Series: chart, UsualRange: &insightsv1.TrendsUsualRange{}}.Build()
	if failed != nil {
		slog.WarnContext(ctx, "a trend goes out without its usual range", slogx.Error(failed), slog.String("project_id", projectID))
		result.GetUsualRange().SetFailed(true)
		// A query past its own limit would run into it again, and hold up every viewer as long.
		if e.partial != nil && !errors.Is(failed, errTooSlow) && !errors.Is(failed, errTooMuchMemory) {
			e.partial.Store(true)
		}
		return result, nil
	}
	result.GetUsualRange().SetPoints(u.points(before, chart))
	return result, nil
}

// trendUsual works out where the numbers of a trend's line usually lie. See docs/architecture/insights.md
// (Usual range of a chart).
type trendUsual struct {
	spec    *insightsv1.InsightQuerySpec
	by      insightsv1.Granularity
	formula *formula.Formula // whose results the line shows; nil when it shows the event's or the sessions' own number
	rule    usual.Rule
	days    int // how many days before a bucket are read for its range
	loc     *time.Location
	buckets []time.Time // the chart's hours, days or weeks that can have a range: they are over, and whole in its time_range
}

func newTrendUsual(req *insightsv1.QueryRequest, now time.Time) (*trendUsual, error) {
	u := &trendUsual{spec: req.GetSpec(), by: req.GetGranularity(), rule: usual.Days, days: usual.Days.Back}
	var err error
	if u.loc, err = tzx.Load(req.GetTimezone()); err != nil {
		return nil, &InvalidQueryError{Message: err.Error(), err: err}
	}
	if formulas := u.spec.GetFormulas(); len(formulas) > 0 {
		if u.formula, err = formula.Parse(formulas[0].GetExpression(), len(u.spec.GetEvents())); err != nil {
			return nil, &InvalidQueryError{Message: err.Error(), err: err}
		}
	}
	switch u.by {
	case insightsv1.Granularity_GRANULARITY_HOUR, insightsv1.Granularity_GRANULARITY_DAY:
	case insightsv1.Granularity_GRANULARITY_WEEK:
		u.rule = usual.Weeks
		u.days = 7 * (usual.Weeks.Back + 1) // one more shows whether the event began within the others
	case insightsv1.Granularity_GRANULARITY_UNSPECIFIED, insightsv1.Granularity_GRANULARITY_MINUTE, insightsv1.Granularity_GRANULARITY_MONTH:
		return u, nil
	}

	from := req.GetTimeRange().GetFrom().AsTime().In(u.loc)
	// A range up to midnight can end at 23:59:59 or 23:59:59.999, as the app's does.
	end := req.GetTimeRange().GetTo().AsTime().In(u.loc).Add(time.Second)
	if end.After(now) {
		end = now.In(u.loc)
	}
	// The last one that has begun by the end isn't over then.
	buckets := chartBuckets(u.by, from, end.Add(time.Nanosecond))
	buckets = buckets[:max(0, len(buckets)-1)]
	if len(buckets) > 0 && buckets[0].Before(from) {
		buckets = buckets[1:]
	}
	u.buckets = buckets
	return u, nil
}

// before is req over the days before its first bucket that can have a range.
func (u *trendUsual) before(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
	req = proto.CloneOf(req)
	y, m, d := u.buckets[0].Date()
	req.SetTimeRange(commonv1.TimeRange_builder{From: timestamppb.New(tzx.DayStart(u.loc, y, m, d-u.days)), To: timestamppb.New(u.buckets[0])}.Build())
	return req
}

// points returns the usual ranges, given the answers to before and to the chart itself. A bucket's range goes by the days before
// it alone, so it is the same on every chart.
func (u *trendUsual) points(before, chart []*insightsv1.TrendSeries) []*insightsv1.UsualRangePoint {
	if len(u.buckets) == 0 {
		return nil
	}
	numbers := make([]map[int64]float64, max(1, len(u.spec.GetEvents()))) // of each event, by the bucket's start
	for i := range numbers {
		numbers[i] = map[int64]float64{}
	}
	for _, s := range before {
		for _, p := range s.GetPoints() {
			numbers[s.GetEventIndex()][p.GetTime().GetSeconds()] = p.GetValue()
		}
	}
	for _, s := range chart {
		for _, p := range s.GetPoints() {
			if at := p.GetTime().GetSeconds(); at >= u.buckets[0].Unix() { // the range may cut the one before
				numbers[s.GetEventIndex()][at] = p.GetValue()
			}
		}
	}

	happened := u.happened(numbers)
	var points []*insightsv1.UsualRangePoint
	for _, bucket := range u.buckets {
		if _, ok := u.number(numbers, bucket); !ok {
			continue
		}
		if low, high, ok := u.rangeOf(bucket, happened, numbers); ok {
			points = append(points, insightsv1.UsualRangePoint_builder{
				Time: timestamppb.New(bucket), Low: proto.Float64(low), High: proto.Float64(high),
			}.Build())
		}
	}
	return points
}

// rangeOf returns the lowest and the highest number that is usual for the line in bucket, and false when too little came before it.
// happened are the days, or the weeks by their first day, on which the line had a number other than 0, in order.
func (u *trendUsual) rangeOf(bucket time.Time, happened []int, numbers []map[int64]float64) (low, high float64, ok bool) {
	begins, ok := u.begins(happened, bucket)
	if !ok {
		return 0, 0, false
	}
	var near []usual.Past
	for back := 1; back <= u.rule.Back; back++ {
		at, ok := u.earlier(bucket, back)
		if dayOf(at) < begins {
			break
		}
		if !ok {
			continue
		}
		if n, ok := u.number(numbers, at); ok {
			near = append(near, usual.Past{Value: n, Weekend: isWeekend(at)})
		}
	}
	low, high, ok = u.rule.Range(near, isWeekend(bucket), u.counts())
	if u.spec.GetSession().GetMetric() == insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE {
		high = min(high, 100)
	}
	return low, high, ok
}

// number returns what the line shows in the bucket at at, and false when that is no number: the average
// of nothing, or a formula that divides by 0.
func (u *trendUsual) number(numbers []map[int64]float64, at time.Time) (float64, bool) {
	row := make([]float64, len(numbers))
	for i := range row {
		n, ok := numbers[i][at.Unix()]
		if !ok && !u.startsAtZero(i) {
			n = math.NaN()
		}
		row[i] = n
	}
	if u.formula != nil {
		return u.formula.Value(row)
	}
	return row[0], !math.IsNaN(row[0]) && !math.IsInf(row[0], 0)
}

// startsAtZero reports whether event i, or the sessions, are 0 where they have no row.
func (u *trendUsual) startsAtZero(i int) bool {
	if u.spec.HasSession() {
		return AddsUp(u.spec)
	}
	return startsAtZero(u.spec.GetEvents()[i].GetAggregation())
}

// counts reports whether the line shows how many there are of something, always a whole number.
func (u *trendUsual) counts() bool {
	return u.formula == nil && AddsUp(u.spec) &&
		(u.spec.HasSession() || u.spec.GetEvents()[0].GetAggregation() != insightsv1.AggregationType_AGGREGATION_TYPE_SUM)
}

// happened returns the days, or the weeks by their first day, on which the line had a number other than 0, in order.
func (u *trendUsual) happened(numbers []map[int64]float64) []int {
	var days []int
	for _, buckets := range numbers {
		for at := range buckets {
			bucket := time.Unix(at, 0).In(u.loc)
			if n, ok := u.number(numbers, bucket); ok && n != 0 {
				days = append(days, dayOf(bucket))
			}
		}
	}
	slices.Sort(days)
	return slices.Compact(days)
}

// begins returns the first of the days, or weeks, before bucket that counts, and false when none does. A line begins with its
// first number that isn't 0: a new event had none before, and neither had its rate.
func (u *trendUsual) begins(happened []int, bucket time.Time) (int, bool) {
	i, _ := slices.BinarySearch(happened, dayOf(bucket)-u.days)
	if i == len(happened) || happened[i] >= dayOf(bucket) {
		return 0, false
	}
	if u.by == insightsv1.Granularity_GRANULARITY_WEEK {
		return happened[i] + 7, true // the week that it begins in is cut short
	}
	return happened[i], true
}

// dayOf numbers the days of the calendar.
func dayOf(t time.Time) int {
	y, m, d := t.Date()
	return int(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / (24 * 60 * 60))
}

// earlier returns the bucket that lies back days or weeks before bucket, at the same hour of the day.
// It returns false when that day has no such hour.
func (u *trendUsual) earlier(bucket time.Time, back int) (time.Time, bool) {
	if u.by == insightsv1.Granularity_GRANULARITY_HOUR {
		return sameHour(bucket, back)
	}
	if u.by == insightsv1.Granularity_GRANULARITY_WEEK {
		back *= 7
	}
	y, m, d := bucket.Date()
	return tzx.DayStart(u.loc, y, m, d-back), true
}
