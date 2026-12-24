package weeksummary

import (
	"cmp"
	"math"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/findings"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

const (
	referrerProperty = "$referrerDomain"
	pathProperty     = "$pathname"
	countryProperty  = "$country"

	// changeMinVisitors is the fewest visitors who must share a value for a summary to name it, so that it never tells
	// of one person.
	changeMinVisitors = 15
	// maxSteady is the most steady values a change names.
	maxSteady = 2
)

// changes returns the source, the page and the country of visitors that moved furthest, less those that worked names.
func changes(visitors *findingsv1.Finding, worked []*annotationsv1.Annotation) []*findingsv1.WeekChange {
	type named struct{ property, value string }
	told := map[named]bool{}
	for _, n := range worked {
		told[named{referrerProperty, n.GetTrafficSource().GetReferrerDomain()}] = true
		told[named{pathProperty, n.GetPageLaunch().GetPath()}] = true
	}
	observed := visitors.GetObserved()
	var out []*findingsv1.WeekChange
	for _, d := range observed.GetDimensions() {
		property := d.GetProperty()
		if property != referrerProperty && property != pathProperty && property != countryProperty {
			continue
		}
		// A finding lists the largest moves first.
		i := slices.IndexFunc(d.GetValues(), func(v *findingsv1.ValueChange) bool {
			return !usual(v) && max(float64(v.GetUserCount()), v.GetBaseline()) >= changeMinVisitors &&
				v.GetValue() != "" && !told[named{property, v.GetValue()}]
		})
		if i < 0 {
			continue
		}
		v := d.GetValues()[i]
		out = append(out, findingsv1.WeekChange_builder{
			Property:          &property,
			Value:             proto.String(v.GetValue()),
			VisitorCount:      proto.Int64(v.GetUserCount()),
			UsualVisitorCount: proto.Float64(v.GetBaseline()),
			SteadyValues:      steady(observed.GetLead(), property, v.GetValue()),
		}.Build())
	}
	slices.SortStableFunc(out, func(a, b *findingsv1.WeekChange) int { return cmp.Compare(distance(b), distance(a)) })
	return out
}

func distance(c *findingsv1.WeekChange) float64 {
	return math.Abs(float64(c.GetVisitorCount()) - c.GetUsualVisitorCount())
}

// steady returns the large values that held steady beside value, which a finding looks for only beside its lead.
func steady(lead *findingsv1.Lead, property, value string) []string {
	if lead.GetProperty() != property || lead.GetValue().GetValue() != value {
		return nil
	}
	var out []string
	for _, c := range lead.GetControls() {
		if c.GetValue() != "" && usual(c) && len(out) < maxSteady {
			out = append(out, c.GetValue())
		}
	}
	return out
}

// usual reports whether as many people had v in the week as usually do.
func usual(v *findingsv1.ValueChange) bool {
	return findings.Usual(v.GetUserCount(), []int64{int64(math.Round(v.GetBaseline()))})
}
