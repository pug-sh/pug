package ideas

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/cookieless"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

const (
	// perPage is how many people a page has unless somebody asks for another number.
	perPage = 4
	// mostShown is how many people all pages have together.
	mostShown = 40
	// mostLookedAt is how many people are looked at to find them, and how many others say what nearly everybody does.
	mostLookedAt = 200
	// mostIDs is how many ids somebody has at most. Who has more is an account that many people use.
	mostIDs = 100
	// mostOfAVisit is how many events of a visit are read, from its first one on.
	mostOfAVisit = 2000
	// recentArrivals is how many arrivals the others of an event are picked from, and recently how old those are at most.
	recentArrivals = 200_000
	recently       = 28 * day
	// lookups is how many people are looked up at once.
	lookups = 4
)

// silent are kinds that say nothing of what somebody did, beside goals.NotSuggested: what a player does by itself after it
// was started, what comes from others, and what goes wrong.
var silent = []string{
	"video_play", "video_pause", "video_seeked", "audio_play", "audio_pause", "audio_seeked",
	"chat_typing_started", "chat_typing_stopped", "chat_message_received", "chat_message_read", "chat_message_failed",
	"recommendation_viewed", "ad_spend", "error_occurred",
}

// people finds a person by an id of theirs, as *profiles.Service does.
type people interface {
	GetByID(ctx context.Context, projectID, id string, includeBots bool) (profiles.Profile, error)
}

// Journeys shows a few people who got to an outcome, each with what they did before. It stores nothing.
type Journeys struct {
	service *Service
	people  people
}

// NewJourneys reads with service, and has people say who somebody is.
func NewJourneys(service *Service, people people) *Journeys {
	return &Journeys{service: service, people: people}
}

// List is a page of those who got to an outcome in the last 90 days, and the next page's token, which is "" when there is
// nobody else. token is "" for the first page, and size 0 for one of perPage. All pages show the list as it was at the first
// one's now, for a day. Nobody who has been deleted is on any. It returns an InvalidEventError for an event that is too long.
func (j *Journeys) List(ctx context.Context, projectID, timezone string, outcome *ideasv1.Outcome, size int, token string, now time.Time) ([]*ideasv1.Journey, string, error) {
	if _, err := encode(outcome, "outcome"); err != nil {
		return nil, "", err
	}
	asked, next := resume(token, now)
	found, err := j.service.journeys(ctx, projectID, outcome, byClock(ctx, projectID, timezone, asked))
	if err != nil {
		return nil, "", err
	}
	var page []*ideasv1.Journey
	for size = cmp.Or(size, perPage); len(page) < size && next < len(found); {
		some := found[next:min(next+size-len(page), len(found))]
		next += len(some)
		if err := j.lookUp(ctx, projectID, some); err != nil {
			return nil, "", broken(ctx, err)
		}
		for _, p := range some {
			if p.journey.HasProfile() {
				page = append(page, p.journey)
			}
		}
	}
	if next >= len(found) {
		return page, "", nil
	}
	return page, fmt.Sprintf("%d_%d", asked.Unix(), next), nil
}

// resume is when the first page was asked for, and where in the list the one that token leads to begins. After a day it goes
// on in the list as it is by then.
func resume(token string, now time.Time) (asked time.Time, next int) {
	now = now.Truncate(time.Second) // as a token has it
	var at int64
	if _, err := fmt.Sscanf(token, "%d_%d", &at, &next); err != nil {
		return now, 0
	}
	if asked = time.Unix(at, 0); asked.After(now) || now.Sub(asked) > day {
		asked = now
	}
	return asked, next
}

// lookUp adds to each journey whose it is, unless they have been deleted.
func (j *Journeys) lookUp(ctx context.Context, projectID string, some []*person) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(lookups)
	for _, p := range some {
		g.Go(func() error {
			profile, err := j.people.GetByID(ctx, projectID, p.id, false)
			if errors.Is(err, profiles.ErrProfileNotFound) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("look up somebody who got to an outcome: %w", err)
			}
			who, err := profiles.ToRPC(profile)
			if err != nil {
				return fmt.Errorf("convert somebody who got to an outcome: %w", err)
			}
			p.journey.SetProfile(who)
			return nil
		})
	}
	return g.Wait()
}

// person is somebody who may have got to an outcome, with what is known of them by then. Times are in Unix milliseconds.
type person struct {
	stay
	id         string // their profile's, or else the one that their events have
	came       int64  // when their stay begins, or 0 while that isn't known
	seen       bool   // whether any page, screen or opening that they came with is on a visit that is known
	session    string // of the visit that their stay is, or "" while it isn't known to be one
	from       origin // of what their stay begins with
	reached    int64  // 0 when the outcome is coming back
	by         uint32 // the event with which they reached it
	returns    int    // the days on which they came again
	secondWeek bool   // one of these was in their second week
	journey    *ideasv1.Journey
}

// origin is what an event says of how somebody came.
type origin struct{ channel, referrer, source, campaign string }

// stay is what to read of somebody: what they did under these ids, from since on and before until, in Unix milliseconds.
type stay struct {
	ids          []string
	since, until int64
}

// storedBefore is that an event e had come in by then. One can come in long after it happened, as from a phone that was
// offline, and would change a list that somebody is paging through.
func storedBefore(then time.Time) chq.Condition { return chq.Lt("e.insert_time", then) }

// journeys are those who got to an outcome before now, which is by the project's clock, each with one visit: the one on which
// they did the event, until then, or the first of whoever came back. First come those who tell most: who came back in the
// second week before who came back at another time, and then who came or did the event last. Not first who did it most, which
// in a small project is the team itself. Those with nothing to tell are at the end.
func (s *Service) journeys(ctx context.Context, projectID string, outcome *ideasv1.Outcome, now time.Time) ([]*person, error) {
	find := s.whoCameBack
	if outcome.HasSameDayEvent() {
		find = func(ctx context.Context, projectID string, now time.Time) ([]*person, []stay, error) {
			return s.whoReached(ctx, projectID, outcome.GetSameDayEvent().GetEvent(), now)
		}
	}
	people, others, err := find(ctx, projectID, now)
	if err != nil || len(people) == 0 {
		return nil, err
	}
	people = people[:min(len(people), mostShown)]
	var ways [][]moment
	var h habits
	g, together := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		if err = s.visited(together, projectID, people, outcome.HasSameDayEvent(), now); err == nil {
			ways, err = s.ways(together, projectID, people, now)
		}
		return err
	})
	g.Go(func() (err error) { h, err = s.habits(together, projectID, others, now); return err })
	if err := g.Wait(); err != nil {
		return nil, err
	}
	for i, p := range people {
		p.journey = p.tells(ways[i], h)
	}
	first(people, func(p *person) bool { return len(p.journey.GetSteps()) > 0 })
	return people, nil
}

// first moves those who are so before the others. Both keep their order.
func first(people []*person, areSo func(*person) bool) {
	slices.SortStableFunc(people, func(a, b *person) int {
		switch {
		case areSo(a) == areSo(b):
			return 0
		case areSo(a):
			return -1
		default:
			return 1
		}
	})
}

// whoCameBack are people who first came in the last 90 days and came again, each with their first 24 hours. The others are
// those who came last, whether they came again or not, with theirs, or else visits, if only of these there are enough.
func (s *Service) whoCameBack(ctx context.Context, projectID string, now time.Time) (people []*person, others []stay, err error) {
	// A server's events count too, as in a test: whomever it knew, the project knew.
	query := profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		With("seen", chq.NewQuery().
			Select(
				profiles.IdentityUserKeyExpr()+" AS person",
				fmt.Sprintf("groupUniqArray(%d)(e.distinct_id) AS ids", mostIDs+1),
				"toUnixTimestamp64Milli(minMerge(e.first_seen_state)) AS first_seen",
				"toUnixTimestamp64Milli(maxMerge(e.last_active_state)) AS last_seen").
			// Whoever was active in one session alone never came back, however long before it something came to them.
			SelectExpr("multiIf(uniqMerge(e.active_sessions_state) < 2, 0, last_seen - first_seen >= ?, 2, last_seen - first_seen >= ?, 1, 0) AS lasted",
				(7*day).Milliseconds(), day.Milliseconds()).
			From(profiles.IdentityJoined("distinct_id_activity_states")).
			Where(chq.Eq("e.project_id", projectID), chq.Eq("e.bot", 0)).
			GroupBy("person")).
		Select("person", "ids", "first_seen").
		From("seen").
		Where(
			chq.Gte("first_seen", midnight(now, firstLook).UnixMilli()),
			chq.Lte("first_seen", now.Add(-day).UnixMilli()),
			chq.Lte("length(ids)", mostIDs),
		).
		// Few came back in their second week, so they have room of their own, and so have those who only came back.
		OrderBy("lasted DESC", "first_seen DESC", "person").
		LimitBy(mostLookedAt, "lasted")
	err = s.each(ctx, "new people", projectID, query, func(rows driver.Rows) error {
		p := &person{until: now.UnixMilli()}
		people = append(people, p)
		return rows.Scan(&p.id, &p.ids, &p.since)
	})
	if err != nil {
		return nil, nil, err
	}
	if people, err = s.arrive(ctx, projectID, people, now); err != nil {
		return nil, nil, err
	}
	slices.SortStableFunc(people, func(a, b *person) int { return cmp.Compare(b.came, a.came) })
	for _, p := range people {
		p.since, p.until = p.came, p.came+day.Milliseconds()
		if p.until <= now.UnixMilli() && len(others) < mostLookedAt {
			others = append(others, p.stay)
		}
	}
	people = slices.DeleteFunc(people, func(p *person) bool { return p.returns == 0 })
	first(people, func(p *person) bool { return p.secondWeek })
	if len(people) > 0 && len(others) < enoughPeople { // as where hardly anybody accepts cookies
		visits, err := s.visits(ctx, projectID, now)
		if err != nil {
			return nil, nil, err
		}
		if len(visits) >= enoughPeople {
			others = visits
		}
	}
	return people, others, nil
}

// whoReached are people who did an event for the first time ever in the last 90 days, on a day on which they had come, each
// with that day until then. The others are visits before today. Visitors without cookies are only among those.
func (s *Service) whoReached(ctx context.Context, projectID string, event *commonv1.EventFilter, now time.Time) (people []*person, others []stay, err error) {
	reaches, err := goals.Condition(event, projectID)
	if err != nil {
		return nil, nil, broken(ctx, fmt.Errorf("the outcome of some journeys: %w", err))
	}
	from := midnight(now, firstLook)
	query := profiles.WithIdentityUnion(chq.NewQuery(), projectID)
	question{projectID: projectID, window: window{from, now}, outcome: event, reaches: reaches}.addReached(query,
		chq.RawCond("NOT startsWith(e.distinct_id, ?)", cookieless.IDPrefix), storedBefore(now))
	query.
		With("newest", chq.NewQuery().
			Select("person", "reached_at", "reached_by").
			From("reached").
			Where(chq.Gte("reached_at", from.UnixMilli())).
			OrderBy("reached_at DESC", "person").
			Limit(mostLookedAt)).
		Select("n.person", "n.reached_at", "n.reached_by", fmt.Sprintf("groupUniqArrayIf(%d)(i.distinct_id, i.distinct_id != '') AS ids", mostIDs+1)).
		From("newest AS n LEFT JOIN identity_union AS i ON i.profile_id = n.person").
		GroupBy("n.person", "n.reached_at", "n.reached_by").
		HavingExpr("length(ids) <= ?", mostIDs).
		OrderBy("n.reached_at DESC", "n.person")

	g, together := errgroup.WithContext(ctx)
	g.Go(func() error {
		return s.each(together, "people who reached an outcome", projectID, query, func(rows driver.Rows) error {
			p := &person{}
			people = append(people, p)
			if err := rows.Scan(&p.id, &p.reached, &p.by, &p.ids); err != nil {
				return err
			}
			if len(p.ids) == 0 { // they have no profile
				p.ids = []string{p.id}
			}
			p.since, p.until = midnight(time.UnixMilli(p.reached).In(now.Location()), 0).UnixMilli(), p.reached+1
			return nil
		})
	})
	g.Go(func() (err error) { others, err = s.visits(together, projectID, now); return err })
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	if people, err = s.arrive(ctx, projectID, people, now); err != nil {
		return nil, nil, err
	}
	for _, p := range people {
		p.since = p.came
	}
	return people, others, nil
}

// arrive finds out when people came during their stays and on how many days again, and leaves out those who never did.
func (s *Service) arrive(ctx context.Context, projectID string, people []*person, now time.Time) ([]*person, error) {
	people = people[:fitting(stays(people))]
	if len(people) == 0 {
		return nil, nil
	}
	query := chq.NewQuery().
		With("arriving", during(projectID, stays(people), now).
			Select("notEmpty(e.session_id) AS seen").
			SelectExpr("toDate(e.occur_time, ?) AS day", now.Location().String()).
			Where(chq.In("e.kind", arrivalKinds))).
		Select("who", "min(at) AS from", "max(at) AS to", "max(seen)").
		From("arriving").
		GroupBy("who", "day").
		OrderBy("who", "from")
	err := s.each(ctx, "arrivals of people", projectID, query, func(rows driver.Rows) error {
		var (
			who      uint32
			from, to int64
			seen     bool
		)
		if err := rows.Scan(&who, &from, &to, &seen); err != nil {
			return err
		}
		p := people[who-1]
		p.came, p.seen = cmp.Or(p.came, from), p.seen || seen
		if to >= p.came+day.Milliseconds() {
			p.returns++
		}
		p.secondWeek = p.secondWeek || to >= p.came+(7*day).Milliseconds() && from < p.came+secondWeekOver.Milliseconds()
		return nil
	})
	return slices.DeleteFunc(people, func(p *person) bool { return p.came == 0 }), err
}

// visits are some of the last ones before today, at most one of each visitor, from when they came until the end of that day.
func (s *Service) visits(ctx context.Context, projectID string, now time.Time) ([]stay, error) {
	query := chq.NewQuery().
		With("arriving", chq.NewQuery().
			Select("e.distinct_id AS id", "toUnixTimestamp64Milli(e.occur_time) AS at").
			SelectExpr("toDate(e.occur_time, ?) AS day", now.Location().String()).
			From("events e").
			Where(
				chq.Eq("e.project_id", projectID),
				chq.BotFilter(false, "e"),
				chq.Active("e"),
				chq.Gte("e.occur_time", midnight(now, recently)),
				chq.Lt("e.occur_time", midnight(now, 0)),
				storedBefore(now),
				chq.In("e.kind", arrivalKinds),
			).
			OrderBy("toStartOfMinute(e.occur_time) DESC").
			Limit(recentArrivals)).
		Select("id", "min(at) AS came").
		From("arriving").
		GroupBy("id", "day").
		// Not the last ones of all, who in a big project came right before midnight and had no time left.
		OrderBy("cityHash64(id, day)").
		LimitBy(1, "id").
		Limit(mostLookedAt)
	var some []stay
	err := s.each(ctx, "visits", projectID, query, func(rows driver.Rows) error {
		v := stay{ids: make([]string, 1)}
		if err := rows.Scan(&v.ids[0], &v.since); err != nil {
			return err
		}
		v.until = midnight(time.UnixMilli(v.since).In(now.Location()), -day).UnixMilli()
		some = append(some, v)
		return nil
	})
	return some[:fitting(some)], err
}

func stays(people []*person) []stay {
	all := make([]stay, len(people))
	for i, p := range people {
		all[i] = p.stay
	}
	return all
}

// fitting is how many of them one query can hold, which are all but in a project whose people have many ids.
func fitting(stays []stay) int {
	size := 0
	for i, s := range stays {
		size += 40 // since and until
		for _, id := range s.ids {
			escaped := strings.Count(id, `\`) + strings.Count(id, "'") + strings.Count(id, "\x00")
			size += 2*(len(id)+escaped+len("'',")) + len("200,")
		}
		if size > mostSQL {
			return i
		}
	}
	return len(stays)
}

// during is every event of some stays that had come in by now: whose it is, which is their place among the stays from 1 on,
// when it was, and which one. Bots are left out, and so is what came while somebody was away, unless it meets one of also. The
// stays are in the query as they are, since a table of them would be read from the events again.
func during(projectID string, stays []stay, now time.Time, also ...chq.Condition) *chq.Query {
	var (
		ids          []string
		whose        []uint32
		since, until = make([]int64, len(stays)), make([]int64, len(stays))
	)
	for i, s := range stays {
		for _, id := range s.ids {
			ids, whose = append(ids, id), append(whose, uint32(i+1))
		}
		since[i], until[i] = s.since, s.until
	}
	return chq.NewQuery().
		SelectExpr("toUInt32(transform(e.distinct_id, ?, ?, 0)) AS who", ids, whose).
		Select("toUnixTimestamp64Milli(e.occur_time) AS at", "toUInt32(cityHash64(e.event_id)) AS event").
		From("events e").
		Where(
			chq.Eq("e.project_id", projectID),
			chq.BotFilter(false, "e"),
			chq.Or(append(also, chq.Active("e"))...),
			chq.Gte("e.occur_time", time.UnixMilli(slices.Min(since))),
			chq.Lt("e.occur_time", time.UnixMilli(slices.Max(until))),
			storedBefore(now),
			chq.In("e.distinct_id", ids),
			chq.RawCond("at >= arrayElement(?, who)", since),
			chq.RawCond("at < arrayElement(?, who)", until),
		)
}

// things is during with what each event was, as a thing. It has only arrivals and what says what somebody did.
func things(projectID string, stays []stay, now time.Time) *chq.Query {
	property := func(name string) string { return chq.PropertyExprAliased(name, "e") }
	text, screen, byItself := property("text"), property("screenName"), goals.ComesByItself("e.kind")
	return during(projectID, stays, now).
		Select("e.kind AS kind",
			"multiIf(kind = 'page_view', '$pathname', kind = 'click', 'text', kind != 'screen_view', '', "+
				screen+" != '', 'screenName', 'screen_name') AS property").
		// A page is the same with a slash at its path's end. A text too long for a button's is none, and neither is one in a
		// cookie banner.
		SelectExpr("multiIf(kind = 'page_view', replaceRegexpOne(e.pathname, '([^/])/$', '\\\\1'), "+
			"kind = 'click', if(lengthUTF8("+text+") <= ? AND NOT match(concat("+property("id")+", ' ', "+property("class")+"), ?), "+text+", ''), "+
			"kind != 'screen_view', '', "+screen+" != '', "+screen+", "+property("screen_name")+") AS value", goals.MaxActionRunes, cookieBanner).
		Where(chq.Or(
			chq.In("e.kind", arrivalKinds),
			chq.And(
				chq.RawCond("NOT has(?, e.kind)", slices.Concat(goals.NotSuggested, silent)),
				chq.RawCond("NOT "+byItself.SQL(), byItself.Args()...),
			),
		))
}

// habits is what people did during these stays.
func (s *Service) habits(ctx context.Context, projectID string, others []stay, now time.Time) (habits, error) {
	h := habits{people: len(others), did: map[thing]int{}}
	if h.people == 0 {
		return h, nil
	}
	query := chq.NewQuery().
		With("things", things(projectID, others, now)).
		Select("kind", "property", "value", "uniqExact(who) AS people").
		From("things").
		GroupBy("kind", "property", "value").
		Having("people > 1") // what one of them alone did is as good as new
	err := s.each(ctx, "what people do", projectID, query, func(rows driver.Rows) error {
		var (
			t thing
			n uint64
		)
		if err := rows.Scan(&t.kind, &t.property, &t.value, &n); err != nil {
			return err
		}
		h.did[t] = int(n)
		return nil
	})
	return h, err
}

// visited finds which visit is told of each of some people, and narrows their stay down to it: the one on which they reached
// an event when last is true, or else the one with what they first came with. They did something on a visit, so one with only
// what came while they were away is none, and what a server sent is on none. When they reached the event by such a one, it is
// the last visit before that, with what a server sent until then. Where it isn't known which visit it was, as when a server
// sent all their pages, their stay is left as it is. It also finds what each stay began with.
func (s *Service) visited(ctx context.Context, projectID string, people []*person, last bool, now time.Time) error {
	came, seen := make([]int64, len(people)), make([]bool, len(people))
	reached, by := make([]int64, len(people)), make([]uint32, len(people))
	for i, p := range people {
		came[i], seen[i], reached[i], by[i] = p.came, p.seen, p.reached, p.by
	}
	outcome := chq.RawCond("(at = arrayElement(?, who) AND event = arrayElement(?, who))", reached, by)
	whole, isIt := stays(people), chq.RawCond("minIf(at, arrives) = arrayElement(?, who)", came)
	if last {
		for i := range whole { // they can have come to that visit before midnight
			whole[i].since -= chq.SessionMargin.Milliseconds()
		}
		// Where a server sent all their pages, only a visit with the event itself is known to be the one.
		isIt = chq.RawCond("(empty(session) OR own OR arrayElement(?, who))", seen)
	}
	const first = ", (at, NOT arrives, event), there)"
	query := chq.NewQuery().
		With("moments", during(projectID, whole, now, outcome).
			Select("e.session_id AS session",
				"e.channel AS channel", "e.referrer_domain AS referrer", "e.utm_source AS source", "e.utm_campaign AS campaign").
			SelectExpr("has(?, e.kind) AS arrives", arrivalKinds).
			// Of a visit from before midnight it takes what came after its first page or screen, as of a day.
			SelectExpr("(NOT e.passive AND (at >= arrayElement(?, who) OR (arrives AND notEmpty(session)))) AS there", came).
			SelectExpr(outcome.SQL()+" AS reaches", outcome.Args()...)).
		Select("who", "if(empty(session), '', toString(session))", "max(reaches) AS own", "minIf(at, there) AS began", "maxIf(at, there) AS ended",
			"argMinIf(channel"+first, "argMinIf(referrer"+first, "argMinIf(source"+first, "argMinIf(campaign"+first).
		From("moments").
		GroupBy("who", "session").
		HavingExpr("ended >= arrayElement(?, who)", came).
		HavingExpr(isIt.SQL(), isIt.Args()...).
		// Any visit that is known before none.
		OrderBy("who", "empty(session)", "own DESC", "ended DESC", "session").
		LimitBy(1, "who")
	return s.each(ctx, "visits of some people", projectID, query, func(rows driver.Rows) error {
		var (
			who          uint32
			session      string
			own          bool
			began, ended int64
			from         origin
		)
		if err := rows.Scan(&who, &session, &own, &began, &ended, &from.channel, &from.referrer, &from.source, &from.campaign); err != nil {
			return err
		}
		p := people[who-1]
		p.from = from
		if session == "" {
			return nil
		}
		p.session, p.came, p.since = session, began, began
		if own || !last {
			p.until = ended + 1
		}
		return nil
	})
}

// ways is what each of some people did during their stay. Of a stay that is a visit it has only that visit's events, and what
// a server sent meanwhile.
func (s *Service) ways(ctx context.Context, projectID string, people []*person, now time.Time) ([][]moment, error) {
	visits := make([]string, len(people))
	for i, p := range people {
		visits[i] = p.session
	}
	query := things(projectID, stays(people), now).
		Select("if(kind = 'search', "+chq.PropertyExprAliased("query", "e")+", '') AS term").
		Where(chq.Or(
			chq.RawCond("empty(e.session_id)"),
			chq.RawCond("has(['', toString(e.session_id)], arrayElement(?, who))", visits),
		)).
		OrderBy("who", "at", "if(has(['"+strings.Join(arrivalKinds, "', '")+"'], kind), 0, 1)", "event").
		LimitBy(mostOfAVisit, "who")
	type row struct {
		who, event uint32
		at         int64
	}
	var before row
	all := make([][]moment, len(people))
	err := s.each(ctx, "what some people did", projectID, query, func(rows driver.Rows) error {
		var (
			r row
			m moment
		)
		if err := rows.Scan(&r.who, &r.at, &r.event, &m.kind, &m.property, &m.value, &m.term); err != nil {
			return err
		}
		if r == before {
			return nil // a copy, which stands right beside it
		}
		before, m.at = r, r.at
		all[r.who-1] = append(all[r.who-1], m)
		return nil
	})
	return all, err
}

// tells is p's journey, by what they did during their stay. It doesn't say who they are.
func (p *person) tells(visit []moment, others habits) *ideasv1.Journey {
	var landing thing
	if i := slices.IndexFunc(visit, func(m moment) bool { return slices.Contains(landingKinds, m.kind) }); i >= 0 {
		landing = visit[i].thing
	}
	// A URL can hold any bytes, and an answer with others than characters couldn't be sent.
	text := func(s string) *string { return proto.String(strings.ToValidUTF8(s, "\uFFFD")) }
	arrival := ideasv1.Arrival_builder{
		Channel: text(p.from.channel), ReferrerDomain: text(p.from.referrer), UtmSource: text(p.from.source), UtmCampaign: text(p.from.campaign),
	}
	if readable(landing.value) {
		arrival.Landing = goals.EventFor(landing.kind, landing.property, landing.value)
	}
	journey := ideasv1.Journey_builder{
		SessionId: &p.session, StartTime: timestamppb.New(time.UnixMilli(p.came)), Arrival: arrival.Build(),
		Steps: tell(visit, landing, p.reached, others),
	}
	if p.reached != 0 {
		journey.OutcomeTime = timestamppb.New(time.UnixMilli(p.reached))
	} else {
		journey.ReturnDayCount = proto.Int32(int32(p.returns))
	}
	return journey.Build()
}
