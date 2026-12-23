package templates

import "fmt"

// TrafficGapAlert is what the traffic gap email says about a project whose
// visitors fell far below usual. It lives here for the same reason Brand does.
type TrafficGapAlert struct {
	ProjectName            string
	UsualDailyVisitorCount int64
	// The visitors in each of the last two days, the earlier day first.
	FirstWindowVisitorCount, SecondWindowVisitorCount int64
	ChartURL, UnsubscribeURL                          string
}

// Summary is what both bodies open with, and the preview an inbox shows. With no
// visitors on either day, as when tracking broke, it says so in words.
func (a TrafficGapAlert) Summary() string {
	visitors := "no visitors"
	if a.FirstWindowVisitorCount != 0 || a.SecondWindowVisitorCount != 0 {
		visitors = fmt.Sprintf("%d and %d visitors", a.FirstWindowVisitorCount, a.SecondWindowVisitorCount)
	}
	return fmt.Sprintf("%s had %s over the last two days. It usually has about %d a day.",
		a.ProjectName, visitors, a.UsualDailyVisitorCount)
}
