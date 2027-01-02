package ideas

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/goals"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

const (
	// mostTold is how many steps of a visit are told.
	mostTold = 4
	// sameMoment is how soon after a button its event or the page it opens comes, and how near to a page its event is, before
	// it or after it. What is further apart belongs together only by chance.
	sameMoment = time.Second
	// enoughPeople is how many people it takes to say that nearly everybody does something.
	enoughPeople = 10
)

// These match what doesn't say what somebody did.
const (
	// signingIn matches the words of signing in or out, as goals.InWords has them. It only leads to what somebody wanted.
	signingIn = `(?i)(` + goals.SigningWords + `|\botp\b|\b(signed|logged) (in|out)\b)`
	// onlyAnswers matches the whole text of a button that only answers a question or goes on, or that has no word at all.
	onlyAnswers = `(?i)^[^\pL]*(\pL|ok(ay)?|got it|continue|next|previous|back|close|cancel(led)?|done|confirm|yes|no|` +
		`(accept|allow|reject|decline)( all)?( cookies)?|(i )?agree|dismiss|skip|more|menu|home|am|pm)?[^\pL]*$`
	// cookieBanner matches the id or the classes of a button in a cookie banner, in any language.
	cookieBanner = `(?i)cookie|consent|gdpr|onetrust|didomi|\bcky-|cmplz|iubenda|osano|axeptio|\bcc-|brlbs|tarteaucitron|hs-eu|shopify-pc`
)

var isSigningIn, isOnlyAnswer = regexp.MustCompile(signingIn), regexp.MustCompile(onlyAnswers)

// thing is something people do: an event of a kind, or one with a property's value of its own, such as a page's path.
type thing struct{ kind, property, value string }

// home says nothing of what somebody wanted, unless they landed on it.
var home = thing{"page_view", "$pathname", "/"}

// isEvent is false for what every site or app sends of itself: its pages, its screens and its buttons.
func (t thing) isEvent() bool {
	return t.kind != "click" && !slices.Contains(arrivalKinds, t.kind)
}

// saysWhat reports whether one can read from it what somebody did.
func (t thing) saysWhat() bool {
	name := t.value
	switch {
	case t.isEvent():
		name = t.kind
	case !readable(name), t.kind == "click" && isOnlyAnswer.MatchString(name):
		return false
	}
	return !isSigningIn.MatchString(goals.InWords(name))
}

// address matches an email address anywhere in a text, also as a URL has it. It is the app's rule, which offers no such value
// for an event.
var address = regexp.MustCompile(`[^\s/@](@|%40)[^\s/@]{1,255}\.\p{L}{2}`)

// readable reports whether a value can name something: it isn't blank, it can be sent, and it holds no email address.
func readable(value string) bool {
	return strings.TrimSpace(value) != "" && utf8.ValidString(value) && !address.MatchString(value)
}

// moment is when somebody did a thing, in Unix milliseconds.
type moment struct {
	thing
	origin
	at   int64
	term string // what they searched for
}

// origin is which visit an event was on, and what it says of how somebody came. session is "" when it knows no visit, as an
// event that a server sent.
type origin struct{ session, channel, referrer, source, campaign string }

// visit is what somebody did on one visit of a day, which is in order: on the last one, or else on the first. Only one is
// told, since whoever opens it from there sees nothing of the others. What a server sent in the middle of it belongs to it.
// When it isn't known which visit it was, it is all of the day.
func visit(day []moment, last bool) []moment {
	i := 0
	if last {
		i = len(day) - 1
		for i > 0 && day[i].session == "" {
			i--
		}
	}
	if len(day) == 0 || day[i].session == "" {
		return day
	}
	session := day[i].session
	onIt := func(m moment) bool { return m.session == session }
	from, to := slices.IndexFunc(day, onIt), len(day)
	for !last && !onIt(day[to-1]) {
		to--
	}
	return slices.DeleteFunc(day[from:to], func(m moment) bool { return m.session != "" && !onIt(m) })
}

// habits is how many of some people did each thing.
type habits struct {
	people int
	did    map[thing]int
}

// nearlyAll reports whether more than 9 in 10 did it.
func (h habits) nearlyAll(t thing) bool { return h.people >= enoughPeople && 10*h.did[t] > 9*h.people }

// apart is how far a thing tells people apart: the most when half of them did it, and nothing when all or none did.
func (h habits) apart(t thing) int { return h.did[t] * (h.people - h.did[t]) }

// tell is what somebody did on a visit, in at most mostTold steps in the order they first did them: what tells them most
// from others, and events before pages, screens and buttons. The visit is in order. It counts until they reached the
// outcome, or to its end when reached is 0. Each step is there once, with how many times they did it. These are left out:
// where they landed, what nearly all others do too, and what another step or the outcome says as well, since it came at the
// same moment each time. An event says more than the button before it or the page beside it, and a button more than the
// page it opens.
func tell(visit []moment, landing thing, reached int64, others habits) []*ideasv1.Step {
	type deeds struct {
		thing
		first  int // its place among them
		times  []int64
		term   string
		sought int // how many different terms in a row
	}
	var done []*deeds
	var events, buttons []int64 // when there was one, in order
	for i, m := range visit {
		if reached != 0 && m.at >= reached {
			break
		}
		n := slices.IndexFunc(done, func(d *deeds) bool { return d.thing == m.thing })
		if n < 0 {
			if m.thing == landing || m.thing == home || others.nearlyAll(m.thing) || !m.saysWhat() {
				continue
			}
			n = len(done)
			done = append(done, &deeds{thing: m.thing, first: i})
		}
		d := done[n]
		if len(d.times) == 0 || d.term != m.term {
			d.term, d.sought = m.term, d.sought+1
		}
		d.times = append(d.times, m.at)
		switch {
		case m.isEvent():
			events = append(events, m.at)
		case m.kind == "click":
			buttons = append(buttons, m.at)
		}
	}

	near := sameMoment.Milliseconds()
	within := func(times []int64, from, to int64) bool {
		i, _ := slices.BinarySearch(times, from)
		return i < len(times) && times[i] <= to
	}
	said := func(t thing, at int64) bool {
		switch {
		case reached != 0 && reached-at <= near:
			return true
		case t.isEvent():
			return false
		case within(events, at, at+near):
			return true
		default:
			return t.kind != "click" && (within(events, at-near, at) || within(buttons, at-near, at))
		}
	}
	done = slices.DeleteFunc(done, func(d *deeds) bool {
		return !slices.ContainsFunc(d.times, func(at int64) bool { return !said(d.thing, at) })
	})
	slices.SortStableFunc(done, func(a, b *deeds) int {
		if a.isEvent() != b.isEvent() {
			if a.isEvent() {
				return -1
			}
			return 1
		}
		return cmp.Compare(others.apart(b.thing), others.apart(a.thing))
	})
	done = done[:min(len(done), mostTold)]
	slices.SortFunc(done, func(a, b *deeds) int { return cmp.Compare(a.first, b.first) })

	steps := make([]*ideasv1.Step, len(done))
	for i, d := range done {
		event := goals.EventFor(d.kind, d.property, d.value)
		if d.sought == 1 && readable(d.term) {
			event = goals.EventFor(d.kind, "query", d.term)
		}
		steps[i] = ideasv1.Step_builder{
			Event: event, Count: proto.Int32(int32(len(d.times))), FirstTime: timestamppb.New(time.UnixMilli(d.times[0])),
		}.Build()
	}
	return steps
}
