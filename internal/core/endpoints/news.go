package endpoints

import "time"

// News is what people have yet to hear from pug about a proxy, "" for nothing.
type News string

const (
	NewsReady      News = "ready"       // it works for the first time, and whoever entered it waits for that
	NewsStopped    News = "stopped"     // it worked, and doesn't any more
	NewsWorksAgain News = "works_again" // after they heard that it had stopped
)

// What people last heard about a proxy, by email or in Settings. It is "" before the first time.
const (
	toldWorks   = "works"
	toldStopped = "stopped"
)

const (
	// usedWithin is how long before a proxy stopped somebody has to have used it for its end to be news. It outlasts a
	// weekend, on which a site for work has no visitors.
	usedWithin = 7 * 24 * time.Hour
	// stopsApart keeps a proxy that comes and goes from sending emails all day.
	stopsApart = 24 * time.Hour
)

// News goes by the proxy as it is now and by what people last heard. So what couldn't be sent stays news, and what is over
// before anybody heard of it never becomes any.
func (e Endpoint) News(now time.Time) News {
	switch e.State(now) {
	case Waiting:
	case Broken:
		// A site that only refuses pug's calls may still let its visitors through, until none has come for a day.
		mayWork := e.Problem == ProblemRefused && now.Sub(e.ProblemTime) < eventsLast
		if e.Told == toldWorks && !mayWork && e.ProblemTime.Sub(e.EventTime) < usedWithin && now.Sub(e.StopToldTime) >= stopsApart {
			return NewsStopped
		}
	case Ready, Working, Quiet:
		switch {
		case e.Told == "":
			return NewsReady
		case e.Told == toldStopped && (e.Problem == "" || e.callsMislead()):
			return NewsWorksAgain
		}
	}
	return ""
}
