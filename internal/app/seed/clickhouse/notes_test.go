package seed

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
)

const (
	campaign = commonannotationsv1.Category_CATEGORY_CAMPAIGN
	incident = commonannotationsv1.Category_CATEGORY_INCIDENT
)

func TestNotes(t *testing.T) {
	created := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	date := func(month time.Month, day int) time.Time { return time.Date(2026, month, day, 0, 0, 0, 0, time.UTC) }
	sale := func(start time.Time, text string) Note {
		return Note{Start: start, End: start.AddDate(0, 0, 5), Text: text, Emoji: "🛍️", Category: campaign}
	}
	push := func(start time.Time, text string) Note {
		return Note{Start: start, End: start.AddDate(0, 0, 1), Text: text, Emoji: "📣", Category: campaign}
	}
	want := []Note{
		push(date(time.June, 17), "Push to Pug Club members"),
		sale(date(time.July, 15), "New arrivals sale. App 2.1.0 came out the same day."),
		push(date(time.July, 29), "Push to Pug Club members"),
		sale(date(time.August, 26), "Back in stock sale"),
		push(date(time.September, 9), "Push to Pug Club members. App 2.2.0 came out the same day."),
		sale(date(time.October, 7), "Pug Club launch sale"),
		push(date(time.October, 21), "Push to Pug Club members"),
		{Start: date(time.November, 4), End: date(time.November, 7), Text: "App 2.2.1 crashes more than usual", Emoji: "🔥", Category: incident},
		sale(date(time.November, 18), "Treat Tuesday sale"),
		push(date(time.December, 2), "Push to Pug Club members"),
		sale(date(time.December, 30), "Price drop sale. App 2.3.0 came out the same day."),
	}
	newest := date(time.December, 30)
	if diff := cmp.Diff(want, Notes(created, newest)); diff != "" {
		t.Errorf("as the last sale begins (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(want[:10], Notes(created, newest.Add(-time.Minute))); diff != "" {
		t.Errorf("a minute before (-want +got):\n%s", diff)
	}
}

// Every hour of a sale or a push has a note, and every hour with a note is in a sale, a push or the days after an app
// update. An update that comes out on a push day crashes on after the note, which is the push's.
func TestNotesFollowTheScript(t *testing.T) {
	for _, c := range promoCampaigns {
		if saleNames[c] == "" {
			t.Errorf("the sale %s has no name for its note", c)
		}
	}
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	from, to := backfillFrom(created).Add(episodeCycle), created.AddDate(1, 6, 0)
	notes := Notes(created, to)
	for at := from; at.Before(to); at = at.Add(time.Hour) {
		noted := false
		for _, n := range notes {
			noted = noted || !at.Before(n.Start) && at.Before(n.End)
		}
		_, sale := activePromo(at)
		if scripted := sale || pushBlastActive(at); scripted && !noted {
			t.Fatalf("no note at %s", at)
		} else if noted && !scripted && !recentAppRelease(at) {
			t.Fatalf("a note at %s, when nothing happens", at)
		}
	}
}
