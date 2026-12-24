package templates

import (
	"testing"
	"time"
)

func TestTrafficSourceWords(t *testing.T) {
	for _, tc := range []struct {
		visitors, landed  int64
		usual             float64
		zone              string
		day, hour, minute int // when it started, in December 2026
		summary, lead     string
	}{
		{27, 14, 0, "Asia/Kolkata", 24, 19, 30,
			"27 since 7:30 PM IST. Usually none.", "Most of them landed on"},
		// Half isn't most, and a start on another day needs the day.
		{1240, 620, 0.4, "Asia/Kolkata", 23, 19, 30,
			"1,240 since Wed 7:30 PM IST. Usually under 1 a day.", "Top landing page:"},
		// A zone whose only short name is its offset, and no page to name yet.
		{15, 0, 2.6, "Asia/Dubai", 24, 9, 0,
			"15 since 9:00 AM UTC+04:00. Usually about 3 a day.", ""},
	} {
		zone, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		a := TrafficSourceAlert{
			ProjectName:         "Acme Web",
			Domain:              "news.ycombinator.com",
			VisitorCount:        tc.visitors,
			Since:               time.Date(2026, 12, tc.day, tc.hour, tc.minute, 0, 0, zone),
			AsOf:                time.Date(2026, 12, 24, 22, 0, 0, 0, zone),
			UsualDailyVisitors:  tc.usual,
			LandingVisitorCount: tc.landed,
		}
		if tc.landed > 0 {
			a.LandingPath = "/launch"
		}
		if got, want := a.Headline(), "news.ycombinator.com is sending visitors to Acme Web"; got != want {
			t.Errorf("Headline = %q, want %q", got, want)
		}
		if got := a.Summary(); got != tc.summary {
			t.Errorf("Summary = %q, want %q", got, tc.summary)
		}
		if got := a.LandingLead(); got != tc.lead {
			t.Errorf("LandingLead = %q, want %q", got, tc.lead)
		}
	}
}
