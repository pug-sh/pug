package endpoints

import "time"

// News is what people have yet to hear from pug about an endpoint, "" for nothing.
type News string

const (
	NewsReady      News = "ready"       // it works for the first time, and whoever entered it waits for that
	NewsStopped    News = "stopped"     // it worked, and doesn't any more
	NewsWorksAgain News = "works_again" // after they heard that it had stopped
)

// What people last heard about an endpoint, by email or in Settings. It is "" before the first time.
const (
	toldWorks   = "works"
	toldStopped = "stopped"
)

const (
	// usedWithin is how long before an endpoint stopped somebody has to have used it for its end to be news. It outlasts a
	// weekend, on which a site for work has no visitors.
	usedWithin = 7 * 24 * time.Hour
	// stopsApart keeps an endpoint that comes and goes from sending emails all day.
	stopsApart = 24 * time.Hour
)

// News goes by the endpoint as it is now and by what people last heard. So what couldn't be sent stays news, and what is over
// before anybody heard of it never becomes any. While only some may have heard it, all of them are told again, or told what has
// become of the endpoint since. What only pug can do anything about is no news.
func (e Endpoint) News(now time.Time) News {
	switch e.State(now) {
	case Waiting, Securing:
	case Broken:
		if e.Problem.ours() {
			return ""
		}
		if e.Told == toldStopped && e.Telling {
			return NewsStopped
		}
		// A site that only refuses pug's calls may still let its visitors through, until none has come for a day.
		mayWork := e.Problem == ProblemRefused && now.Sub(e.ProblemTime) < eventsLast
		if e.Told == toldWorks && !mayWork && e.unused(now) < usedWithin && now.Sub(e.StopToldTime) >= stopsApart {
			return NewsStopped
		}
	case Ready, Working, Quiet:
		telling := e.Told == toldWorks && e.Telling
		switch {
		case e.Told == "", telling && e.StopToldTime.IsZero():
			return NewsReady
		case (telling || e.Told == toldStopped) && (e.Problem == "" || e.callsMislead()):
			return NewsWorksAgain
		}
	}
	return ""
}

// unused is how long nobody had used an endpoint when its checks began to fail. If events went on after that, it is how long
// nobody has used it until now.
func (e Endpoint) unused(now time.Time) time.Duration {
	until := e.ProblemTime
	if e.EventTime.After(until) {
		until = now
	}
	return until.Sub(e.EventTime)
}
