package seed

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Script is the shop's whole story, from the start of its history on: who comes, what they do, and what goes well or wrong. It follows
// from these three and the time alone, so whoever plays it writes the same events, with the same ids.
type Script struct {
	ProjectID string
	Start     time.Time // see HistoryStart
	Size      float64   // how big the shop is; 1 is the one the demo shows
}

// Part is what happens in a stretch of time.
type Part struct {
	Profiles []LiveProfile // of whom the shop got to know, or something new about; one each, as it stands at the end
	Events   []LiveEvent   // by time
}

// Stream plays a script from a time on. It isn't safe for concurrent use.
type Stream struct {
	w       *world
	ids     uuid.UUID // the namespace of the events' ids
	at      time.Time // everything before it is handed out
	cycle   int       // the one whose visits are worked out
	visits  []visit   // the rest of them, oldest first
	day     time.Time // the first one whose crawler requests aren't worked out
	waiting []event   // from at on, but from visits that have begun
}

// visitTakes is longer than any visit.
const visitTakes = 2 * time.Hour

// From returns a stream that begins at t. It works out a cycle of visits at a time, which takes a second or so.
func (s *Script) From(ctx context.Context, t time.Time) *Stream {
	begin := t.Add(-visitTakes) // for the events from t on of visits that began before it
	if begin.Before(s.Start) {
		begin = s.Start
	}
	st := &Stream{w: newWorld(ctx, s), ids: uuid.NewSHA1(scriptNamespace, []byte(s.ProjectID)), at: t, cycle: cycleOf(begin), day: utcDay(begin)}
	st.visits = st.w.visitsIn(begin, cycleStart(st.cycle+1))
	return st
}

// Until returns what happens from the last call's time, or From's, until t.
func (st *Stream) Until(t time.Time) Part {
	profiles := map[string]LiveProfile{}
	for {
		for len(st.visits) > 0 && st.visits[0].at.Before(t) {
			v := &st.visits[0]
			st.waiting = append(st.waiting, st.play(v)...)
			if !v.known.IsZero() && !v.at.Before(st.at) {
				p := v.profile(st.w.person(v.day, v.place))
				profiles[p.ID] = p
			}
			st.visits = st.visits[1:]
		}
		next := cycleStart(st.cycle + 1)
		if !next.Before(t) {
			break
		}
		st.cycle++
		st.visits = st.w.visitsIn(next, cycleStart(st.cycle+1))
	}
	for ; st.day.Before(t); st.day = st.day.Add(oneDay) {
		st.waiting = append(st.waiting, st.crawlers()...)
	}

	var now, later []event
	for _, e := range st.waiting {
		switch {
		case !e.occurTime.Before(t):
			later = append(later, e)
		case !e.occurTime.Before(st.at):
			now = append(now, e)
		}
	}
	// By id within a millisecond, so that the order doesn't depend on where the calls' times are.
	slices.SortFunc(now, func(a, b event) int {
		return cmp.Or(a.occurTime.Compare(b.occurTime), strings.Compare(a.eventID, b.eventID))
	})
	st.at, st.waiting = t, later
	return Part{
		Profiles: slices.SortedFunc(maps.Values(profiles), func(a, b LiveProfile) int {
			return cmp.Or(a.UpdateTime.Compare(b.UpdateTime), strings.Compare(a.ID, b.ID))
		}),
		Events: toLiveEvents(now),
	}
}

// scriptNamespace scopes the ids of a script's events, which are UUIDs of version 5. Nobody else's in a demo are.
var scriptNamespace = uuid.MustParse("5f0e8a53-7c0b-4d8c-9a51-2f4f0b7f6c1e")

// named gives a session's events the ids that follow from its name.
func (st *Stream) named(session string, events []event) []event {
	sessionID := uuid.NewSHA1(st.ids, []byte(session)).String()
	for i := range events {
		events[i].eventID, events[i].sessionID = uuid.NewSHA1(st.ids, fmt.Appendf(nil, "%s/%d", session, i)).String(), sessionID
	}
	return events
}

// play is the events of v, and now and then a robot's that comes at the same time.
func (st *Stream) play(v *visit) []event {
	name := fmt.Sprintf("%d/%d/%d", v.day, v.place, v.n)
	events := st.named(name, st.w.session(v, &userMemory{}))
	if r := source(forRobot, v.day, v.place, v.n); r.Float64() < 0.03 {
		events = append(events, st.named(name+"/robot", crawl(r, st.w.shelf(v.at), v.at))...)
	}
	return events
}

// session is v's events, without ids. mem is what the visits that v comes of left behind.
func (w *world) session(v *visit, mem *userMemory) []event {
	if v.earlier != nil {
		w.session(v.earlier, mem)
	}
	p := w.person(v.day, v.place)
	own := source(forDevice, v.day, v.place, 0) // so that somebody has the same phone in the same place each time
	props := placeProps(own, *p.geo)
	maps.Copy(props, deviceProps(own, *v.device, p.geo.locale))
	if v.version != "" {
		props["$appVersion"] = v.version
	}
	if v.from != nil {
		props["$referrerCandidate"] = v.from.referrer
		for name, value := range map[string]string{
			"$utmSource": v.from.source, "$utmMedium": v.from.medium, "$utmCampaign": v.campaign, "$utmTerm": v.from.term, "$utmContent": v.from.content,
		} {
			if value != "" {
				props[name] = value
			}
		}
	}
	steps := v.steps
	if v.landing != (step{}) {
		steps = append([]step{v.landing}, steps[1:]...)
	}
	st := &sessionState{
		user: &userProfile{id: p.id(), geo: *p.geo, member: v.member}, prof: *v.device, start: v.at, mem: mem,
		r: source(forVisit, v.day, v.place, v.n), shop: w.shelf(v.at), appVersion: v.version, slowStart: v.justUpdated, thrifty: true,
	}
	return st.play(steps, props)
}

// profile is p's as it stands after v.
func (v *visit) profile(p *person) LiveProfile {
	member := v.member || does(v.steps, "subscription_started")
	props, _ := DogProfile(source(forProfile, v.day, v.place, 0), v.place, p.geo.city, p.geo.country, member)
	return LiveProfile{
		ID: p.id(), ExternalID: strings.Replace(p.id(), "user-", "cust_", 1), Properties: props, CreateTime: v.known, UpdateTime: v.at,
	}
}

// crawlers is the crawler requests of st's next day.
func (st *Stream) crawlers() []event {
	s := st.w.script
	events := crawlerRequests(s.ProjectID, st.day, st.day.Add(oneDay), func(c *demoCrawler, hour time.Time) float64 {
		shoppers := hourShape[hour.Hour()] * weekShape[hour.Weekday()]
		return s.Size * c.requests(hour, shoppers*aiGrowth(hour, s.Start.Add(aiGrowsFor)))
	})
	for i := range events {
		events[i].occurTime = events[i].occurTime.Truncate(time.Millisecond)
	}
	return events
}
