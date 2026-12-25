package insights

import (
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// madeUpSite is how many visitors a site has in the clock hour that starts at t.
type madeUpSite func(t time.Time) float64

// steady has perHour visitors in every hour.
func steady(perHour float64) madeUpSite {
	return func(time.Time) float64 { return perHour }
}

// on gives one day of the site its own hours.
func (s madeUpSite) on(month time.Month, day int, hours func(hour int) float64) madeUpSite {
	return func(t time.Time) float64 {
		if t.Month() == month && t.Day() == day {
			return hours(t.Hour())
		}
		return s(t)
	}
}

// since is the site with nobody before a day.
func (s madeUpSite) since(month time.Month, day int) madeUpSite {
	return func(t time.Time) float64 {
		if t.Before(time.Date(t.Year(), month, day, 0, 0, 0, 0, t.Location())) {
			return 0
		}
		return s(t)
	}
}

// usual is what is usual for the site over [from, to), counted as the query counts it, but that
// nobody comes back within a day and an hour that the range cuts short counts whole.
func (s madeUpSite) usual(from, to time.Time) usualAnswer {
	days := pastDays(from, to)
	for i := range days {
		d := &days[i]
		for h := d.from; h.Before(d.next) || h.Before(d.to); h = h.Add(time.Hour) {
			n := s(h)
			if h.Before(d.next) {
				d.size += n
			}
			if h.Before(d.to) && n > 0 {
				d.total += n
				d.hours[h.Unix()], d.visitors[h.Unix()] = n, n
			}
		}
	}
	result := usualOf(chartHours(from, to), days)
	got := usualAnswer{hasTotal: result.HasUsualTotal(), total: result.GetUsualTotal()}
	for _, p := range result.GetPoints() {
		got.hours = append(got.hours, p.GetTime().AsTime().In(from.Location()).Format("Mon 15:04"))
		got.bands = append(got.bands, band{p.GetLow(), p.GetHigh()})
	}
	return got
}

type usualAnswer struct {
	hasTotal bool
	total    float64
	hours    []string // each point's hour, in order
	bands    []band   // and its band
}

type band struct{ low, high float64 }

func (a usualAnswer) check(t *testing.T, total float64, points int) {
	t.Helper()
	if !a.hasTotal || a.total != total {
		t.Errorf("usual total %v (set: %v), want %v", a.total, a.hasTotal, total)
	}
	if len(a.hours) != points {
		t.Fatalf("%d hours have a band, want %d: %v", len(a.hours), points, a.hours)
	}
}

// checkBand checks the band of an hour, such as "Mon 15:00". If the hour comes twice, both must have it.
func (a usualAnswer) checkBand(t *testing.T, hour string, low, high float64) {
	t.Helper()
	if !slices.Contains(a.hours, hour) {
		t.Errorf("%s has no band, only %v", hour, a.hours)
	}
	for i, got := range a.bands {
		if a.hours[i] == hour && got != (band{low, high}) {
			t.Errorf("at %s the band is %v, want %v", hour, got, band{low, high})
		}
	}
}

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func march(day, hour, minute int) time.Time {
	return time.Date(2026, 3, day, hour, minute, 0, 0, time.UTC)
}

// byDaysBefore gives each hour 100 visitors and one more per day it lies before day of March, so a
// count tells which day it is from.
func byDaysBefore(day int) madeUpSite {
	return func(t time.Time) float64 {
		midnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		return 100 + march(day, 0, 0).Sub(midnight).Hours()/24
	}
}

// 18 March 2026 is a Wednesday. The 10 weekdays before it lie 1, 2, 5 to 9 and 12 to 14 days back.
func TestUsualRangeOfAWeekday(t *testing.T) {
	got := byDaysBefore(18).usual(march(18, 0, 0), march(18, 15, 20))
	got.check(t, 16*107.5, 16)
	got.checkBand(t, "Wed 00:00", 101, 114)
	got.checkBand(t, "Wed 15:00", 101, 114)
	if first, last := got.hours[0], got.hours[15]; first != "Wed 00:00" || last != "Wed 15:00" {
		t.Errorf("the band runs from %s to %s", first, last)
	}
}

// The 8 weekend days in the 28 before Sunday 22 March lie 1, 7, 8, 14, 15, 21, 22 and 28 days back.
func TestUsualRangeOfAWeekendDay(t *testing.T) {
	got := byDaysBefore(22).usual(march(22, 0, 0), march(23, 0, 0))
	got.check(t, 24*114.5, 24)
	got.checkBand(t, "Sun 12:00", 101, 128)
}

// From Sunday to Monday afternoon, only the same two days of an earlier week are both alike:
// 7, 14, 21 and 28 days back. Each hour goes by its own day.
func TestUsualRangeAcrossAWeekendsEdge(t *testing.T) {
	got := byDaysBefore(23).usual(march(22, 15, 0), march(23, 15, 18))
	got.check(t, 9*(101+17.5)+16*(100+17.5), 25)
	got.checkBand(t, "Sun 15:00", 102, 129) // weekend days, 1 to 28 days before it
	got.checkBand(t, "Sun 23:00", 102, 129)
	got.checkBand(t, "Mon 09:00", 103, 114) // the 10 weekdays from Friday back
	got.checkBand(t, "Mon 15:00", 103, 114)
}

// A past day needs 50 visitors in the 24 hours from the range's start. Here it is one of 5, the fewest a band goes by.
func TestUsualRangeLeavesOutEmptyDays(t *testing.T) {
	day := func(total float64) usualAnswer {
		return steady(100).since(time.March, 11).on(time.March, 17, func(hour int) float64 {
			if hour == 20 {
				return total - 23*2
			}
			return 2
		}).usual(march(18, 0, 0), march(18, 15, 20))
	}
	day(49).check(t, 16*100, 0)
	day(50).checkBand(t, "Wed 10:00", 2, 100)
}

// A past day with nobody in an hour that is usually busy had its tracking off for a while, so none
// of its hours count. Tuesday 17 March is such a day here, 1.4 times as busy as the others but for
// one hour.
func TestUsualRangeLeavesOutBrokenDays(t *testing.T) {
	for _, tc := range []struct {
		name     string
		first    int     // the site's first day in March
		at9      float64 // a usual 9:00
		off      int     // the hour without anyone on the 17th
		low, top float64 // the band at 9:00
		high     float64 // and the top of it at 10:00
	}{
		{"a busy hour", 1, 10, 9, 10, 10, 100},
		{"a quiet hour", 1, 9, 9, 9, 9, 140},
		{"an hour past the range", 1, 10, 16, 10, 14, 140},
		// Its days before the 9th are empty, and more than those after: they don't say what is busy.
		{"a busy hour of a new site", 9, 10, 9, 10, 10, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usual := func(hour int) float64 {
				if hour == 9 {
					return tc.at9
				}
				return 100
			}
			site := madeUpSite(func(t time.Time) float64 { return usual(t.Hour()) }).
				on(time.March, 17, func(hour int) float64 {
					if hour == tc.off {
						return 0
					}
					return 1.4 * usual(hour)
				}).
				since(time.March, tc.first)
			got := site.usual(march(18, 0, 0), march(18, 15, 20))
			got.checkBand(t, "Wed 09:00", tc.low, tc.top)
			got.checkBand(t, "Wed 10:00", 100, tc.high)
		})
	}
}

// An hour's band leaves out a past day with over 1.5 times its middle count, or under two thirds of it, but keeps them
// all when fewer than 5 would be left. The day's other hours still count, and the usual total doesn't change.
func TestUsualRangeLeavesOutOddHours(t *testing.T) {
	for _, tc := range []struct {
		name     string
		first    int     // the site's first day in March
		usual    float64 // visitors at 9:00
		odd      float64 // and at 9:00 on the 17th
		low, top float64 // the band at 9:00
	}{
		{"1.5 times", 1, 100, 150, 100, 150},
		{"over 1.5 times", 1, 100, 151, 100, 100},
		{"two thirds", 1, 99, 66, 66, 99},
		{"under two thirds", 1, 99, 65, 99, 99},
		{"over 1.5 times, one of 6 days", 10, 100, 151, 100, 100},
		{"over 1.5 times, one of 5 days", 11, 100, 151, 100, 151},
		{"an hour that usually has nobody", 1, 0, 3, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			day := func(at9, perHour float64) func(int) float64 {
				return func(hour int) float64 {
					if hour == 9 {
						return at9
					}
					return perHour
				}
			}
			got := madeUpSite(func(t time.Time) float64 { return day(tc.usual, 100)(t.Hour()) }).
				on(time.March, 17, day(tc.odd, 120)).
				since(time.March, tc.first).
				usual(march(18, 0, 0), march(18, 15, 20))
			got.check(t, 15*100+tc.usual, 16)
			got.checkBand(t, "Wed 09:00", tc.low, tc.top)
			got.checkBand(t, "Wed 10:00", 100, 120)
		})
	}
}

// On a Monday, the window a day back ends on a Sunday morning. A site that nobody visits on weekend
// mornings wasn't broken then, whatever it usually has on a Monday morning.
func TestUsualRangeJudgesAnHourByItsOwnDay(t *testing.T) {
	site := madeUpSite(func(t time.Time) float64 {
		if isWeekend(t) && t.Hour() < 12 {
			return 0
		}
		return 100
	}).on(time.March, 21, func(hour int) float64 {
		if hour < 12 {
			return 0
		}
		return 140
	})
	got := site.usual(march(22, 15, 0), march(23, 15, 18))
	got.checkBand(t, "Sun 20:00", 100, 140)
	got.checkBand(t, "Mon 09:00", 100, 100)
}

// The middle one of the past days needs 500 visitors in the 24 hours from the range's start, however
// many the busiest have.
func TestUsualRangeNeedsVisitors(t *testing.T) {
	of := func(perDay float64) madeUpSite {
		return func(t time.Time) float64 {
			if t.Hour() == 23 {
				return perDay - 23*20
			}
			return 20
		}
	}
	busy := func(int) float64 { return 1000 }
	from, to := march(18, 0, 0), march(18, 15, 20)

	of(500).usual(from, to).check(t, 16*20, 16)
	for name, site := range map[string]madeUpSite{
		"one short":      of(499),
		"four busy days": of(499).on(time.March, 17, busy).on(time.March, 16, busy).on(time.March, 13, busy).on(time.March, 12, busy),
	} {
		if got := site.usual(from, to); got.hasTotal || len(got.hours) != 0 {
			t.Errorf("%s: usual total %v and %d hours, want none", name, got.total, len(got.hours))
		}
	}
}

// A new site has a usual total after 3 days of its kind, and bands after 5.
func TestUsualRangeNeedsPastDays(t *testing.T) {
	for _, tc := range []struct {
		first  int // the site's first day in March
		total  float64
		points int
	}{
		{16, 0, 0},
		{13, 16 * 102, 0}, // Tuesday, Monday and Friday: 101, 102 and 105 an hour
		{12, 16 * 103.5, 0},
		{11, 16 * 105, 16},
	} {
		got := byDaysBefore(18).since(time.March, tc.first).usual(march(18, 0, 0), march(18, 15, 20))
		if got.hasTotal != (tc.total > 0) || got.total != tc.total || len(got.hours) != tc.points {
			t.Errorf("since %d March: usual total %v and %d hours, want %v and %d", tc.first, got.total, len(got.hours), tc.total, tc.points)
		}
	}
}

// New York's clocks skipped 2:00 on Sunday 8 March 2026. That day has nothing to say about 2:00: it
// isn't in that hour's band, isn't broken for having nobody then, and doesn't say whether the hour
// is busy. Here it is, by the 4 of the other 7 weekend days with 10 visitors at 2:00, so 15 February,
// which had none, is broken. Nobody ever comes at 3:00, the hour that came instead.
func TestUsualRangeOverAClockChange(t *testing.T) {
	day := func(at2, perHour float64) func(int) float64 {
		return func(hour int) float64 {
			switch hour {
			case 2:
				return at2
			case 3:
				return 0
			}
			return perHour
		}
	}
	site := madeUpSite(func(t time.Time) float64 { return day(10, 100)(t.Hour()) }).
		on(time.March, 8, day(0, 140)).
		on(time.February, 22, day(5, 100)).
		on(time.February, 21, day(5, 100)).
		on(time.February, 15, day(0, 145))
	from := time.Date(2026, 3, 15, 0, 0, 0, 0, zone(t, "America/New_York"))
	got := site.usual(from, from.AddDate(0, 0, 1))
	got.check(t, 22*100+10, 24)
	got.checkBand(t, "Sun 01:00", 100, 140)
	got.checkBand(t, "Sun 02:00", 5, 10)
	got.checkBand(t, "Sun 03:00", 0, 0)
	got.checkBand(t, "Sun 04:00", 100, 140)
}

// Lord Howe Island's clocks go forward by half an hour, on 4 October 2026 from 2:00 to 2:30. The chart counts a day's
// hours from its midnight, so that day's start at 2:30, 3:30 and so on, and no other day has an hour that starts then.
// What is usual for them can't be told, however late in the day the range starts.
func TestUsualRangeAsTheClocksMoveByHalfAnHour(t *testing.T) {
	midnight := time.Date(2026, 10, 4, 0, 0, 0, 0, zone(t, "Australia/Lord_Howe"))
	got := steady(100).usual(midnight, midnight.AddDate(0, 0, 1))
	got.check(t, 24*100, 2)
	got.checkBand(t, "Sun 00:00", 100, 100)
	got.checkBand(t, "Sun 01:00", 100, 100)

	from := time.Date(2026, 10, 4, 9, 0, 0, 0, midnight.Location())
	steady(100).usual(from, from.Add(6*time.Hour)).check(t, 6*100, 0)

	// From midnight on, Monday's hours are like any other day's.
	got = steady(100).usual(midnight, midnight.Add(25*time.Hour))
	got.check(t, 26*100, 4)
	got.checkBand(t, "Mon 00:00", 100, 100)
	got.checkBand(t, "Mon 01:00", 100, 100)
}

// A week later that day is a past day, 1.4 times as busy here. It has nothing to say about 2:00 and the hours after it,
// and isn't broken for having none that starts then.
func TestUsualRangeAfterTheClocksMovedByHalfAnHour(t *testing.T) {
	from := time.Date(2026, 10, 11, 0, 0, 0, 0, zone(t, "Australia/Lord_Howe"))
	got := steady(100).on(time.October, 4, func(int) float64 { return 140 }).usual(from, from.AddDate(0, 0, 1))
	got.check(t, 24*100, 24)
	got.checkBand(t, "Sun 00:00", 100, 140)
	got.checkBand(t, "Sun 01:00", 100, 140)
	got.checkBand(t, "Sun 02:00", 100, 100)
	got.checkBand(t, "Sun 03:00", 100, 100)
	got.checkBand(t, "Sun 23:00", 100, 100)
}

// A past day starts and ends when its clock says so. A time the clocks skipped that day is the moment
// they went forward: 3:00 in New York on 8 March, 4:00 in Helsinki on 29 March, 2:30 on Lord Howe Island
// on 4 October, and 1:00 in Santiago on 6 September, which has no midnight. A day whose whole range was
// skipped is left out, alone.
func TestPastDaysOverASkippedHour(t *testing.T) {
	const layout = "2006-01-02 15:04"
	for _, tc := range []struct {
		zone, from, to string // the range, a week after the clocks changed
		day, want      string // the day they did, and its part of the range
	}{
		{"America/New_York", "2026-03-15 00:00", "2026-03-15 02:20", "2026-03-08", "00:00 to 03:00"},
		{"America/New_York", "2026-03-15 01:30", "2026-03-15 02:20", "2026-03-08", "01:30 to 03:00"},
		{"America/New_York", "2026-03-15 02:20", "2026-03-15 05:00", "2026-03-08", "03:00 to 05:00"},
		{"America/New_York", "2026-03-15 02:10", "2026-03-15 02:40", "2026-03-08", ""},
		{"Europe/Helsinki", "2026-04-05 00:00", "2026-04-05 03:20", "2026-03-29", "00:00 to 04:00"},
		{"Europe/Helsinki", "2026-04-05 03:20", "2026-04-05 06:00", "2026-03-29", "04:00 to 06:00"},
		{"Australia/Lord_Howe", "2026-10-11 00:00", "2026-10-11 02:10", "2026-10-04", "00:00 to 02:30"},
		{"America/Santiago", "2026-09-13 00:00", "2026-09-13 15:20", "2026-09-06", "01:00 to 15:20"},
	} {
		loc := zone(t, tc.zone)
		local := func(s string) time.Time {
			at, err := time.ParseInLocation(layout, s, loc)
			if err != nil {
				t.Fatal(err)
			}
			return at
		}
		days, got := pastDays(local(tc.from), local(tc.to)), ""
		for _, d := range days {
			if d.from.Format(time.DateOnly) == tc.day && d.to.Format(time.DateOnly) == tc.day {
				got = d.from.Format("15:04") + " to " + d.to.Format("15:04")
			}
		}
		wantDays := usualDaysBack
		if tc.want == "" {
			wantDays--
		}
		if got != tc.want || len(days) != wantDays {
			t.Errorf("%s from %s to %s: %q on %s and %d past days, want %q and %d", tc.zone, tc.from, tc.to, got, tc.day, len(days), tc.want, wantDays)
		}
	}
}

// Of 8 March, the 7th day back, nothing is left from 2:00 to 2:40. The other weekend days count, each as
// the day it is: 1, 8, 14, 15, 21, 22 and 28 days back.
func TestUsualRangeOfASkippedHour(t *testing.T) {
	from := time.Date(2026, 3, 15, 2, 0, 0, 0, zone(t, "America/New_York"))
	got := byDaysBefore(15).usual(from, from.Add(40*time.Minute))
	got.check(t, 115, 1)
	got.checkBand(t, "Sun 02:00", 101, 128)
}

// An hour starts when the project's clock says so, and the first may start before the range does. A day's hours are
// counted from its midnight, also where the clocks skip it (Santiago) or show it twice (Havana). Once Lord Howe Island's
// clocks have moved by half an hour, they start at half past until the day ends.
func TestChartHours(t *testing.T) {
	for _, tc := range []struct {
		zone     string
		from, to string
		want     []string
	}{
		{"Asia/Kathmandu", "2026-03-18T10:20:30", "2026-03-18T12:00:00", []string{"10:00", "11:00"}},
		{"Europe/Helsinki", "2026-03-29T01:00:00", "2026-03-29T05:10:00", []string{"01:00", "02:00", "04:00", "05:00"}},
		{"Europe/Helsinki", "2026-10-25T02:00:00", "2026-10-25T04:30:00", []string{"02:00", "03:00", "03:00", "04:00"}},
		{"America/Santiago", "2026-09-05T22:20:00", "2026-09-06T02:10:00", []string{"22:00", "23:00", "01:00", "02:00"}},
		{"America/Havana", "2025-11-01T23:20:00", "2025-11-02T02:10:00", []string{"23:00", "00:00", "00:00", "01:00", "02:00"}},
		{"Australia/Lord_Howe", "2026-10-04T01:20:00", "2026-10-04T03:40:00", []string{"01:00", "02:30", "03:30"}},
		{"Australia/Lord_Howe", "2026-10-04T22:40:00", "2026-10-05T01:10:00", []string{"22:30", "23:30", "00:00", "01:00"}},
		{"Australia/Lord_Howe", "2026-04-05T22:40:00", "2026-04-06T01:10:00", []string{"22:30", "23:30", "00:00", "01:00"}},
	} {
		loc := zone(t, tc.zone)
		parse := func(s string) time.Time {
			at, err := time.ParseInLocation("2006-01-02T15:04:05", s, loc)
			if err != nil {
				t.Fatal(err)
			}
			return at
		}
		var got []string
		for _, h := range chartHours(parse(tc.from), parse(tc.to)) {
			got = append(got, h.Format("15:04"))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s from %s to %s: %v, want %v", tc.zone, tc.from, tc.to, got, tc.want)
		}
	}
}

// The clocks go back at 2:00 on 1 November. A range from 1:50 to 1:10 of the same night ends before it
// starts on any other day, so no past day can say what is usual.
func TestUsualRangeAsTheClocksGoBack(t *testing.T) {
	from := time.Date(2026, 11, 1, 5, 50, 0, 0, time.UTC).In(zone(t, "America/New_York"))
	if got := pastDays(from, from.Add(20*time.Minute)); got != nil {
		t.Errorf("%d past days, the first from %s to %s", len(got), got[0].from, got[0].to)
	}
}

// The past days come from one read of each table: the 30-minute rollup where it serves the chart, with
// the half hours that a window's end cuts from events, and events alone everywhere else.
func TestUsualRangeQueryReads(t *testing.T) {
	event := func(filters ...*commonv1.PropertyFilter) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("page_view"), Filters: filters}.Build(),
			}.Build()},
		}.Build()
	}
	sessions := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE.Enum(),
		Session:     insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build(),
	}.Build()
	india := commonv1.PropertyFilter_builder{
		Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("IN"),
	}.Build()
	for name, tc := range map[string]struct {
		choice         rollupChoice
		spec           *insightsv1.InsightQuerySpec
		tz             string
		to             time.Time
		rollup, events int
	}{
		"so far today":        {choice: use30mRollup, spec: event(), to: march(18, 15, 20), rollup: 1, events: 1},
		"whole days":          {choice: use30mRollup, spec: event(), to: march(19, 0, 0), rollup: 1},
		"a filter":            {choice: use30mRollup, spec: event(india), to: march(19, 0, 0), events: 1},
		"sessions":            {choice: use30mRollup, spec: sessions, to: march(19, 0, 0), events: 1},
		"a zone off the grid": {choice: use30mRollup, spec: event(), tz: "Asia/Kathmandu", to: march(19, 0, 0), events: 1},
		"no 30-minute rollup": {choice: useDailyRollup, spec: event(), to: march(19, 0, 0), events: 1},
	} {
		t.Run(name, func(t *testing.T) {
			loc := zone(t, tc.tz)
			req := insightsv1.QueryRequest_builder{
				Spec: tc.spec, Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(), Timezone: proto.String(tc.tz),
			}.Build()
			e := &Executor{rollup: tc.choice}
			sql, _, err := e.pastDaysQuery("proj", req, pastDays(march(18, 0, 0).In(loc), tc.to.In(loc)))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(sql, "FROM "+rollup30mTable); got != tc.rollup {
				t.Errorf("reads the rollup %d times, want %d:\n%s", got, tc.rollup, sql)
			}
			if got := strings.Count(sql, "FROM events"); got != tc.events {
				t.Errorf("reads events %d times, want %d:\n%s", got, tc.events, sql)
			}
		})
	}
}
