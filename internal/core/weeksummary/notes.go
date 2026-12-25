package weeksummary

import (
	"cmp"
	"slices"
	"time"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

// fallSeenAfter is how long after a fall begins pug can write its note.
const fallSeenAfter = 48 * time.Hour

// weekSource is a source's note, with the part of its surge that a week holds.
type weekSource struct {
	note     *annotationsv1.Annotation
	visitors int64 // in the week
	stoodOut bool
}

// robots are how many of a week's visitors look automated, and the domains of the sources that sent mostly them and the
// paths of the new pages that drew mostly them. A burst's note doesn't say how many came on each side of a week's edge, so
// all are the most there can be, referred how many of those came with a referrer, and whole those of the bursts that lie
// whole in the week. overnight is whether a burst went over a midnight, so that some may be in two of the chart's days.
type robots struct {
	all, whole, referred int64
	overnight            bool
	sources, pages       []string
}

// among returns the robots that may be among the people who sent an event of kind. Pug notes only those who saw pages.
func (r robots) among(kind string) robots {
	if kind != pageView {
		r.all, r.whole, r.referred, r.overnight = 0, 0, 0, false
	}
	return r
}

// burstsIn returns the bursts among notes.
func burstsIn(notes []*annotationsv1.Annotation) []annotations.BurstVisitors {
	var bursts []annotations.BurstVisitors
	for _, n := range notes {
		if n.GetOrigin() == annotationsv1.Origin_ORIGIN_BURST {
			bursts = append(bursts, annotations.BurstVisitors{
				Span:  annotations.Span{Start: n.GetStartTime().AsTime(), End: n.GetEndTime().AsTime()},
				Count: n.GetBurst().GetNewVisitorCount(), Referred: n.GetBurst().GetReferredVisitorCount(),
			})
		}
	}
	return bursts
}

// robotsIn returns how many visitors came in those of bursts that reach into w.
func robotsIn(w week, bursts []annotations.BurstVisitors) robots {
	var in robots
	for _, b := range bursts {
		// A burst ends when its last visitor came.
		if b.Span.End.Before(w[0]) || !b.Span.Start.Before(w[7]) {
			continue
		}
		in.all += b.Count
		in.referred += b.Referred
		if w.holds(b.Span.Start) && w.holds(b.Span.End) {
			in.whole += b.Count
		}
		for _, midnight := range w {
			in.overnight = in.overnight || b.Span.Start.Before(midnight) && !b.Span.End.Before(midnight)
		}
	}
	return in
}

// averageRobots returns how many robots came in an average one of weeks, rounded up. There is at least one.
func averageRobots(weeks []earlierWeek) robots {
	var in robots
	for _, e := range weeks {
		in.all += e.robots.all
		in.referred += e.robots.referred
	}
	n := int64(len(weeks))
	return robots{all: (in.all + n - 1) / n, referred: (in.referred + n - 1) / n}
}

// withoutAutomatedPages returns notes less those about new pages that drew mostly robots, whose paths it returns.
func withoutAutomatedPages(notes []*annotationsv1.Annotation, bursts []annotations.BurstVisitors) (rest []*annotationsv1.Annotation, automated []string) {
	for _, n := range notes {
		during := annotations.Span{Start: n.GetStartTime().AsTime(), End: n.GetEndTime().AsTime()}
		if n.HasPageLaunch() && annotations.MostlyAutomatedPage(n.GetPageLaunch().GetVisitorCount(), during, bursts) {
			automated = append(automated, n.GetPageLaunch().GetPath())
		} else {
			rest = append(rest, n)
		}
	}
	return rest, automated
}

// sourcesIn returns the sources with a surge in w, less those that sent mostly robots, which it returns by their domains.
// A surge that lies whole in the week stood out. Of one that goes over its edge, count counts the visitors in the week, and
// they must be enough to email people about.
func sourcesIn(w week, notes []*annotationsv1.Annotation, bursts []annotations.BurstVisitors, projectCreated time.Time,
	count func(referrer string, part insights.TimeWindow) (int64, error),
) (sources []weekSource, automated []string, err error) {
	for _, n := range notes {
		if n.GetOrigin() != annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE || !w.overlaps(n) {
			continue
		}
		d, start, end := n.GetTrafficSource(), n.GetStartTime().AsTime(), n.GetEndTime().AsTime()
		part, whole := insights.TimeWindow{From: start, To: end}, true
		if start.Before(w[0]) {
			part.From, whole = w[0], false
		}
		if end.After(w[7]) {
			part.To, whole = w[7], false
		}
		s := weekSource{note: n, visitors: d.GetVisitorCount(), stoodOut: true}
		if !whole {
			if s.visitors, err = count(d.GetReferrerDomain(), part); err != nil {
				return nil, nil, err
			}
			s.stoodOut = annotations.BigSurge(s.visitors, d, start, projectCreated)
		}
		switch {
		case s.visitors == 0:
		case annotations.MostlyAutomated(s.visitors, annotations.Span{Start: part.From, End: part.To}, bursts):
			automated = append(automated, d.GetReferrerDomain())
		default:
			sources = append(sources, s)
		}
	}
	return sources, automated, nil
}

// sortSources puts the sources that stood out first, then those with the most visitors in the week who reached firstGoal,
// the id of a goal, or took a next step when it is "". Notes count those of a whole surge, so a part of one has its share.
func sortSources(sources []weekSource, firstGoal string) {
	did := func(s weekSource) float64 {
		n := float64(reached(s.note, firstGoal))
		if n <= 0 {
			return n
		}
		return n * float64(s.visitors) / float64(s.note.GetTrafficSource().GetVisitorCount())
	}
	slices.SortStableFunc(sources, func(a, b weekSource) int {
		if a.stoodOut != b.stoodOut {
			if a.stoodOut {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(did(b), did(a)), cmp.Compare(b.visitors, a.visitors))
	})
}

// sortNotes returns the notes that belong to w, in the summary's order, and whether one makes the week stand out. sources
// are those that sourcesIn found, in their order, and visitors what the summary says of the week's, nil when nobody came.
//
// A fall or an incident belongs to every week that holds a part of it, a best day, a new page or new content to the week
// of its busiest day, and the first AI visitors to the week they came in. A fall makes only one week stand out: the one in
// which pug could first write it. Of a week's best days only the best is told, and not even that one when visitors has
// fewer than it in the whole week, or under half as many on the day itself. A best day counts people who sent any event,
// such as a server's, and the week those who saw a page.
func sortNotes(w week, notes []*annotationsv1.Annotation, sources []weekSource, visitors *findingsv1.WeekVisitors) (worked, wentWrong []*annotationsv1.Annotation, reason bool) {
	var pages, content, bestDays, firstAI, falls, incidents, left []*annotationsv1.Annotation
	for _, n := range notes {
		switch n.GetOrigin() {
		case annotationsv1.Origin_ORIGIN_PAGE_LAUNCH:
			if w.holdsDay(n.GetPageLaunch().GetPeakDayStartTime().AsTime()) {
				pages = append(pages, n)
			}
		case annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH:
			if w.holdsDay(n.GetContentLaunch().GetPeakDayStartTime().AsTime()) {
				content = append(content, n)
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
		case annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, annotationsv1.Origin_ORIGIN_BURST,
			annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT, annotationsv1.Origin_ORIGIN_RELEASE:
		}
	}
	for _, s := range sources {
		if s.stoodOut {
			worked = append(worked, s.note)
		} else {
			left = append(left, s.note)
		}
	}
	slices.SortStableFunc(pages, func(a, b *annotationsv1.Annotation) int {
		return cmp.Compare(b.GetPageLaunch().GetVisitorCount(), a.GetPageLaunch().GetVisitorCount())
	})
	slices.SortStableFunc(content, func(a, b *annotationsv1.Annotation) int {
		return cmp.Compare(b.GetContentLaunch().GetPeakDayVisitorCount(), a.GetContentLaunch().GetPeakDayVisitorCount())
	})
	peak := func(n *annotationsv1.Annotation) int64 { return n.GetMilestone().GetBestDay().GetPeakDayVisitorCount() }
	slices.SortStableFunc(bestDays, func(a, b *annotationsv1.Annotation) int {
		return cmp.Or(cmp.Compare(peak(b), peak(a)), newestFirst(a, b))
	})
	if len(bestDays) > 0 {
		day := w.day(bestDays[0].GetMilestone().GetBestDay().GetPeakDayStartTime().AsTime())
		if visitors == nil || peak(bestDays[0]) > min(visitors.GetVisitorCount(), 2*visitors.GetDailyVisitorCounts()[day]) {
			bestDays = nil
		}
	}
	for _, part := range [][]*annotationsv1.Annotation{falls, incidents} {
		slices.SortStableFunc(part, newestFirst)
	}
	worked = slices.Concat(worked, pages, content, bestDays[:min(len(bestDays), 1)], firstAI)
	reason = reason || len(worked) > 0
	return append(worked, left...), slices.Concat(falls, incidents), reason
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
