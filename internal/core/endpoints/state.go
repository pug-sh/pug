package endpoints

import "time"

// Problem is what pug's own call to a proxy or a name found. "" is the right answer.
type Problem string

const (
	ProblemUnreachable Problem = "unreachable"  // nobody answered
	ProblemRefused     Problem = "refused"      // the site refused the call, as its bot protection may
	ProblemOtherAnswer Problem = "other_answer" // the site answered, and not the proxy
	ProblemOtherPug    Problem = "other_pug"    // it leads to another pug
	ProblemNoVisitor   Problem = "no_visitor"   // it doesn't say who the visitor is
	// Names have these too.
	ProblemNoRecord    Problem = "no_record"    // its DNS record isn't there
	ProblemOtherTarget Problem = "other_target" // the record leads elsewhere
	ProblemProxied     Problem = "proxied"      // Cloudflare's proxy is on for the record, and hides where it leads
	ProblemCertificate Problem = "certificate"  // it has no certificate yet
	ProblemCAA         Problem = "caa"          // the domain's CAA records forbid the certificate
	ProblemNameRefused Problem = "name_refused" // Cloudflare doesn't take the name
	ProblemInternal    Problem = "internal"     // the record is right, Cloudflare has the name, and pug still doesn't answer there
)

// certain reports whether pug itself said it, so that one call is enough and no event speaks against it.
func (p Problem) certain() bool { return p == ProblemOtherPug || p == ProblemNoVisitor }

// inDNS reports whether the name's record is what is wrong.
func (p Problem) inDNS() bool {
	return p == ProblemNoRecord || p == ProblemOtherTarget || p == ProblemProxied
}

// ours reports whether nobody but pug, or Cloudflare for it, can do anything about a name.
func (p Problem) ours() bool { return p == ProblemInternal || p == ProblemCertificate }

const (
	// eventsLast is how long an event proves that a proxy works.
	eventsLast = 24 * time.Hour
	// failuresInARow is how many calls have to fail before a proxy that worked counts as broken, and failuresLast how long
	// they have to go on, or somebody who asks for a call again and again would break it within seconds.
	failuresInARow = 3
	failuresLast   = 8 * time.Minute
)

// State is how an endpoint is doing.
type State int

const (
	Waiting  State = iota + 1 // neither a call of pug's nor an event has come through it
	Ready                     // pug's calls come through, and no event has
	Working                   // an event came through in the last day
	Quiet                     // events came through, but none for a day
	Broken                    // it worked, and doesn't since ProblemTime
	Securing                  // a name whose record is right, and that can't be reached yet
)

// works reports whether an endpoint works as far as pug knows, which Settings then says.
func (e Endpoint) works(now time.Time) bool {
	state := e.State(now)
	return state == Ready || state == Working || state == Quiet
}

// callsMislead reports whether events still came a day after pug's calls began to fail, so that only the calls don't get
// through. Before that, the events may be from visitors who still find a site at the place from which it moved.
func (e Endpoint) callsMislead() bool { return e.EventTime.Sub(e.ProblemTime) >= eventsLast }

// eventsMislead reports whether events say nothing about a name whose record has changed: visitors who remember the old one go
// on sending them for a while. If no check ever got an answer, the old one may never have been right either: another org's may be
// there, by which this one's events come too.
func (e Endpoint) eventsMislead() bool {
	return e.Problem.inDNS() && !e.AnswerTime.IsZero() && !e.callsMislead()
}

// failsAnew reports whether found, which a check finds now, has nothing to do with what the checks before found: a name's record
// is wrong, and events had shown until now that only pug's calls failed.
func (e Endpoint) failsAnew(found Problem, now time.Time) bool {
	return found.inDNS() && !e.Problem.inDNS() && e.works(now) && e.EventTime.After(e.ProblemTime)
}

// givenUp reports whether pug gives a name up: it has failed for so long, its record is wrong, and nobody has come by it
// either, as they still might if only pug can't see the right record. StartEdgeNameDrop goes by the same.
func (e Endpoint) givenUp(now time.Time) bool {
	isWrong := e.Problem == ProblemNoRecord || e.Problem == ProblemOtherTarget
	return isWrong && now.Sub(e.ProblemTime) >= givenUpAfter && now.Sub(e.EventTime) >= givenUpAfter
}

// State goes by events before calls: a site can refuse pug's calls and still let every visitor through.
func (e Endpoint) State(now time.Time) State {
	if e.AnswerTime.IsZero() && e.EventTime.IsZero() {
		if e.isName() && e.Problem != "" && !e.Problem.inDNS() {
			return Securing
		}
		return Waiting
	}
	// Pug sees a name's record without a call. Calls that never got through say nothing.
	failing := e.ProblemCount >= failuresInARow && now.Sub(e.ProblemTime) >= failuresLast && (!e.AnswerTime.IsZero() || e.Problem.inDNS())
	switch {
	case e.Problem.certain() || failing && (e.EventTime.Before(e.ProblemTime) || e.eventsMislead()):
		return Broken
	case e.EventTime.IsZero():
		return Ready
	case now.Sub(e.EventTime) < eventsLast:
		return Working
	case failing && !e.callsMislead():
		return Broken
	}
	return Quiet
}
