package templates

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// SourceSteps are what someone can do while a source sends visitors, for both
// bodies.
var SourceSteps = []string{
	"Find the post or link that sent them, and answer questions there.",
	"Open the page they land on and check that it works.",
	"Make the next step easy to find, such as signing up.",
}

// TrafficSourceAlert is what the traffic source email says: that a referrer
// domain is sending a project far more visitors than usual. The domain and the
// path come from events, which a stranger can make up.
type TrafficSourceAlert struct {
	ProjectName, Domain string
	VisitorCount        int64 // from Since to AsOf
	// When the surge started and until when pug counted it, in the project's zone.
	Since, AsOf        time.Time
	UsualDailyVisitors float64 // the domain's own
	DayCount           int32   // the calendar days from Since to AsOf
	// The page most of them landed on, "" while none has enough visitors to be
	// named, and how many of them did on that page's busiest day.
	LandingPath         string
	LandingVisitorCount int64
	// How many of them reached each of the project's goals so far. For a project
	// that has none, NextStepVisitorCount is how many took a next step.
	Goals                    []GoalCount
	NextStepVisitorCount     int64
	Chart                    SourceChart // empty for a note from before pug kept one
	ChartURL, UnsubscribeURL string
}

// GoalCount is one of a project's goals, and how many visitors reached it.
type GoalCount struct {
	Name         string
	VisitorCount int64
}

// Subject has no number, since the visitors go on coming. The preview, which an
// inbox shows beside it, says how many came so far.
func (a TrafficSourceAlert) Subject() string {
	return fmt.Sprintf("%s is sending visitors to %s", a.Domain, a.ProjectName)
}

// Preview is what an inbox shows beside the subject.
func (a TrafficSourceAlert) Preview() string {
	return fmt.Sprintf("%s %s. Usually %s.", Count(a.VisitorCount), a.took(), a.usual())
}

// Headline is what both bodies open with.
func (a TrafficSourceAlert) Headline() string {
	return a.visitorsFrom() + a.Domain + " " + a.took()
}

// visitorsFrom is the headline before the domain, which the HTML body links.
func (a TrafficSourceAlert) visitorsFrom() string {
	return Count(a.VisitorCount) + " visitors from "
}

// took is how long the visitors have come for, as "in 2 hours".
func (a TrafficSourceAlert) took() string {
	switch minutes := int(math.Round(a.AsOf.Sub(a.Since).Minutes())); {
	case minutes <= 1:
		return "in a minute"
	case minutes < 60:
		return fmt.Sprintf("in %d minutes", minutes)
	case minutes < 90:
		return "in an hour"
	default:
		return fmt.Sprintf("in %d hours", (minutes+30)/60)
	}
}

// oneLine keeps s in one line, as "in 2 hours" at the end of a headline.
func oneLine(s string) string { return strings.ReplaceAll(s, " ", "\u00a0") }

// usual is how many visitors the domain sends on a usual day.
func (a TrafficSourceAlert) usual() string {
	switch {
	case a.UsualDailyVisitors >= 1:
		return fmt.Sprintf("about %s a day", Count(int64(math.Round(a.UsualDailyVisitors))))
	case a.UsualDailyVisitors > 0:
		return "under 1 a day"
	}
	return "none"
}

// Lead is what follows the headline.
func (a TrafficSourceAlert) Lead() string {
	return fmt.Sprintf("On %s, since %s %s. Usually it sends %s.", a.ProjectName, a.clock(a.Since), zoneName(a.Since), a.usual())
}

// clock is the time of t, with its weekday when that isn't AsOf's.
func (a TrafficSourceAlert) clock(t time.Time) string {
	if t.Format(time.DateOnly) != a.AsOf.Format(time.DateOnly) {
		return t.Format("Mon 3:04 PM")
	}
	return t.Format("3:04 PM")
}

// SourceRow is one thing a source's visitors did so far, and how many of them.
type SourceRow struct {
	// Path is a page's, which comes after Name and a space. Most rows have none.
	Name, Path, Number string
}

// SoFar is what the visitors did until AsOf. It leaves out what nobody did yet,
// since most of them may still.
func (a TrafficSourceAlert) SoFar() []SourceRow {
	var rows []SourceRow
	if a.LandingPath != "" {
		number := a.ofAll(a.LandingVisitorCount)
		if a.DayCount > 1 {
			number = "at least " + Count(a.LandingVisitorCount) // those of one day alone
		}
		rows = append(rows, SourceRow{Name: "Landed on", Path: a.LandingPath, Number: number})
	}
	for _, g := range a.Goals {
		if g.VisitorCount > 0 {
			rows = append(rows, SourceRow{Name: g.Name, Number: a.ofAll(g.VisitorCount)})
		}
	}
	if a.NextStepVisitorCount > 0 {
		rows = append(rows, SourceRow{Name: "Took a next step", Number: a.ofAll(a.NextStepVisitorCount)})
	}
	return rows
}

// ofAll is n of the visitors. The two can be counted apart, so n can be a few more
// than all of them, and then it stands alone.
func (a TrafficSourceAlert) ofAll(n int64) string {
	if n > a.VisitorCount {
		return Count(n)
	}
	return Count(n) + " of " + Count(a.VisitorCount)
}

// Footer says why someone gets this email.
func (a TrafficSourceAlert) Footer() string {
	return fmt.Sprintf("You get an email when a source sends %s far more visitors than usual.", a.ProjectName)
}
