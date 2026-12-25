package weeksummary

import (
	"cmp"
	"slices"
	"time"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// fallSeenAfter is how long after a fall begins pug can write its note.
const fallSeenAfter = 48 * time.Hour

// sortNotes returns the notes that belong to w, in the summary's order, and whether pug wrote one that makes the week
// stand out. firstGoal is the id of the project's first goal, "" for none.
//
// A source, a fall or an incident belongs to every week that holds a part of it, a best day or a new page to the week
// of its busiest day, and the first AI visitors to the week they came in. A fall makes only one week stand out: the one
// in which pug could first write it.
func sortNotes(w week, notes []*annotationsv1.Annotation, firstGoal string) (worked, wentWrong []*annotationsv1.Annotation, reason bool) {
	var sources, pages, bestDays, firstAI, falls, incidents []*annotationsv1.Annotation
	for _, n := range notes {
		switch n.GetOrigin() {
		case annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE:
			if w.overlaps(n) {
				sources = append(sources, n)
			}
		case annotationsv1.Origin_ORIGIN_PAGE_LAUNCH:
			if w.holdsDay(n.GetPageLaunch().GetPeakDayStartTime().AsTime()) {
				pages = append(pages, n)
			}
		case annotationsv1.Origin_ORIGIN_MILESTONE:
			switch m := n.GetMilestone(); {
			case m.HasBestDay() && w.holdsDay(m.GetBestDay().GetPeakDayStartTime().AsTime()):
				bestDays = append(bestDays, n)
			case m.HasFirstAiVisit() && w.holds(n.GetStartTime().AsTime()):
				firstAI = append(firstAI, n)
			}
		case annotationsv1.Origin_ORIGIN_TRAFFIC_GAP:
			if w.overlaps(n) {
				falls = append(falls, n)
				// Seen just as a week ends, all of it is in that week.
				seen := n.GetStartTime().AsTime().Add(fallSeenAfter)
				reason = reason || seen.After(w[0]) && !seen.After(w[7])
			}
		case annotationsv1.Origin_ORIGIN_PERSON:
			if n.GetCategory() == commonannotationsv1.Category_CATEGORY_INCIDENT && w.overlaps(n) {
				incidents = append(incidents, n)
			}
		case annotationsv1.Origin_ORIGIN_BURST, annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT, annotationsv1.Origin_ORIGIN_RELEASE,
			annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH:
		}
	}
	slices.SortStableFunc(sources, func(a, b *annotationsv1.Annotation) int {
		return cmp.Or(
			cmp.Compare(reached(b, firstGoal), reached(a, firstGoal)),
			cmp.Compare(b.GetTrafficSource().GetVisitorCount(), a.GetTrafficSource().GetVisitorCount()),
		)
	})
	slices.SortStableFunc(pages, func(a, b *annotationsv1.Annotation) int {
		return cmp.Compare(b.GetPageLaunch().GetVisitorCount(), a.GetPageLaunch().GetVisitorCount())
	})
	for _, part := range [][]*annotationsv1.Annotation{bestDays, falls, incidents} {
		slices.SortStableFunc(part, newestFirst)
	}
	worked = slices.Concat(sources, pages, bestDays, firstAI)
	return worked, slices.Concat(falls, incidents), reason || len(worked) > 0
}

func newestFirst(a, b *annotationsv1.Annotation) int {
	return b.GetStartTime().AsTime().Compare(a.GetStartTime().AsTime())
}

// reached returns how many of a source's visitors reached goal, or took a next step when it is "", and -1 where pug
// didn't count them.
func reached(n *annotationsv1.Annotation, goal string) int64 {
	o := n.GetTrafficSource().GetOutcome()
	if o.GetVisitorCount() == 0 {
		return -1 // the count failed, since the source had visitors
	}
	if goal == "" {
		if o.HasNextStepVisitorCount() {
			return o.GetNextStepVisitorCount()
		}
		return -1
	}
	for _, g := range o.GetGoals() {
		if g.GetGoalId() == goal && g.HasVisitorCount() {
			return g.GetVisitorCount()
		}
	}
	return -1
}
