package findings

import (
	"fmt"
	"math"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

const (
	// maxHypotheses is how many sentences a finding writes, one a note.
	maxHypotheses = 3
	// A value accounts for a change when its part of it is from minValueShare to all of it, and at
	// least minShareOverEvents more than its part of the baseline, so that a value that simply has
	// most of the events doesn't.
	minValueShare      = 0.5
	minShareOverEvents = 0.2
	// A control stayed near its baseline when it moved at most this part of it.
	nearBaseline = 0.1
	// shareSlack keeps the bounds above inclusive, as their sums and quotients of parts round a
	// little either way.
	shareSlack = 1e-9
)

// explaining holds the categories of note that can explain a change. Traffic, data and audience
// notes describe the change itself, and other notes say too little.
var explaining = map[commonannotationsv1.Category]bool{
	commonannotationsv1.Category_CATEGORY_RELEASE:    true,
	commonannotationsv1.Category_CATEGORY_CAMPAIGN:   true,
	commonannotationsv1.Category_CATEGORY_INCIDENT:   true,
	commonannotationsv1.Category_CATEGORY_EXPERIMENT: true,
}

// hypotheses writes up to maxHypotheses sentences, one for each of the nearest notes that can
// explain o's change, from fixed templates. Each states only facts o and the note hold: the value
// that accounts for the change, when one does, and otherwise how long before the window the note
// started. Each names its note and when it started, as a note can be past the nearby a finding
// shows. New versions went out instead, and only about then, since their note starts at pug's last
// read before the first: versions has how many a note is about (versionsOut). None when the count
// is usual, or there is no baseline to call it so. Nor when it is under its usual range and over its
// baseline, or the other way round, which is neither a drop nor a rise.
func hypotheses(o *findingsv1.Observed, notes []*findingsv1.NearbyNote, versions map[string]int64, event string) []*findingsv1.Hypothesis {
	if !o.HasUsual() || o.GetUsual() || o.GetChange() == 0 {
		return nil
	}
	count := o.GetEventCount() + o.GetUserCount() // one of them is unset
	if count < o.GetUsualLow() && o.GetChange() > 0 || count > o.GetUsualHigh() && o.GetChange() < 0 {
		return nil
	}
	direction, more := "drop", "fewer"
	if o.GetChange() > 0 {
		direction, more = "rise", "more"
	}
	claim, property, value, accounts := valueClaim(o, event, more)
	var out []*findingsv1.Hypothesis
	for _, n := range notes {
		if len(out) == maxHypotheses {
			break
		}
		if !explaining[n.GetCategory()] {
			continue
		}
		subject, it, began := n.GetTitle(), "it ", "started "
		count := versions[n.GetAnnotationId()]
		switch {
		case count > 1: // The note starts with the first.
			subject, it, began = "New versions", "", "the first went out "
		case count == 1:
			subject, began = "A new version", "went out "
		}
		if n.GetEmoji() != "" {
			subject = n.GetEmoji() + " " + subject
		}
		when := "in this window"
		if n.HasBeforeWindow() {
			before := n.GetBeforeWindow().AsDuration()
			when = beforeText(before) + " before this window"
			if count > 0 && before >= time.Minute {
				when = "about " + when
			}
		}
		b := findingsv1.Hypothesis_builder{AnnotationId: proto.String(n.GetAnnotationId())}
		switch {
		case accounts:
			b.Text = proto.String(subject + " (" + began + when + ") may explain the " + direction + ": " + claim + ".")
			b.Property, b.Value = proto.String(property), proto.String(value)
		case n.HasBeforeWindow():
			b.Text = proto.String(subject + " may explain the " + direction + ": " + it + began + when + ".")
		default:
			continue // inside the window, with nothing in the numbers to tie it to
		}
		out = append(out, b.Build())
	}
	return out
}

// versionsOut returns, by its id, how many new versions each of pug's notes about them tells of. An
// app's note is about one, whatever the systems it came out on.
func versionsOut(notes []*annotationsv1.Annotation) map[string]int64 {
	out := make(map[string]int64)
	for _, n := range notes {
		if n.GetOrigin() == annotationsv1.Origin_ORIGIN_RELEASE {
			out[n.GetId()] = max(1, n.GetRelease().GetWebsite().GetVersionCount())
		}
	}
	return out
}

// valueClaim returns "iOS accounts for 190 of the 240 fewer sign_up events", or users on a chart of
// people, with ", and Android stayed near its baseline" when one of the lead's controls did, the
// largest such, and whether the lead's value accounts for o's change at all.
func valueClaim(o *findingsv1.Observed, event, more string) (claim, property, value string, ok bool) {
	if !o.HasLead() || o.GetBaseline() <= 0 {
		return "", "", "", false
	}
	v, whole := o.GetLead().GetValue(), o.GetChange()
	share := v.GetChange() / whole
	if share < minValueShare-shareSlack || share > 1+shareSlack || share < v.GetBaseline()/o.GetBaseline()+minShareOverEvents-shareSlack {
		return "", "", "", false
	}
	noun := "events"
	if o.HasUserCount() {
		noun = "users"
	}
	claim = fmt.Sprintf("%s accounts for %d of the %d %s %s %s", shown(v.GetValue()), wholeNumber(v.GetChange()), wholeNumber(whole), more, event, noun)
	i := slices.IndexFunc(o.GetLead().GetControls(), func(c *findingsv1.ValueChange) bool {
		return c.GetBaseline() > 0 && math.Abs(c.GetChange())/c.GetBaseline() <= nearBaseline+shareSlack
	})
	if i >= 0 {
		claim += ", and " + shown(o.GetLead().GetControls()[i].GetValue()) + " stayed near its baseline"
	}
	return claim, o.GetLead().GetProperty(), v.GetValue(), true
}

// shown is a value as a sentence names it.
func shown(value string) string {
	if value == "" {
		return "not set"
	}
	return value
}

// wholeNumber is a change in whole events, or whole people.
func wholeNumber(change float64) int64 { return int64(math.Round(math.Abs(change))) }

// beforeText says how long d is: "less than a minute" under one, then in minutes under an hour,
// in hours under two days, and in days past that, each rounded down.
func beforeText(d time.Duration) string {
	unit := func(n int64, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	switch {
	case d < time.Minute:
		return "less than a minute"
	case d < time.Hour:
		return unit(int64(d/time.Minute), "minute")
	case d < 48*time.Hour:
		return unit(int64(d/time.Hour), "hour")
	default:
		return unit(int64(d/(24*time.Hour)), "day")
	}
}
