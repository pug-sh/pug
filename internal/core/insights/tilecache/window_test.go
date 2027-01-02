package tilecache

import (
	"slices"
	"testing"
	"time"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

const (
	hour  = insightsv1.Granularity_GRANULARITY_HOUR
	day   = insightsv1.Granularity_GRANULARITY_DAY
	week  = insightsv1.Granularity_GRANULARITY_WEEK
	month = insightsv1.Granularity_GRANULARITY_MONTH
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func at(t *testing.T, loc *time.Location, s string) time.Time {
	t.Helper()
	out, err := time.ParseInLocation("2006-01-02 15:04:05", s, loc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// floorTo is floorToZoneBucket in the app's src/lib/timezone.ts.
func floorTo(from time.Time, g insightsv1.Granularity, loc *time.Location) time.Time {
	from = from.In(loc)
	y, m, d := from.Date()
	switch g {
	case hour:
		return time.Date(y, m, d, from.Hour(), 0, 0, 0, loc)
	case week:
		d -= (int(from.Weekday()) + 6) % 7 // from Monday
	case month:
		d = 1
	case day, insightsv1.Granularity_GRANULARITY_MINUTE:
	}
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// appWindow is the window the app asks for a board over its last days: from the viewer's
// midnight that many days back, moved back to the start of its bucket in the project's zone,
// to the start of this minute.
func appWindow(now time.Time, days int, g insightsv1.Granularity, project, viewer *time.Location) (from, to time.Time) {
	y, m, d := now.In(viewer).Date()
	start := time.Date(y, m, d-days, 0, 0, 0, 0, viewer)
	if start.Hour() != 0 {
		start = start.Add(time.Hour) // a midnight the clock skips, which JavaScript reads as 01:00
	}
	return floorTo(start, g, project), now.Truncate(time.Minute)
}

// before is the period of the same length just before a window, which a comparison asks for.
func before(from, to time.Time) (time.Time, time.Time) { return from.Add(-to.Sub(from)), from }

func TestABoardsWindowKeepsItsNameFromDayToDay(t *testing.T) {
	kolkata, newYork, utc := zone(t, "Asia/Kolkata"), zone(t, "America/New_York"), time.UTC
	// 2026-12-12 is a Saturday, and the last two weeks of a month chart's start cross a month.
	days := []string{"2026-12-12 10:20:30", "2026-12-13 00:00:05", "2026-12-14 23:59:59", "2027-01-01 00:00:01"}
	for _, project := range []*time.Location{utc, kolkata, newYork} {
		for _, n := range boardDays {
			for _, g := range []insightsv1.Granularity{hour, day, week, month} {
				for _, s := range days {
					now := at(t, project, s)
					from, to := appWindow(now, n, g, project, project)
					_, ranges, ok := nameWindow(from, to, now, g, project)
					want := Range{Days: n}
					if !ok || !slices.Contains(ranges, want) {
						t.Errorf("%s by %s at %s in %s = %v, want %s among them", want, g, s, project, ranges, want)
					}
					cmpFrom, cmpTo := before(from, to)
					_, ranges, ok = nameWindow(cmpFrom, cmpTo, now, g, project)
					want.Before = true
					if !ok || !slices.Contains(ranges, want) {
						t.Errorf("%s by %s at %s in %s = %v, want %s among them", want, g, s, project, ranges, want)
					}
				}
			}
		}
	}
}

func TestNameWindow(t *testing.T) {
	kolkata, newYork, utc := zone(t, "Asia/Kolkata"), zone(t, "America/New_York"), time.UTC
	for _, tc := range []struct {
		name     string
		now      time.Time
		from, to time.Time
		g        insightsv1.Granularity
		loc      *time.Location
		want     string // "" for a window that isn't stored
		warm     []string
	}{
		{
			name: "a public link starts a day later",
			now:  at(t, kolkata, "2026-12-17 10:00:00"), from: at(t, kolkata, "2026-11-18 00:00:00"), to: at(t, kolkata, "2026-12-17 10:00:00"),
			g: day, loc: kolkata, want: "30d-1", warm: []string{"30d-1"},
		},
		{
			name: "a viewer east of the project, on the day after the project's",
			now:  at(t, newYork, "2026-12-16 15:30:00"), from: at(t, newYork, "2026-11-16 00:00:00"), to: at(t, newYork, "2026-12-16 15:30:00"),
			g: day, loc: newYork, want: "30d", warm: []string{"30d"},
		},
		{
			name: "a viewer in another zone can start a day earlier",
			now:  at(t, newYork, "2026-12-17 03:30:00"), from: at(t, newYork, "2026-11-16 00:00:00"), to: at(t, newYork, "2026-12-17 03:30:00"),
			g: day, loc: newYork, want: "30d+1", warm: []string{"30d+1"},
		},
		{
			name: "short boards by month can all start on the 1st",
			now:  at(t, utc, "2026-12-20 10:00:00"), from: at(t, utc, "2026-12-01 00:00:00"), to: at(t, utc, "2026-12-20 10:00:00"),
			g: month, loc: utc, want: "7d", warm: []string{"7d", "14d"},
		},
		{
			name: "a board by week starts on a Monday",
			now:  at(t, utc, "2026-12-17 10:00:00"), from: at(t, utc, "2026-11-16 00:00:00"), to: at(t, utc, "2026-12-17 10:00:00"),
			g: week, loc: utc, want: "30d", warm: []string{"30d"},
		},
		{
			name: "an end two minutes behind the server's clock",
			now:  at(t, utc, "2026-12-17 10:02:00"), from: at(t, utc, "2026-12-10 00:00:00"), to: at(t, utc, "2026-12-17 10:00:00"),
			g: day, loc: utc, want: "7d", warm: []string{"7d"},
		},
		{
			name: "an end further back than that",
			now:  at(t, utc, "2026-12-17 10:02:01"), from: at(t, utc, "2026-12-10 00:00:00"), to: at(t, utc, "2026-12-17 10:00:00"),
			g: day, loc: utc, want: "1796860800.000000000-1797501600.000000000",
		},
		{
			name: "this month ends now and starts on no board's day",
			now:  at(t, utc, "2026-12-17 10:00:00"), from: at(t, utc, "2026-12-01 00:00:00"), to: at(t, utc, "2026-12-17 10:00:00"),
			g: day, loc: utc, want: "1796083200.000000000-now",
		},
		{
			name: "a start a nanosecond later is another question",
			now:  at(t, utc, "2026-12-17 10:00:00"), from: at(t, utc, "2026-12-01 00:00:00").Add(1), to: at(t, utc, "2026-12-17 10:00:00"),
			g: day, loc: utc, want: "1796083200.000000001-now",
		},
		{
			name: "a chart by hour opened from another zone",
			now:  at(t, newYork, "2026-12-17 10:00:00"), from: at(t, kolkata, "2026-12-10 00:00:00").Add(-30 * time.Minute), to: at(t, newYork, "2026-12-17 10:00:00"),
			g: hour, loc: newYork, want: "1796839200.000000000-now",
		},
		{
			name: "the period just before a board's, which its comparison asks for",
			now:  at(t, utc, "2026-12-17 10:00:00"), from: at(t, utc, "2026-10-17 14:00:00"), to: at(t, utc, "2026-11-17 00:00:00"),
			g: day, loc: utc, want: "before-30d", warm: []string{"before-30d"},
		},
		{
			name: "last month",
			now:  at(t, utc, "2026-12-17 10:00:00"), from: at(t, utc, "2026-11-01 00:00:00"), to: at(t, utc, "2026-12-01 00:00:00").Add(-time.Millisecond),
			g: day, loc: utc, want: "1793491200.000000000-1796083199.999000000",
		},
		{
			name: "a board reloaded the next day asks for yesterday's window",
			now:  at(t, utc, "2026-12-18 09:00:00"), from: at(t, utc, "2026-11-17 00:00:00"), to: at(t, utc, "2026-12-17 10:00:00"),
			g: day, loc: utc, want: "1794873600.000000000-1797501600.000000000",
		},
		{
			name: "a year that a count of nanoseconds can't hold",
			now:  at(t, utc, "2026-12-17 10:00:00"), from: at(t, utc, "1442-04-13 00:25:26"), to: at(t, utc, "1442-05-13 00:25:26"),
			g: day, loc: utc, want: "-16653252874.000000000--16650660874.000000000",
		},
		{
			name: "two days",
			now:  at(t, utc, "2026-12-17 00:00:00"), from: at(t, utc, "2026-12-15 00:00:00"), to: at(t, utc, "2026-12-17 00:00:00"),
			g: day, loc: utc, want: "1797292800.000000000-now",
		},
		{
			name: "under two days",
			now:  at(t, utc, "2026-12-17 00:00:00"), from: at(t, utc, "2026-12-15 00:00:01"), to: at(t, utc, "2026-12-17 00:00:00"),
			g: day, loc: utc,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ranges, ok := nameWindow(tc.from, tc.to, tc.now, tc.g, tc.loc)
			if got != tc.want || ok != (tc.want != "") {
				t.Errorf("name = %q, %t; want %q", got, ok, tc.want)
			}
			var warm []string
			for _, r := range ranges {
				warm = append(warm, r.String())
			}
			if !slices.Equal(warm, tc.warm) {
				t.Errorf("ranges = %q, want %q", warm, tc.warm)
			}
		})
	}
}

// A window crossing a change of the clock has the days it has on the wall, and Santiago's
// clock skips the midnight it changes at.
func TestRangeStartsAtTheProjectsMidnight(t *testing.T) {
	for _, tc := range []struct{ zone, now, want string }{
		{"America/New_York", "2026-11-05 10:00:00", "2026-10-29 00:00:00"},
		{"America/New_York", "2026-03-10 10:00:00", "2026-03-03 00:00:00"},
		{"America/Santiago", "2026-09-13 10:00:00", "2026-09-05 23:00:00"},
	} {
		loc := zone(t, tc.zone)
		now := at(t, loc, tc.now)
		from, to := Range{Days: 7}.At(now, day, loc)
		if want := at(t, loc, tc.want); !from.Equal(want) || !to.Equal(now) {
			t.Errorf("7 days back from %s in %s = %s, want %s", tc.now, tc.zone, from, want)
		}
		if appFrom, _ := appWindow(now, 7, day, loc, loc); !appFrom.Equal(from) {
			t.Errorf("the app starts at %s, want %s", appFrom, from)
		}
	}
}

// Santiago's clock goes from 24:00 to 01:00 on 2026-09-05, so the day after has no midnight.
func TestADayWithoutAMidnight(t *testing.T) {
	loc := zone(t, "America/Santiago")
	lastEvening, begins := at(t, loc, "2026-09-05 23:30:00"), at(t, loc, "2026-09-06 01:00:00")
	if got := Midnight(lastEvening, 1, loc); !got.Equal(begins) {
		t.Errorf("the day after %s begins at %s, want %s", lastEvening, got, begins)
	}
	if got := Midnight(begins, 0, loc); !got.Equal(begins) {
		t.Errorf("the day begins at %s, want %s", got, begins)
	}
}

func TestRangeRoundTrip(t *testing.T) {
	loc := zone(t, "Asia/Kolkata")
	now := at(t, loc, "2026-12-17 10:20:30")
	for name, r := range rangeNames {
		if r.String() != name {
			t.Errorf("%v is held as %q", r, name)
		}
		for _, g := range []insightsv1.Granularity{hour, day, week, month} {
			from, to := r.At(now, g, loc)
			_, ranges, ok := nameWindow(from, to, now, g, loc)
			if !ok || !slices.ContainsFunc(ranges, func(got Range) bool { return got.Days == r.Days && got.Before == r.Before }) {
				t.Errorf("%s by %s is asked as %s to %s, which is named %v", r, g, from, to, ranges)
			}
		}
	}
	if len(rangeNames) != len(boardDays)*len(shifts)*2 {
		t.Errorf("%d names, want one for every range", len(rangeNames))
	}
}
