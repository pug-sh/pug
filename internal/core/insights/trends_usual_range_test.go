package insights

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// madeUpLine is an event's number in the chart's bucket that starts at t, and false where it has none.
type madeUpLine func(t time.Time) (float64, bool)

func weekly(weekday, weekend float64) madeUpLine {
	return func(t time.Time) (float64, bool) {
		if isWeekend(t) {
			return weekend, true
		}
		return weekday, true
	}
}

// only keeps the line's numbers where keep holds.
func (l madeUpLine) only(keep func(time.Time) bool) madeUpLine {
	return func(t time.Time) (float64, bool) {
		if !keep(t) {
			return 0, false
		}
		return l(t)
	}
}

// since is the line of an event that begins at at.
func (l madeUpLine) since(at time.Time) madeUpLine {
	return l.only(func(t time.Time) bool { return !t.Before(at) })
}

// then goes on as next from at on.
func (l madeUpLine) then(at time.Time, next madeUpLine) madeUpLine {
	return func(t time.Time) (float64, bool) {
		if t.Before(at) {
			return l(t)
		}
		return next(t)
	}
}

// cutShort is what a bucket counts that its range cuts, far from every line.
const cutShort = 1

// rowsOf is how the lines, one for each event, answer a question: where one has a number, the others have at least 0.
func rowsOf(req *insightsv1.QueryRequest, loc *time.Location, now time.Time, lines []madeUpLine) []*insightsv1.TrendSeries {
	from, to := req.GetTimeRange().GetFrom().AsTime().In(loc), req.GetTimeRange().GetTo().AsTime().In(loc)
	if to.After(now) {
		to = now.In(loc)
	}
	series := make([]*insightsv1.TrendSeries, len(lines))
	for i := range lines {
		series[i] = insightsv1.TrendSeries_builder{EventKind: proto.String("a"), EventIndex: proto.Int32(int32(i))}.Build()
	}
	starts := chartBuckets(req.GetGranularity(), from, to)
	for n, start := range starts {
		cut := start.Before(from)
		if n == len(starts)-1 {
			next := chartBuckets(req.GetGranularity(), start, start.AddDate(0, 0, 8))[1]
			cut = cut || next.After(to.Add(time.Second))
		}
		values, some := make([]float64, len(lines)), false
		for i, line := range lines {
			value, ok := line(start)
			values[i], some = value, some || ok
			if cut {
				values[i] = cutShort
			}
		}
		for i := range lines {
			if some {
				series[i].SetPoints(append(series[i].GetPoints(), insightsv1.DataPoint_builder{Time: timestamppb.New(start), Value: proto.Float64(values[i])}.Build()))
			}
		}
	}
	return slices.DeleteFunc(series, func(s *insightsv1.TrendSeries) bool { return len(s.GetPoints()) == 0 })
}

// rangesOf returns the usual ranges of a trend over the lines, such as "Mon Nov 30: 99 to 101".
func rangesOf(t *testing.T, req *insightsv1.QueryRequest, now time.Time, lines ...madeUpLine) []string {
	t.Helper()
	u, err := newTrendUsual(req, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.buckets) == 0 {
		return nil
	}
	loc := zone(t, req.GetTimezone())
	layout := "Mon Jan 2"
	if req.GetGranularity() == insightsv1.Granularity_GRANULARITY_HOUR {
		layout = "Mon 15:04"
	}
	var ranges []string
	for _, p := range u.points(rowsOf(u.before(req), loc, now, lines), rowsOf(req, loc, now, lines)) {
		ranges = append(ranges, fmt.Sprintf("%s: %v to %v", p.GetTime().AsTime().In(loc).Format(layout), p.GetLow(), p.GetHigh()))
	}
	return ranges
}

// rangeOn is a range that several buckets have.
func rangeOn(rng string, buckets ...string) []string {
	out := make([]string, len(buckets))
	for i, b := range buckets {
		out[i] = b + ": " + rng
	}
	return out
}

// hourly has 10 in the first hour of a day, 20 in the second and so on, and 3 at weekends.
func hourly(t time.Time) (float64, bool) {
	if isWeekend(t) {
		return 3, true
	}
	return float64(10 * (t.Hour() + 1)), true
}

// hours are the ranges of hourly on a weekday.
func hours(day string, from, to int) []string {
	var out []string
	for h := from; h <= to; h++ {
		out = append(out, fmt.Sprintf("%s %02d:00: %d to %d", day, h, 10*(h+1)-1, 10*(h+1)+1))
	}
	return out
}

const (
	byHour = insightsv1.Granularity_GRANULARITY_HOUR
	byDay  = insightsv1.Granularity_GRANULARITY_DAY
	byWeek = insightsv1.Granularity_GRANULARITY_WEEK
)

// usualTrend is a trend of one event's count with its usual range, over times by the clock of tz.
func usualTrend(t *testing.T, by insightsv1.Granularity, tz, from, to string) *insightsv1.QueryRequest {
	t.Helper()
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType:       insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events:            []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("a")}.Build()}.Build()},
			IncludeUsualRange: proto.Bool(true),
		}.Build(),
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(clock(t, tz, from)), To: timestamppb.New(clock(t, tz, to))}.Build(),
		Granularity: by.Enum(),
		Timezone:    proto.String(tz),
	}.Build()
}

// clock reads a time of 2026, such as "Nov 30 15:20" or "Dec 6 23:59:59.999", by the clock of tz.
func clock(t *testing.T, tz, at string) time.Time {
	t.Helper()
	for _, layout := range []string{"Jan 2 15:04", "Jan 2 15:04:05"} {
		if got, err := time.ParseInLocation("2006 "+layout, "2026 "+at, zone(t, tz)); err == nil {
			return got
		}
	}
	t.Fatalf("no time: %q", at)
	return time.Time{}
}

// 30 November 2026 is a Monday.
func TestUsualRangeOfATrend(t *testing.T) {
	workdays := func(t time.Time) bool { return !isWeekend(t) }
	for _, c := range []struct {
		name         string
		by           insightsv1.Granularity
		tz, from, to string
		now          string // to unless set
		set          func(*insightsv1.InsightQuerySpec)
		lines        []madeUpLine
		want         []string
	}{
		{
			name: "whole days", by: byDay, tz: "UTC", from: "Nov 30 00:00", to: "Dec 6 23:59:59.999", now: "Dec 20 12:00",
			lines: []madeUpLine{weekly(100, 40)},
			want: slices.Concat(rangeOn("99 to 101", "Mon Nov 30", "Tue Dec 1", "Wed Dec 2", "Thu Dec 3", "Fri Dec 4"),
				rangeOn("39 to 41", "Sat Dec 5", "Sun Dec 6")),
		}, {
			name: "a day that isn't over has none", by: byDay, tz: "UTC", from: "Dec 3 00:00", to: "Dec 6 23:59:59.999", now: "Dec 5 15:00",
			lines: []madeUpLine{weekly(100, 40)},
			want:  rangeOn("99 to 101", "Thu Dec 3", "Fri Dec 4"),
		}, {
			name: "an end written as the day's last second", by: byDay, tz: "UTC", from: "Dec 3 00:00", to: "Dec 4 23:59:59", now: "Dec 20 12:00",
			lines: []madeUpLine{weekly(100, 40)},
			want:  rangeOn("99 to 101", "Thu Dec 3", "Fri Dec 4"),
		}, {
			// Wednesday's 9 hours in the range count 1. All of it counts 200, as Monday and Tuesday did, or Thursday's would be 99 to 101.
			name: "a day the range cuts has none, and the next goes by all of it", by: byDay, tz: "UTC", from: "Dec 2 15:00", to: "Dec 4 10:00",
			lines: []madeUpLine{weekly(100, 40).then(clock(t, "UTC", "Nov 30 00:00"), weekly(200, 40))},
			want:  rangeOn("199 to 201", "Thu Dec 3"),
		}, {
			name: "days inside the range count too", by: byDay, tz: "UTC", from: "Nov 30 00:00", to: "Dec 4 00:00",
			lines: []madeUpLine{weekly(100, 40).then(clock(t, "UTC", "Nov 30 00:00"), weekly(200, 40))},
			want:  slices.Concat(rangeOn("99 to 101", "Mon Nov 30", "Tue Dec 1", "Wed Dec 2"), rangeOn("199 to 201", "Thu Dec 3")),
		}, {
			name: "a day without the event is a day with none", by: byDay, tz: "UTC", from: "Dec 4 00:00", to: "Dec 7 00:00",
			lines: []madeUpLine{weekly(100, 0).only(workdays)},
			want:  slices.Concat(rangeOn("99 to 101", "Fri Dec 4"), rangeOn("0 to 1", "Sat Dec 5", "Sun Dec 6")),
		}, {
			name: "the last 24 hours, each by its own hour", by: byHour, tz: "Asia/Kolkata", from: "Dec 8 15:20", to: "Dec 9 15:20",
			lines: []madeUpLine{hourly},
			want:  slices.Concat(hours("Tue", 16, 23), hours("Wed", 0, 14)),
		}, {
			name: "weeks, but for the one that isn't over", by: byWeek, tz: "UTC", from: "Nov 15 00:00", to: "Dec 9 10:00",
			lines: []madeUpLine{weekly(700, 700)},
			want:  rangeOn("699 to 701", "Sun Nov 15", "Sun Nov 22", "Sun Nov 29"),
		}, {
			name: "a new event, from its 15th day on", by: byDay, tz: "UTC", from: "Nov 5 00:00", to: "Nov 27 00:00",
			lines: []madeUpLine{weekly(100, 100).since(clock(t, "UTC", "Nov 10 00:00"))},
			want:  rangeOn("99 to 101", "Tue Nov 24", "Wed Nov 25", "Thu Nov 26"),
		}, {
			// It began on 10 November at 15:00, and the hours before count as hours with none.
			name: "a new event by hour, from its 15th day's first hour on", by: byHour, tz: "UTC", from: "Nov 23 22:00", to: "Nov 24 03:00",
			lines: []madeUpLine{madeUpLine(hourly).since(clock(t, "UTC", "Nov 10 15:00"))},
			want:  hours("Tue", 0, 2),
		}, {
			// It began on a Wednesday, so its first week doesn't count.
			name: "a new event by week, from its eighth week on", by: byWeek, tz: "UTC", from: "Aug 23 00:00", to: "Oct 25 00:00",
			lines: []madeUpLine{weekly(700, 700).since(clock(t, "UTC", "Aug 23 00:00"))},
			want:  rangeOn("699 to 701", "Sun Oct 11", "Sun Oct 18"),
		}, {
			// 14 days with a number are 14 workdays here.
			name: "an average has none where it has no number, and a day without one doesn't count", by: byDay, tz: "UTC", from: "Nov 2 00:00", to: "Nov 25 00:00",
			set: func(s *insightsv1.InsightQuerySpec) {
				s.GetEvents()[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_AVG)
			},
			lines: []madeUpLine{weekly(12.5, 0).only(workdays).since(clock(t, "UTC", "Nov 2 00:00"))},
			want:  rangeOn("12.5 to 12.5", "Fri Nov 20", "Mon Nov 23", "Tue Nov 24"),
		}, {
			// The second event began on 10 November. On the 26th there is none of the first to divide by.
			name: "a formula, from the 15th day of its latest event on", by: byDay, tz: "UTC", from: "Nov 5 00:00", to: "Nov 29 00:00",
			set: func(s *insightsv1.InsightQuerySpec) {
				s.SetEvents([]*insightsv1.EventQuery{s.GetEvents()[0], proto.CloneOf(s.GetEvents()[0]), proto.CloneOf(s.GetEvents()[0])})
				s.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("C / A")}.Build()})
			},
			lines: []madeUpLine{
				weekly(200, 200).then(clock(t, "UTC", "Nov 26 00:00"), weekly(0, 0)).then(clock(t, "UTC", "Nov 27 00:00"), weekly(200, 200)),
				weekly(0, 0), // it isn't in the formula
				weekly(50, 50).since(clock(t, "UTC", "Nov 10 00:00")),
			},
			want: rangeOn("0.25 to 0.25", "Tue Nov 24", "Wed Nov 25", "Fri Nov 27", "Sat Nov 28"),
		}, {
			name: "a formula by week, from the eighth week of its latest event on", by: byWeek, tz: "UTC", from: "Aug 23 00:00", to: "Oct 25 00:00",
			set: func(s *insightsv1.InsightQuerySpec) {
				s.SetEvents([]*insightsv1.EventQuery{s.GetEvents()[0], proto.CloneOf(s.GetEvents()[0])})
				s.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("B / A")}.Build()})
			},
			lines: []madeUpLine{weekly(1400, 1400), weekly(700, 700).since(clock(t, "UTC", "Aug 23 00:00"))},
			want:  rangeOn("0.5 to 0.5", "Sun Oct 11", "Sun Oct 18"),
		}, {
			// Refunds are rare, and the first came on 10 November.
			name: "a formula doesn't wait for a rare event", by: byDay, tz: "UTC", from: "Nov 8 00:00", to: "Nov 13 00:00",
			set: func(s *insightsv1.InsightQuerySpec) {
				s.SetEvents([]*insightsv1.EventQuery{s.GetEvents()[0], proto.CloneOf(s.GetEvents()[0])})
				s.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A - B")}.Build()})
			},
			lines: []madeUpLine{
				weekly(200, 200),
				weekly(0, 0).then(clock(t, "UTC", "Nov 10 00:00"), weekly(5, 5)).then(clock(t, "UTC", "Nov 11 00:00"), weekly(0, 0)),
			},
			want: rangeOn("200 to 200", "Sun Nov 8", "Mon Nov 9", "Tue Nov 10", "Wed Nov 11", "Thu Nov 12"),
		}, {
			name: "a formula that is always 0", by: byDay, tz: "UTC", from: "Nov 5 00:00", to: "Nov 29 00:00",
			set: func(s *insightsv1.InsightQuerySpec) {
				s.SetEvents([]*insightsv1.EventQuery{s.GetEvents()[0], proto.CloneOf(s.GetEvents()[0])})
				s.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("B / A")}.Build()})
			},
			lines: []madeUpLine{weekly(200, 200), weekly(0, 0)},
		}, {
			// It stopped on 20 October and came back on 20 November. From the 17th on there is none in the 28 days before.
			name: "an event that came back is new again", by: byDay, tz: "UTC", from: "Nov 14 00:00", to: "Dec 7 00:00",
			lines: []madeUpLine{weekly(100, 100).only(func(at time.Time) bool {
				return at.Before(clock(t, "UTC", "Oct 20 00:00")) || !at.Before(clock(t, "UTC", "Nov 20 00:00"))
			})},
			want: slices.Concat(rangeOn("0 to 1", "Sat Nov 14", "Sun Nov 15", "Mon Nov 16"), rangeOn("99 to 101", "Fri Dec 4", "Sat Dec 5", "Sun Dec 6")),
		}, {
			name: "no event at all", by: byDay, tz: "UTC", from: "Nov 5 00:00", to: "Nov 29 00:00",
			lines: []madeUpLine{weekly(0, 0).only(func(time.Time) bool { return false })},
		},

		// In Berlin 25 October has 25 hours, and on 29 March the clocks skip 2:00.
		{
			name: "days after the clocks changed", by: byDay, tz: "Europe/Berlin", from: "Oct 26 00:00", to: "Nov 1 23:59:59.999", now: "Dec 20 12:00",
			lines: []madeUpLine{weekly(100, 40)},
			want: slices.Concat(rangeOn("99 to 101", "Mon Oct 26", "Tue Oct 27", "Wed Oct 28", "Thu Oct 29", "Fri Oct 30"),
				rangeOn("39 to 41", "Sat Oct 31", "Sun Nov 1")),
		}, {
			name: "hours after the clocks changed", by: byHour, tz: "Europe/Berlin", from: "Oct 26 00:00", to: "Oct 27 00:00",
			lines: []madeUpLine{hourly},
			want:  hours("Mon", 0, 23),
		}, {
			name: "an hour that a day before skipped has one day fewer", by: byHour, tz: "Europe/Berlin", from: "Apr 6 00:00", to: "Apr 6 05:00",
			lines: []madeUpLine{madeUpLine(hourly).since(clock(t, "Europe/Berlin", "Mar 23 00:00"))},
			want:  slices.Concat(hours("Mon", 0, 1), hours("Mon", 3, 4)),
		}, {
			// 6 September begins at 1:00 there.
			name: "days after one without a midnight", by: byDay, tz: "America/Santiago", from: "Sep 6 01:00", to: "Sep 9 00:00",
			lines: []madeUpLine{weekly(100, 40)},
			want:  slices.Concat(rangeOn("39 to 41", "Sun Sep 6"), rangeOn("99 to 101", "Mon Sep 7", "Tue Sep 8")),
		},

		{name: "by minute", by: insightsv1.Granularity_GRANULARITY_MINUTE, tz: "UTC", from: "Dec 2 10:00", to: "Dec 2 11:00", lines: []madeUpLine{weekly(100, 40)}},
		{name: "by month", by: insightsv1.Granularity_GRANULARITY_MONTH, tz: "UTC", from: "Aug 1 00:00", to: "Dec 1 00:00", lines: []madeUpLine{weekly(100, 40)}},
		{name: "no whole day", by: byDay, tz: "UTC", from: "Dec 2 10:00", to: "Dec 3 09:00", lines: []madeUpLine{weekly(100, 40)}},
		{name: "days to come", by: byDay, tz: "UTC", from: "Dec 2 00:00", to: "Dec 5 00:00", now: "Dec 1 10:00", lines: []madeUpLine{weekly(100, 40)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := usualTrend(t, c.by, c.tz, c.from, c.to)
			if c.set != nil {
				c.set(req.GetSpec())
			}
			now := req.GetTimeRange().GetTo().AsTime()
			if c.now != "" {
				now = clock(t, c.tz, c.now)
			}
			if got := rangesOf(t, req, now, c.lines...); !slices.Equal(got, c.want) {
				t.Errorf("usual ranges:\n%q, want\n%q", got, c.want)
			}
		})
	}
}

// One day has the same usual range on a chart of a week, on one of a year and in "Why did this move?".
func TestUsualRangeIsTheSameOnEveryChart(t *testing.T) {
	// Both begin in spring and skip some days. The first stops for five weeks in summer.
	often := func(at time.Time) (float64, bool) {
		day := at.YearDay()
		return float64(50 + day*7%23 + at.Hour()), day >= 100 && day%9 != 0 && (day < 180 || day >= 215)
	}
	rarely := func(at time.Time) (float64, bool) {
		day := at.YearDay()
		return float64(1 + day%3), day >= 150 && day%17 == 0
	}
	for _, c := range []struct {
		name       string
		by         insightsv1.Granularity
		from, to   string
		expression string // of a formula
		lines      []madeUpLine
	}{
		{name: "days", by: byDay, from: "Apr 1 00:00", to: "Dec 1 00:00", lines: []madeUpLine{often}},
		{name: "days of a rare event", by: byDay, from: "Apr 1 00:00", to: "Dec 1 00:00", lines: []madeUpLine{rarely}},
		{name: "days of a formula", by: byDay, from: "Apr 1 00:00", to: "Dec 1 00:00", expression: "A - B", lines: []madeUpLine{often, rarely}},
		{name: "hours", by: byHour, from: "Aug 14 00:00", to: "Aug 19 00:00", lines: []madeUpLine{often}},
		{name: "weeks", by: byWeek, from: "Mar 29 00:00", to: "Nov 29 00:00", lines: []madeUpLine{often}},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := usualTrend(t, c.by, "UTC", c.from, c.to)
			if c.expression != "" {
				req.GetSpec().SetEvents(slices.Repeat(req.GetSpec().GetEvents(), len(c.lines)))
				req.GetSpec().SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: &c.expression}.Build()})
			}
			from, to := req.GetTimeRange().GetFrom().AsTime(), req.GetTimeRange().GetTo().AsTime()
			long := rangesOf(t, req, to, c.lines...)
			var alone []string
			buckets := append(chartBuckets(c.by, from, to), to)
			for i, bucket := range buckets[:len(buckets)-1] {
				req.SetTimeRange(commonv1.TimeRange_builder{From: timestamppb.New(bucket), To: timestamppb.New(buckets[i+1])}.Build())
				alone = append(alone, rangesOf(t, req, to, c.lines...)...)
			}
			if !slices.Equal(long, alone) {
				t.Errorf("on one chart:\n%q, and each on its own:\n%q", long, alone)
			}
			if len(long) == 0 || len(long) == len(buckets)-1 {
				t.Errorf("%d of %d have a range, want some with and some without", len(long), len(buckets)-1)
			}
		})
	}
}

// Only what counts something has whole ends, and room for one more or less.
func TestUsualRangeOfWhatATrendCounts(t *testing.T) {
	const whole, exact = "9 to 12", "10.5 to 10.5"
	check := func(name, want string, set func(*insightsv1.InsightQuerySpec)) {
		t.Helper()
		req := usualTrend(t, byDay, "UTC", "Dec 1 00:00", "Dec 2 00:00")
		set(req.GetSpec())
		if got := rangesOf(t, req, req.GetTimeRange().GetTo().AsTime(), weekly(10.5, 10.5)); !slices.Equal(got, rangeOn(want, "Tue Dec 1")) {
			t.Errorf("%s: %q, want %s", name, got, want)
		}
	}
	for agg, want := range map[insightsv1.AggregationType]string{
		insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED:  whole,
		insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL:        whole,
		insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS: whole,
		insightsv1.AggregationType_AGGREGATION_TYPE_DISTINCT:     whole,
		insightsv1.AggregationType_AGGREGATION_TYPE_SUM:          exact,
		insightsv1.AggregationType_AGGREGATION_TYPE_AVG:          exact,
		insightsv1.AggregationType_AGGREGATION_TYPE_PERCENTILE:   exact,
		insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG: exact,
	} {
		check(agg.String(), want, func(s *insightsv1.InsightQuerySpec) { s.GetEvents()[0].SetAggregation(agg) })
	}
	for metric, want := range map[insightsv1.SessionMetric]string{
		insightsv1.SessionMetric_SESSION_METRIC_SESSIONS:               whole,
		insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION:           exact,
		insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE:            exact,
		insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION: exact,
	} {
		check(metric.String(), want, func(s *insightsv1.InsightQuerySpec) {
			s.SetEvents(nil)
			s.SetSession(insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build())
		})
	}
	check("a formula", exact, func(s *insightsv1.InsightQuerySpec) {
		s.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A")}.Build()})
	})
}

// No more than all sessions bounce.
func TestUsualRangeOfABounceRateEndsAt100(t *testing.T) {
	for metric, want := range map[insightsv1.SessionMetric]string{
		insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE:  "50 to 100",
		insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION: "50 to 110",
	} {
		req := usualTrend(t, byDay, "UTC", "Dec 1 00:00", "Dec 2 00:00")
		req.GetSpec().SetEvents(nil)
		req.GetSpec().SetSession(insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build())
		// One day 90, the next 80 and so on, and the same at weekends.
		line := func(t time.Time) (float64, bool) { return 80 + 10*float64(t.YearDay()%2), true }
		if got := rangesOf(t, req, req.GetTimeRange().GetTo().AsTime(), line); !slices.Equal(got, rangeOn(want, "Tue Dec 1")) {
			t.Errorf("%s: %q, want %s", metric, got, want)
		}
	}
}

// The second question reads whole days before the chart's first bucket that can have a range.
func TestTheDaysBeforeATrend(t *testing.T) {
	for _, c := range []struct {
		by                 insightsv1.Granularity
		from, to           string
		beforeFrom, before string
	}{
		{byDay, "Nov 30 00:00", "Dec 6 00:00", "Nov 2 00:00", "Nov 30 00:00"},
		{byDay, "Dec 2 15:00", "Dec 6 00:00", "Nov 5 00:00", "Dec 3 00:00"},
		{byHour, "Dec 8 15:20", "Dec 9 15:20", "Nov 10 00:00", "Dec 8 16:00"},
		{byHour, "Dec 8 23:20", "Dec 9 15:20", "Nov 11 00:00", "Dec 9 00:00"},
		// A ninth week tells whether the event began within the other eight.
		{byWeek, "Nov 15 00:00", "Dec 9 10:00", "Sep 13 00:00", "Nov 15 00:00"},
	} {
		req := usualTrend(t, c.by, "UTC", c.from, c.to)
		u, err := newTrendUsual(req, req.GetTimeRange().GetTo().AsTime())
		if err != nil {
			t.Fatal(err)
		}
		want := proto.CloneOf(req)
		want.SetTimeRange(commonv1.TimeRange_builder{
			From: timestamppb.New(clock(t, "UTC", c.beforeFrom)), To: timestamppb.New(clock(t, "UTC", c.before)),
		}.Build())
		if got := u.before(req); !proto.Equal(got, want) {
			t.Errorf("%s from %s: %v, want %v", c.by, c.from, got, want)
		}
	}
}

func TestATrendStandsWithoutItsUsualRange(t *testing.T) {
	const two, one = 2, 1 // questions
	broken := errors.New("broken")
	for _, c := range []struct {
		name    string
		req     *insightsv1.QueryRequest
		queries int
		results []heldResult
		usual   *insightsv1.TrendsUsualRange
		partial bool
		err     bool
	}{
		{name: "both answer", queries: two, results: []heldResult{{value: 7}, {value: 7}}, usual: &insightsv1.TrendsUsualRange{}},
		{name: "the days before fail", queries: two, results: []heldResult{{value: 7}, {err: broken}},
			usual: insightsv1.TrendsUsualRange_builder{Failed: proto.Bool(true)}.Build(), partial: true},
		// The next run would hit these limits too, and take as long.
		{name: "the days before need too much memory", queries: two, results: []heldResult{{value: 7}, {err: insightstest.ErrOverMemory}},
			usual: insightsv1.TrendsUsualRange_builder{Failed: proto.Bool(true)}.Build()},
		{name: "the days before get no answer within a query's time", queries: two, results: []heldResult{{value: 7}},
			usual: insightsv1.TrendsUsualRange_builder{Failed: proto.Bool(true)}.Build()},
		{name: "the chart fails", results: []heldResult{{err: broken}}, err: true},
		{name: "no bucket can have one", req: usualTrend(t, byDay, "UTC", "Dec 2 10:00", "Dec 3 09:00"), queries: one,
			results: []heldResult{{value: 7}}, usual: &insightsv1.TrendsUsualRange{}},
		{name: "nobody asked for one", req: func() *insightsv1.QueryRequest {
			req := usualTrend(t, byDay, "UTC", "Nov 30 00:00", "Dec 6 00:00")
			req.GetSpec().ClearIncludeUsualRange()
			return req
		}(), queries: one, results: []heldResult{{value: 7}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn := heldConn{started: make(chan struct{}, 8), ends: make(chan heldResult)}
				e := NewExecutor(conn)
				e.serial, e.partial = true, new(atomic.Bool) // the chart's question goes first
				e.ch.patience = time.Hour                    // as if ClickHouse had reported progress
				if c.req == nil {
					c.req = usualTrend(t, byDay, "UTC", "Nov 30 00:00", "Dec 6 00:00")
				}
				go func() {
					for _, r := range c.results {
						conn.ends <- r
					}
				}()
				resp, err := ExecuteQuery(t.Context(), e, "proj", c.req, c.req.GetTimeRange().GetTo().AsTime())
				if (err != nil) != c.err {
					t.Fatalf("error = %v, want one: %t", err, c.err)
				}
				if c.err {
					return
				}
				if got := len(conn.started); got != c.queries {
					t.Errorf("%d queries, want %d", got, c.queries)
				}
				got := resp.GetTrends()
				if len(got.GetSeries()) != 1 || got.GetSeries()[0].GetPoints()[0].GetValue() != 7 {
					t.Errorf("series = %v, want one point of 7", got.GetSeries())
				}
				if got.HasUsualRange() != (c.usual != nil) || got.GetUsualRange().GetFailed() != c.usual.GetFailed() {
					t.Errorf("usual range = %v, want %v", got.GetUsualRange(), c.usual)
				}
				if e.partial.Load() != c.partial {
					t.Errorf("partial = %t, want %t", !c.partial, c.partial)
				}
			})
		})
	}
}

// Someone who leaves gets no chart without its range, which would be stored.
func TestATrendEndsWithItsRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	conn := heldConn{started: make(chan struct{}, 8), ends: make(chan heldResult)}
	e := NewExecutor(conn)
	e.serial = true
	go func() {
		conn.ends <- heldResult{value: 7}
		<-conn.started
		<-conn.started
		cancel()
	}()
	req := usualTrend(t, byDay, "UTC", "Nov 30 00:00", "Dec 6 00:00")
	if resp, err := ExecuteQuery(ctx, e, "proj", req, req.GetTimeRange().GetTo().AsTime()); !errors.Is(err, context.Canceled) {
		t.Errorf("answer = %v, %v; want %v", resp, err, context.Canceled)
	}
}

func TestATrendWithAFormulaThatCannotBeRead(t *testing.T) {
	req := usualTrend(t, byDay, "UTC", "Nov 30 00:00", "Dec 6 00:00")
	req.GetSpec().SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A / B")}.Build()})
	_, err := ExecuteQuery(t.Context(), NewExecutor(heldConn{}), "proj", req, req.GetTimeRange().GetTo().AsTime())
	invalid, ok := errors.AsType[*InvalidQueryError](err)
	if want := "There's no row B. This chart has only row A."; !ok || invalid.Message != want {
		t.Errorf("error = %v, want %q", err, want)
	}
}
