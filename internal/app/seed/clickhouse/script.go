package seed

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Script is the shop's whole story, from the start of its history on: who comes, what they do, and what goes well or wrong. It follows
// from these three, the time and the rules of the visitors' time zones, so whoever plays it writes the same events, with the same ids.
// It needs a project of its own.
type Script struct {
	ProjectID string
	Start     time.Time // see HistoryStart
	Size      float64   // how big the shop is; 1 is the one the demo shows
}

// Part is what happens in a stretch of time. Whoever stores a script stores its parts in order, since of somebody's profile the state
// that was stored last counts.
type Part struct {
	Profiles []LiveProfile // of whom the shop got to know, or something new about; one each, as it stands at the end
	Events   []LiveEvent   // by time
}

// LiveEvent is an event as it is stored.
type LiveEvent struct {
	EventID          string
	DistinctID       string
	SessionID        string
	Kind             string
	OccurTime        time.Time
	AutoProperties   map[string]any
	CustomProperties map[string]any
}

// Stream plays a script from a time on. It isn't safe for concurrent use.
type Stream struct {
	w        *world
	ids      uuid.UUID     // the namespace of the events' ids
	at       time.Time     // everything before it is handed out
	cycle    int           // the one whose visits are worked out
	visits   []visit       // the rest of them, oldest first
	day      time.Time     // the first one whose crawler requests aren't worked out
	events   []event       // from at on, but from visits that have begun
	profiles []LiveProfile // the same of what the shop learns on them
}

// visitTakes is longer than any visit.
const visitTakes = 2 * time.Hour

// From returns a stream that begins at t. It works out a cycle of visits at a time, which takes a second or so. Without the rules of a
// visitor's time zone it fails, since the story would be another one.
func (s *Script) From(t time.Time) (*Stream, error) {
	w, err := newWorld(s)
	if err != nil {
		return nil, err
	}
	begin := t.Add(-visitTakes) // for the events from t on of visits that began before it
	if begin.Before(s.Start) {
		begin = s.Start
	}
	st := &Stream{w: w, ids: uuid.NewSHA1(scriptNamespace, []byte(s.ProjectID)), at: t, cycle: cycleOf(begin), day: utcDay(begin)}
	st.visits = w.visitsIn(begin, cycleStart(st.cycle+1))
	return st, nil
}

// Until returns what happens from the last call's time, or From's, until t.
func (st *Stream) Until(t time.Time) Part {
	for {
		for len(st.visits) > 0 && st.visits[0].at.Before(t) {
			events, profiles := st.play(&st.visits[0])
			st.events, st.profiles = append(st.events, events...), append(st.profiles, profiles...)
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
		st.events = append(st.events, st.crawlers()...)
	}

	events := take(&st.events, st.at, t, func(e event) time.Time { return e.occurTime })
	// By id within a millisecond, so that the order doesn't depend on where the calls' times are.
	slices.SortFunc(events, func(a, b event) int {
		return cmp.Or(a.occurTime.Compare(b.occurTime), strings.Compare(a.eventID, b.eventID))
	})
	profiles := map[string]LiveProfile{}
	for _, p := range take(&st.profiles, st.at, t, func(p LiveProfile) time.Time { return p.UpdateTime }) {
		profiles[p.ID] = p
	}
	st.at = t
	return Part{
		Profiles: slices.SortedFunc(maps.Values(profiles), func(a, b LiveProfile) int {
			return cmp.Or(a.UpdateTime.Compare(b.UpdateTime), strings.Compare(a.ID, b.ID))
		}),
		Events: toLiveEvents(events),
	}
}

func toLiveEvents(sess []event) []LiveEvent {
	out := make([]LiveEvent, len(sess))
	for i, e := range sess {
		out[i] = LiveEvent{
			EventID:          e.eventID,
			DistinctID:       e.distinctID,
			SessionID:        e.sessionID,
			Kind:             e.kind,
			OccurTime:        e.occurTime,
			AutoProperties:   e.autoProperties,
			CustomProperties: e.customProperties,
		}
	}
	return out
}

// take returns those of waiting that are from from on and before until, and leaves the later ones there.
func take[T any](waiting *[]T, from, until time.Time, at func(T) time.Time) (now []T) {
	var later []T
	for _, item := range *waiting {
		switch when := at(item); {
		case !when.Before(until):
			later = append(later, item)
		case !when.Before(from):
			now = append(now, item)
		}
	}
	*waiting = later
	return now
}

// scriptNamespace scopes the ids of a script's events. They are UUIDs of version 5, which no SDK makes.
var scriptNamespace = uuid.MustParse("5f0e8a53-7c0b-4d8c-9a51-2f4f0b7f6c1e")

// id is the one that follows from a name.
func (st *Stream) id(name string) string { return uuid.NewSHA1(st.ids, []byte(name)).String() }

// named gives a session's events the ids that follow from its name.
func (st *Stream) named(session string, events []event) []event {
	sessionID := st.id(session)
	for i := range events {
		events[i].eventID, events[i].sessionID = st.id(fmt.Sprintf("%s/%d", session, i)), sessionID
	}
	return events
}

// play is the events of v, with now and then a robot's that comes at the same time, and what the shop learns about whoever makes v.
func (st *Stream) play(v *visit) ([]event, []LiveProfile) {
	name := fmt.Sprintf("%d/%d/%d", v.day, v.place, v.n)
	events := st.named(name, st.w.session(v, &userMemory{}))
	profiles := st.w.profiles(v, events)
	if r := source(forRobot, v.day, v.place, v.n); r.Float64() < 0.03 {
		events = append(events, st.named(name+"/robot", crawl(r, st.w.shelf(v.at), v.at))...)
	}
	return events, profiles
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
		userID: p.id(), member: v.member, prof: *v.device, start: v.at, mem: mem,
		r: source(forVisit, v.day, v.place, v.n), shop: w.shelf(v.at), appVersion: v.version, slowStart: v.justUpdated,
	}
	return st.play(steps, props)
}

// profiles is what the shop writes down about whoever makes v: once when it gets to know them, and once more when they join the Club.
// events are v's own.
func (w *world) profiles(v *visit, events []event) (out []LiveProfile) {
	joined := timeOf(events, "subscription_started")
	if v.known == nil || v.known.n < v.n && joined.IsZero() {
		return nil
	}
	first := events
	if v.known.n < v.n {
		first = w.session(v.known, &userMemory{})
	}
	since := timeOf(first, "signup")
	if since.IsZero() {
		since = v.known.at // they had signed up before the history began
	}
	p := w.person(v.day, v.place)
	add := func(at time.Time, member bool) {
		props := dogProfile(source(forProfile, v.day, v.place, 0), v.place, p.geo.city, p.geo.country, member)
		out = append(out, LiveProfile{
			ID: p.id(), ExternalID: strings.Replace(p.id(), "user-", "cust_", 1), Properties: props, CreateTime: since, UpdateTime: at,
		})
	}
	if v.known.n == v.n {
		add(since, v.member)
	}
	if !joined.IsZero() {
		add(joined, true)
	}
	return out
}

// timeOf is when the first event of a kind is, or the zero time if there is none.
func timeOf(events []event, kind string) time.Time {
	for _, e := range events {
		if e.kind == kind {
			return e.occurTime
		}
	}
	return time.Time{}
}

// crawlers is the crawler requests of st's next day.
func (st *Stream) crawlers() []event {
	s := st.w.script
	events := crawlerRequests(s.ProjectID, st.day, func(c *demoCrawler, hour time.Time) float64 {
		shoppers := hourShape[hour.Hour()] * weekShape[hour.Weekday()]
		return s.Size * c.requests(hour, shoppers*aiGrowth(hour, s.Start.Add(aiGrowsFor)))
	})
	for i := range events {
		events[i].eventID = st.id(fmt.Sprintf("crawlers/%d/%d", dayOf(st.day), i))
		events[i].occurTime = events[i].occurTime.Truncate(time.Millisecond)
	}
	return events
}
