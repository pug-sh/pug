package templates

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// GapChecks are what can stop a project's visitors from being counted, for both
// bodies. A project can be a site or an app.
var GapChecks = []string{
	"A new version of your site or app may have left Pug out.",
	"The API key it uses may have been deleted.",
	"The site or app itself may be down.",
}

// InstallGuideURL lists the install guides of every SDK.
const InstallGuideURL = "https://docs.pug.sh/sdks/"

// TrafficGapAlert is what the traffic gap email says about a project whose
// visitors fell far below usual. It lives here for the same reason Brand does.
type TrafficGapAlert struct {
	ProjectName            string
	UsualDailyVisitorCount int64
	// The visitors in each of the last two days, the earlier day first.
	FirstWindowVisitorCount, SecondWindowVisitorCount int64
	// The visitors in each 24 hours up to the end of those two days, the earliest
	// first, and when the first of them starts, in the project's zone. Empty for a
	// note from before pug kept them.
	DailyVisitorCounts []int64
	FirstDay           time.Time
	// When the last half hour with a visitor starts, in the project's zone, and
	// zero for such a note.
	LastVisitorTime time.Time
	// The new version that went out last before the fall: a website's hostname, or
	// an app's version and platform, both of which a stranger can make up. And when
	// pug first saw it, in the project's zone. Empty when pug saw none.
	ReleaseName              string
	ReleaseTime              time.Time
	ChartURL, UnsubscribeURL string
}

// Headline is the email's subject and what both bodies open with. The share is
// rounded down, so it never says 100% while someone still came.
func (a TrafficGapAlert) Headline() string {
	usual, left := 2*a.UsualDailyVisitorCount, a.FirstWindowVisitorCount+a.SecondWindowVisitorCount
	if left == 0 {
		return fmt.Sprintf("No visitors to %s for two days", a.ProjectName)
	}
	return fmt.Sprintf("Visitors to %s are down %d%%", a.ProjectName, 100*(usual-left)/usual)
}

// Summary is what follows the headline, and the preview an inbox shows.
func (a TrafficGapAlert) Summary() string {
	usually := fmt.Sprintf("Usually about %s a day.", Count(a.UsualDailyVisitorCount))
	first, second := a.FirstWindowVisitorCount, a.SecondWindowVisitorCount
	if first == 0 && second == 0 {
		return usually // The headline says there were none.
	}
	before, after := Count(first)+" visitors", Count(second)
	switch first {
	case 0:
		before = "No visitors"
	case 1:
		before = "1 visitor"
	}
	if second == 0 {
		after = "none"
	}
	return fmt.Sprintf("%s one day, %s the next. %s", before, after, usually)
}

// LastVisitor is when the last visitor came, to the half hour, and "" for a note
// that doesn't say. It names the zone, since nothing else in an email does.
func (a TrafficGapAlert) LastVisitor() string {
	if a.LastVisitorTime.IsZero() {
		return ""
	}
	return moment(a.LastVisitorTime)
}

// Released is what follows the name of the version that went out last before the
// fall: when that was.
func (a TrafficGapAlert) Released() string { return ", " + moment(a.ReleaseTime) }

// moment is a time that pug knows to half an hour or less. It names the zone.
func moment(t time.Time) string {
	return t.Format("Mon, Jan 2, around 3:04 PM ") + zoneName(t)
}

// Footer says why someone gets this email.
func (a TrafficGapAlert) Footer() string {
	return fmt.Sprintf("You get an email when visitors to %s fall far below usual.", a.ProjectName)
}

// zoneName is the short name of t's zone, or its offset when it has none.
func zoneName(t time.Time) string {
	name := t.Format("MST")
	if strings.HasPrefix(name, "+") || strings.HasPrefix(name, "-") {
		return t.Format("UTC-07:00")
	}
	return name
}

// Count writes n as a reader expects it, 12,400 for 12400.
func Count(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}
	return fmt.Sprintf("%s,%03d", Count(n/1000), n%1000)
}
