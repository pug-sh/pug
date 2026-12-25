package templates

import (
	"testing"
	"time"
)

func TestTrafficGapWords(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		usual, first, second int64
		headline, summary    string
	}{
		{"none at all", 60, 0, 0,
			"No visitors to Acme Web for two days", "Usually about 60 a day."},
		{"none on the later day", 60, 3, 0,
			"Visitors to Acme Web are down 97%", "3 visitors one day, none the next. Usually about 60 a day."},
		{"none on the earlier day", 60, 0, 4,
			"Visitors to Acme Web are down 96%", "No visitors one day, 4 the next. Usually about 60 a day."},
		{"one on the earlier day", 20, 1, 2,
			"Visitors to Acme Web are down 92%", "1 visitor one day, 2 the next. Usually about 20 a day."},
		{"thousands", 12400, 1204, 1000,
			"Visitors to Acme Web are down 91%", "1,204 visitors one day, 1,000 the next. Usually about 12,400 a day."},
		// One visitor is not none, however many there usually are.
		{"one in a million", 1000000, 1, 0,
			"Visitors to Acme Web are down 99%", "1 visitor one day, none the next. Usually about 1,000,000 a day."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := TrafficGapAlert{
				ProjectName:              "Acme Web",
				UsualDailyVisitorCount:   tc.usual,
				FirstWindowVisitorCount:  tc.first,
				SecondWindowVisitorCount: tc.second,
			}
			if got := a.Headline(); got != tc.headline {
				t.Errorf("Headline = %q, want %q", got, tc.headline)
			}
			if got := a.Summary(); got != tc.summary {
				t.Errorf("Summary = %q, want %q", got, tc.summary)
			}
		})
	}
}

func TestTrafficGapLastVisitor(t *testing.T) {
	last := time.Date(2026, 12, 22, 20, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		zone string
		last time.Time
		want string
	}{
		{"UTC", last, "Tue, Dec 22, around 8:30 PM UTC"},
		{"Asia/Kolkata", last, "Wed, Dec 23, around 2:00 AM IST"},
		{"America/New_York", last, "Tue, Dec 22, around 3:30 PM EST"},
		// Zones whose only short name is their offset.
		{"Asia/Kathmandu", last, "Wed, Dec 23, around 2:15 AM UTC+05:45"},
		{"America/Sao_Paulo", last, "Tue, Dec 22, around 5:30 PM UTC-03:00"},
		// A note from before pug kept it.
		{"UTC", time.Time{}, ""},
	} {
		loc, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		last := tc.last
		if !last.IsZero() {
			last = last.In(loc)
		}
		if got := (TrafficGapAlert{LastVisitorTime: last}).LastVisitor(); got != tc.want {
			t.Errorf("%s: LastVisitor = %q, want %q", tc.zone, got, tc.want)
		}
	}
}
