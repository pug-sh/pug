package endpoints

import "time"

// Problem is what pug's own call to a proxy found. "" is the right answer.
type Problem string

const (
	ProblemUnreachable Problem = "unreachable"  // nobody answered
	ProblemRefused     Problem = "refused"      // the site refused the call, as its bot protection may
	ProblemOtherAnswer Problem = "other_answer" // the site answered, and not the proxy
	ProblemOtherPug    Problem = "other_pug"    // it leads to another pug
	ProblemNoVisitor   Problem = "no_visitor"   // it doesn't say who the visitor is
)

// certain reports whether pug itself said it, so that one call is enough and no event speaks against it.
func (p Problem) certain() bool { return p == ProblemOtherPug || p == ProblemNoVisitor }

const (
	// eventsLast is how long an event proves that a proxy works.
	eventsLast = 24 * time.Hour
	// failuresInARow is how many calls have to fail before a proxy that worked counts as broken.
	failuresInARow = 3
)

// State is how a proxy is doing.
type State int

const (
	Waiting State = iota + 1 // neither a call of pug's nor an event has come through it
	Ready                    // pug's calls come through, and no event has
	Working                  // an event came through in the last day
	Quiet                    // events came through, but none for a day
	Broken                   // it worked, and doesn't since ProblemTime
)

// State goes by events before calls: a site can refuse pug's calls and still let every visitor through.
func (e Endpoint) State(now time.Time) State {
	if e.AnswerTime.IsZero() && e.EventTime.IsZero() {
		return Waiting
	}
	stopped := e.ProblemCount >= failuresInARow && !e.AnswerTime.IsZero() && e.EventTime.Before(e.ProblemTime)
	switch {
	case e.Problem.certain() || stopped:
		return Broken
	case e.EventTime.IsZero():
		return Ready
	case now.Sub(e.EventTime) < eventsLast:
		return Working
	}
	return Quiet
}
