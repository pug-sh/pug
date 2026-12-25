package templates

import (
	"fmt"
	"math"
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
	VisitorCount        int64 // since Since
	// When the surge started and when it was counted, in the project's zone.
	Since, AsOf        time.Time
	UsualDailyVisitors float64 // the domain's own
	// The page most of them landed on, "" while none has enough visitors to be
	// named, and how many of them did.
	LandingPath              string
	LandingVisitorCount      int64
	ChartURL, UnsubscribeURL string
}

// Headline is the email's subject and what both bodies open with.
func (a TrafficSourceAlert) Headline() string {
	return a.Domain + a.sending()
}

// sending is the headline after the domain, which the HTML body links.
func (a TrafficSourceAlert) sending() string {
	return " is sending visitors to " + a.ProjectName
}

// Summary is what follows the headline, and the preview an inbox shows. It names
// the day only when the surge started on another one.
func (a TrafficSourceAlert) Summary() string {
	layout := "3:04 PM "
	if a.Since.Format(time.DateOnly) != a.AsOf.Format(time.DateOnly) {
		layout = "Mon " + layout
	}
	usually := "none"
	switch {
	case a.UsualDailyVisitors >= 1:
		usually = fmt.Sprintf("about %s a day", Count(int64(math.Round(a.UsualDailyVisitors))))
	case a.UsualDailyVisitors > 0:
		usually = "under 1 a day"
	}
	return fmt.Sprintf("%s since %s%s. Usually %s.", Count(a.VisitorCount), a.Since.Format(layout), zoneName(a.Since), usually)
}

// LandingLead is what comes before the landing page's path, and "" when there is
// no page to name.
func (a TrafficSourceAlert) LandingLead() string {
	switch {
	case a.LandingPath == "":
		return ""
	case 2*a.LandingVisitorCount > a.VisitorCount:
		return "Most of them landed on"
	default:
		return "Top landing page:"
	}
}

// Footer says why someone gets this email.
func (a TrafficSourceAlert) Footer() string {
	return fmt.Sprintf("You get an email when a source sends %s far more visitors than usual.", a.ProjectName)
}
