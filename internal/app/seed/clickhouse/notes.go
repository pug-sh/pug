package seed

import (
	"slices"
	"time"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
)

// Note is what a team running the shop would note on its charts.
type Note struct {
	Start, End time.Time // End is exclusive
	Text       string
	Emoji      string
	Category   commonannotationsv1.Category
}

// saleNames are what the notes call the promos of promoCampaigns.
var saleNames = map[string]string{
	"summer-sale":     "Summer sale",
	"new-arrivals":    "New arrivals sale",
	"back-in-stock":   "Back in stock sale",
	"pug-club-launch": "Pug Club launch sale",
	"treat-tuesday":   "Treat Tuesday sale",
	"price-drop":      "Price drop sale",
}

// Notes returns a note for each sale, push campaign and crashing app update in
// the script that began by now, from the start of the history that a demo
// created at created has. One already under way then has no note. The oldest
// comes first.
func Notes(created, now time.Time) []Note {
	from := backfillFrom(created)
	var notes []Note
	add := func(start time.Time, length time.Duration, text, emoji string, category commonannotationsv1.Category) {
		if !start.Before(from) && !start.After(now) {
			notes = append(notes, Note{Start: start, End: start.Add(length), Text: text, Emoji: emoji, Category: category})
		}
	}

	// Two of every three updates come out as a sale or a push begins, and share its note.
	updates := map[time.Time]string{}
	for i, version := range appReleases {
		start := releaseTime(i)
		if _, sale := activePromo(start); sale || pushBlastActive(start) {
			updates[start] = ". App " + version + " came out the same day."
		} else {
			add(start, postReleaseGrace, "App "+version+" crashes more than usual", "🔥", commonannotationsv1.Category_CATEGORY_INCIDENT)
		}
	}
	first, _ := cycleAt(from)
	last, _ := cycleAt(now)
	for i := first; i <= last; i++ {
		cycle := userJoinEpoch.Add(time.Duration(i) * episodeCycle)
		sale, push := cycle.Add(promoStart), cycle.Add(pushBlastStart)
		campaign, _ := activePromo(sale)
		add(sale, promoLen, saleNames[campaign]+updates[sale], "🛍️", commonannotationsv1.Category_CATEGORY_CAMPAIGN)
		add(push, pushBlastLen, "Push to Pug Club members"+updates[push], "📣", commonannotationsv1.Category_CATEGORY_CAMPAIGN)
	}
	slices.SortFunc(notes, func(a, b Note) int { return a.Start.Compare(b.Start) })
	return notes
}
