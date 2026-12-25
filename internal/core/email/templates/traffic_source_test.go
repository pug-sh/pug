package templates

import (
	"slices"
	"testing"
	"time"
)

func TestTrafficSourceWords(t *testing.T) {
	for _, tc := range []struct {
		visitors            int64
		usual               float64
		zone                string
		day, hour, minute   int // when it started, in December 2026
		took                time.Duration
		preview, head, lead string
	}{
		{27, 0, "Asia/Kolkata", 24, 19, 30, 2 * time.Hour,
			"27 in 2 hours. Usually none.",
			"27 visitors from news.ycombinator.com in 2 hours",
			"On Acme Web, since 7:30 PM IST. Usually it sends none."},
		// A start on another day needs the day, however few hours ago.
		{1240, 0.4, "Asia/Kolkata", 23, 19, 30, 9 * time.Hour,
			"1,240 in 9 hours. Usually under 1 a day.",
			"1,240 visitors from news.ycombinator.com in 9 hours",
			"On Acme Web, since Wed 7:30 PM IST. Usually it sends under 1 a day."},
		{80, 1, "UTC", 24, 14, 0, 47 * time.Hour,
			"80 in 47 hours. Usually about 1 a day.",
			"80 visitors from news.ycombinator.com in 47 hours",
			"On Acme Web, since Thu 2:00 PM UTC. Usually it sends about 1 a day."},
		// A zone whose only short name is its offset.
		{15, 2.6, "Asia/Dubai", 24, 9, 0, 35 * time.Minute,
			"15 in 35 minutes. Usually about 3 a day.",
			"15 visitors from news.ycombinator.com in 35 minutes",
			"On Acme Web, since 9:00 AM UTC+04:00. Usually it sends about 3 a day."},
	} {
		zone, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		since := time.Date(2026, 12, tc.day, tc.hour, tc.minute, 0, 0, zone)
		a := TrafficSourceAlert{
			ProjectName:        "Acme Web",
			Domain:             "news.ycombinator.com",
			VisitorCount:       tc.visitors,
			Since:              since,
			AsOf:               since.Add(tc.took),
			UsualDailyVisitors: tc.usual,
		}
		for name, got := range map[string][2]string{
			"Subject":  {a.Subject(), "news.ycombinator.com is sending visitors to Acme Web"},
			"Preview":  {a.Preview(), tc.preview},
			"Headline": {a.Headline(), tc.head},
			"Lead":     {a.Lead(), tc.lead},
		} {
			if got[0] != got[1] {
				t.Errorf("%s = %q, want %q", name, got[0], got[1])
			}
		}
	}
}

func TestTrafficSourceTook(t *testing.T) {
	for took, want := range map[time.Duration]string{
		time.Minute:                      "a minute",
		2 * time.Minute:                  "2 minutes",
		59*time.Minute + 29*time.Second:  "59 minutes",
		59*time.Minute + 30*time.Second:  "an hour",
		89 * time.Minute:                 "an hour",
		90 * time.Minute:                 "2 hours",
		149 * time.Minute:                "2 hours",
		47*time.Hour + 45*time.Minute:    "48 hours",
		24*time.Hour + 3500*time.Second:  "25 hours",
		2*time.Hour + 5*time.Millisecond: "2 hours",
	} {
		since := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
		a := TrafficSourceAlert{Domain: "example.org", VisitorCount: 15, Since: since, AsOf: since.Add(took)}
		if got, want := a.Headline(), "15 visitors from example.org in "+want; got != want {
			t.Errorf("after %s: %q, want %q", took, got, want)
		}
	}
}

func TestTrafficSourceSoFar(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    TrafficSourceAlert
		want []SourceRow
	}{
		{"a page and goals, one of which nobody reached",
			TrafficSourceAlert{
				DayCount: 1, LandingPath: "/launch", LandingVisitorCount: 20,
				Goals: []GoalCount{{"Sign up", 3}, {"Buy", 0}, {"Book a demo", 1}},
			},
			[]SourceRow{{"Landed on", "/launch", "20 of 27"}, {"Sign up", "", "3 of 27"}, {"Book a demo", "", "1 of 27"}}},
		// A note keeps only the page's busiest day.
		{"a page over two days", TrafficSourceAlert{DayCount: 2, LandingPath: "/launch", LandingVisitorCount: 20},
			[]SourceRow{{"Landed on", "/launch", "at least 20"}}},
		{"no page to name, and no goals", TrafficSourceAlert{DayCount: 1, NextStepVisitorCount: 4},
			[]SourceRow{{"Took a next step", "", "4 of 27"}}},
		{"nothing yet", TrafficSourceAlert{DayCount: 1, Goals: []GoalCount{{"Sign up", 0}}}, nil},
		// Two counts of the same visitors can differ by a few.
		{"more than the note counts", TrafficSourceAlert{DayCount: 1, LandingPath: "/launch", LandingVisitorCount: 28},
			[]SourceRow{{"Landed on", "/launch", "28"}}},
		{"all of them, and many", TrafficSourceAlert{DayCount: 1, VisitorCount: 1240, NextStepVisitorCount: 1240},
			[]SourceRow{{"Took a next step", "", "1,240 of 1,240"}}},
	} {
		if tc.a.VisitorCount == 0 {
			tc.a.VisitorCount = 27
		}
		if got := tc.a.SoFar(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
