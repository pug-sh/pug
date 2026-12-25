package weeksummary

import (
	"cmp"
	"math"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/core/findings"
	"github.com/pug-sh/pug/internal/core/notes"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

const (
	referrerProperty = "$referrerDomain"
	pathProperty     = "$pathname"
	countryProperty  = "$country"

	// movedValues is how many values of a property a summary looks through, those that moved furthest first. A large
	// project's largest ones move far in any week.
	movedValues = 50
	// changeMinVisitors is the fewest visitors who must share a value for a summary to name it, so that it never tells
	// of one person.
	changeMinVisitors = 15
	// maxSteady is the most steady values a change names.
	maxSteady = 2
)

// changes returns the source, the page and the country of visitors that moved furthest, less those that worked names, the
// sources and pages of automated, and what robots alone may have moved. automated are the week's robots, and before those
// of an average week before it.
func changes(visitors *findingsv1.Finding, worked []*annotationsv1.Annotation, automated, before robots) []*findingsv1.WeekChange {
	type named struct{ property, value string }
	told := map[named]bool{}
	for _, domain := range automated.sources {
		told[named{referrerProperty, domain}] = true
	}
	for _, path := range automated.pages {
		told[named{pathProperty, bare(path)}] = true
	}
	for _, n := range worked {
		switch {
		case n.HasTrafficSource():
			told[named{referrerProperty, n.GetTrafficSource().GetReferrerDomain()}] = true
		case n.HasPageLaunch():
			told[named{pathProperty, bare(n.GetPageLaunch().GetPath())}] = true
		}
	}
	observed := visitors.GetObserved()
	var out []*findingsv1.WeekChange
	for _, d := range observed.GetDimensions() {
		property, robotsNow, robotsBefore := d.GetProperty(), automated.all, before.all
		switch property {
		case referrerProperty:
			robotsNow, robotsBefore = automated.referred, before.referred
		case pathProperty, countryProperty:
		default:
			continue
		}
		// A finding lists the largest moves first.
		i := slices.IndexFunc(d.GetValues(), func(v *findingsv1.ValueChange) bool {
			name := nameOf(property, v)
			side, sure := judgeValue(v, robotsNow, robotsBefore)
			return name != "" && side != 0 && sure && !told[named{property, bare(name)}]
		})
		if i < 0 {
			continue
		}
		v := d.GetValues()[i]
		c := findingsv1.WeekChange_builder{
			Property:          &property,
			Value:             proto.String(nameOf(property, v)),
			VisitorCount:      proto.Int64(v.GetUserCount()),
			UsualVisitorCount: proto.Float64(v.GetBaseline()),
		}
		if lead := observed.GetLead(); lead.GetProperty() == property && lead.GetValue().GetValue() == v.GetValue() {
			c.SteadyValues = steady(lead, robotsNow, robotsBefore)
		}
		out = append(out, c.Build())
	}
	slices.SortStableFunc(out, func(a, b *findingsv1.WeekChange) int { return cmp.Compare(distance(b), distance(a)) })
	return out
}

// bare is a path without its last slash, since a note counts a page's views with and without one together. No source or
// country ends with one.
func bare(value string) string { return strings.TrimRight(value, "/") }

// nameOf returns what a summary calls v, "" where it may not name it: too few visitors shared it in the week and usually do,
// or it is no name. Anyone can send any page, source or country, so it is cleaned as pug's notes clean it.
func nameOf(property string, v *findingsv1.ValueChange) string {
	name := notes.CleanValue(v.GetValue())
	if max(float64(v.GetUserCount()), v.GetBaseline()) < changeMinVisitors || property == referrerProperty && !attribution.ValidHostname(name) {
		return ""
	}
	return name
}

func distance(c *findingsv1.WeekChange) float64 {
	return math.Abs(float64(c.GetVisitorCount()) - c.GetUsualVisitorCount())
}

// steady returns the large values that held steady beside lead's value, as judgeValue judges them.
func steady(lead *findingsv1.Lead, robotsNow, robotsBefore int64) []string {
	var out []string
	for _, c := range lead.GetControls() {
		name := nameOf(lead.GetProperty(), c)
		if side, sure := judgeValue(c, robotsNow, robotsBefore); name != "" && side == 0 && sure && len(out) < maxSteady {
			out = append(out, name)
		}
	}
	return out
}

// judgeValue returns on which side of its usual range the number of people who had v in the week is, as sideOf does. It isn't
// sure when that would change without the robots of the week, or without those of an average week before it. Any of them may
// have had it.
func judgeValue(v *findingsv1.ValueChange, robotsNow, robotsBefore int64) (side int, sure bool) {
	n, usually := v.GetUserCount(), int64(math.Round(v.GetBaseline()))
	side = sideOf(n, []int64{usually})
	return side, side == sideOf(max(n-robotsNow, 0), []int64{usually}) && side == sideOf(n, []int64{max(usually-robotsBefore, 0)})
}

// sideOf returns on which side of its usual range n is, by the counts of earlier weeks: -1 below, 0 in it and 1 above.
func sideOf(n int64, weeks []int64) int {
	switch {
	case findings.Usual(n, weeks):
		return 0
	case n < slices.Min(weeks):
		return -1
	}
	return 1
}
