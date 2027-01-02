package ideas

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/cookieless"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

const (
	// settlingIn is how long everybody looks new after a project's first visitors, also those who had come before pug did.
	settlingIn = 28 * day
	// mostSteps is how many steps of somebody's day count, and how many of the things that came while they were away. Few have
	// more, and one more tells little by then.
	mostSteps = 300
	// mostCopies is how often an event is expected to be stored at most. An SDK can send one again, and NATS hands it over
	// up to five times. A limit on rows leaves room for so many of each.
	mostCopies = 10
	// rowsAtOnce is how many rows come at once, each with somebody's steps. That is at most 30 MB, and as much again if as many
	// things came to everybody. ClickHouse would send 240.
	rowsAtOnce = 8192
	// mostSQL is how long their conditions may be together. ClickHouse takes no query of more than 256 KiB, and the
	// outcome's stands in it too.
	mostSQL = 128 << 10
)

// arrivalKinds are what somebody comes with: a page, an app's screen, or opening the app. A server sends none of them.
var arrivalKinds = []string{"page_view", "screen_view", "app_open"}

// landingKinds are those that show something. The first of a day is the landing.
var landingKinds = arrivalKinds[:2]

// window is when those whom a read looks at came. Both its ends are the project's midnights when they are visits.
type window struct{ from, until time.Time }

// zone is the project's time zone, by whose days people come and visits end.
func (w window) zone() *time.Location { return w.until.Location() }

// question is what a read asks: who came to a project in a window, who of them reached an outcome, and which ideas they did
// before that.
type question struct {
	projectID string
	window
	outcome *commonv1.EventFilter // nil when it is coming back
	reaches chq.Condition         // that an event is the outcome's
	did     []chq.Condition       // that an event is the idea's
	tries   []int                 // that each idea has
	kinds   []string              // those of which some ideas are only some events
	// narrowed has these ideas by kind, as walk takes them.
	narrowed []uint64
}

// ask is what a read of these ideas asks, which are about one outcome.
func ask(projectID string, ideas []stored, w window) (question, error) {
	q, err := askWho(projectID, ideas[0].GetOutcome(), w)
	if err != nil {
		return question{}, fmt.Errorf("idea %q: %w", ideas[0].GetId(), err)
	}
	for i, idea := range ideas {
		event := idea.GetEvent()
		did, err := goals.Condition(event, projectID)
		if err != nil {
			return question{}, fmt.Errorf("the event of idea %q: %w", idea.GetId(), err)
		}
		q.did, q.tries = append(q.did, did), append(q.tries, idea.tries)
		if len(event.GetFilters()) == 0 {
			continue
		}
		kind := slices.Index(q.kinds, event.GetKind())
		if kind < 0 {
			kind = len(q.kinds)
			q.kinds, q.narrowed = append(q.kinds, event.GetKind()), append(q.narrowed, 0)
		}
		q.narrowed[kind] |= 1 << i
	}
	return q, nil
}

// askWho is a question without ideas: who came, and who of them reached an outcome.
func askWho(projectID string, outcome *ideasv1.Outcome, w window) (question, error) {
	q := question{projectID: projectID, window: w}
	switch outcome.WhichKind() {
	case ideasv1.Outcome_SecondWeekReturn_case:
	case ideasv1.Outcome_SameDayEvent_case:
		q.outcome = outcome.GetSameDayEvent().GetEvent()
		var err error
		if q.reaches, err = goals.Condition(q.outcome, projectID); err != nil {
			return question{}, fmt.Errorf("the outcome: %w", err)
		}
	case ideasv1.Outcome_Kind_not_set_case:
		return question{}, errors.New("the outcome is one that this version doesn't know")
	}
	return q, nil
}

// batches splits ideas into those that one query can hold, in the same order. One whose event can't be put into a query is
// alone, so that only it can't be tested.
func batches[T interface{ GetEvent() *commonv1.EventFilter }](projectID string, ideas []T) [][]T {
	var out [][]T
	size := 0 // of the last one's conditions
	for _, idea := range ideas {
		n := mostSQL // which leaves no room for another
		if did, err := goals.Condition(idea.GetEvent(), projectID); err == nil {
			n = len(did.SQL())
			for _, arg := range did.Args() {
				n += 2 + 2*len(fmt.Sprint(arg)) // in quotes, and with each character escaped at worst
			}
		}
		if last := len(out) - 1; last >= 0 && len(out[last]) < mostIdeas && size+n <= mostSQL {
			out[last] = append(out[last], idea)
			size += n
			continue
		}
		out = append(out, []T{idea})
		size = n
	}
	return out
}

// read hands see who came in a window, and what they did, as far as a test of ideas of one outcome needs it. It fails with
// what the reader failed with. All tests on a server share the room for mostRead people, and wait for it.
func (s *Service) read(ctx context.Context, projectID string, ideas []stored, w window, see func(crowd, counted)) error {
	q, err := ask(projectID, ideas, w)
	if err != nil {
		return broken(ctx, err)
	}
	n, err := s.count(ctx, q)
	if err != nil {
		return err
	}
	r := sampling(n, q.tries, q.narrowed)
	if n.came.n() == 0 {
		see(crowd{narrowed: q.narrowed, rates: r}, n)
		return nil
	}
	most := r.most(n)
	if err := s.room.Acquire(ctx, int64(most)); err != nil {
		return broken(ctx, fmt.Errorf("wait for the tests of other ideas: %w", err))
	}
	defer s.room.Release(int64(most))
	c, err := s.arrivals(ctx, q, r, most)
	if err != nil {
		return err
	}
	see(c, n)
	return nil
}

// scan is the project's events in a time, of these kinds when there are any, with who did each, and when. All times are
// in milliseconds. Somebody arrives once a day, which is the project's, counted from 1970 on. New people do it once in all, so
// all their events have the same day. Bots are left out, and so is a page that opened by itself: nobody came by it or went to
// it. What else came while they were away stays, since an outcome can be a payment, and an idea can be about a push.
func (q question) scan(from, until time.Time, kinds ...string) *chq.Query {
	isOne := func(of []string) string { return "e.kind IN ('" + strings.Join(of, "', '") + "')" }
	query := chq.NewQuery()
	if q.outcome == nil {
		query.Select("toInt64(0) AS day")
	} else {
		query.SelectExpr("toInt64(toDate(e.occur_time, ?)) AS day", q.zone().String())
	}
	return query.
		Select(
			profiles.IdentityUserKeyExpr()+" AS person",
			"toUnixTimestamp64Milli(e.occur_time) AS at",
			"toUInt32(cityHash64(e.event_id)) AS event",
			"e.kind AS kind", "if(e.passive, '', e.os) AS os", "e.channel AS channel",
			isOne(arrivalKinds)+" AS arrives", isOne(landingKinds)+" AS opens",
		).
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", q.projectID),
			chq.BotFilter(false, "e"),
			chq.Or(chq.Active("e"), chq.RawCond("NOT "+isOne(arrivalKinds))),
			chq.Gte("e.occur_time", from),
			chq.Lt("e.occur_time", until),
			chq.When(len(kinds) > 0, chq.In("e.kind", kinds)),
		)
}

// newcomers are the people who were first seen in the window or later, and on which day. A server's events count too:
// whomever it knew, the project knew.
func (q question) newcomers() *chq.Query {
	first := chq.Gte("minMerge(e.first_seen_state)", q.from)
	return chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS person").
		SelectExpr("toInt64(toDate(minMerge(e.first_seen_state), ?)) AS first_day", q.zone().String()).
		From(profiles.IdentityJoined("distinct_id_activity_states")).
		Where(chq.Eq("e.project_id", q.projectID), chq.Eq("e.bot", 0)).
		GroupBy("person").
		HavingExpr(first.SQL(), first.Args()...)
}

// starting has the tables that say who came, the last of which is starts. What they did ends at last.
func (q question) starting() (query *chq.Query, last time.Time) {
	query = profiles.WithIdentityUnion(chq.NewQuery(), q.projectID).With("newcomers", q.newcomers())
	if q.outcome != nil {
		q.addVisits(query)
		return query, q.until
	}
	q.addNewPeople(query)
	return query, q.until.Add(day) // the first day of whoever came last
}

// query has the tables that both queries of a read select from. The last one, arrivals, says of each arrival who it was, on
// which day and when they came, whether they had come before, whether they reached the outcome, when what they did no longer
// counts, whether they had a page view until then, their system, the source of their first page, and what they did, with the
// bits of a step's matches.
func (q question) query() *chq.Query {
	query, last := q.starting()
	matches := []string{fmt.Sprintf("if(opens, %d, 0)", uint64(opened)), fmt.Sprintf("if(e.passive, %d, 0)", uint64(passive))}
	var args []any
	for i, did := range q.did {
		matches = append(matches, fmt.Sprintf("if(ifNull(%s, 0), %d, 0)", did.SQL(), uint64(1)<<i))
		args = append(args, did.Args()...)
	}
	for i, kind := range q.kinds {
		matches = append(matches, fmt.Sprintf("if(e.kind = ?, %d, 0)", uint64(1)<<(kindBit+i)))
		args = append(args, kind)
	}
	// As walk has it: neither landing on a page is opening it, nor is opening it again.
	const did = "bitAnd(groupBitOrIf(s.matches, s.at < c.ends AND (s.at, s.event) != c.landing), " +
		"bitNot(bitAnd(groupBitOrIf(s.matches, (s.at, s.event) = c.landing), ?))) AS did"
	return query.
		With("steps", q.scan(q.from, last).
			SelectExpr("toUInt64("+strings.Join(matches, " + ")+") AS matches", args...).
			// What came while they were away is no step, so it goes along only for an idea that is about it.
			Where(chq.Or(chq.Active("e"), chq.RawCond("bitAnd(matches, ?) > 0", uint64(passive-1))))).
		With("arrivals", chq.NewQuery().
			Select(
				"s.person AS person", "s.day AS day",
				"any(c.came) AS came", "any(c.visitor) AS visitor", "any(c.reached) AS reached", "any(c.ends) AS ends",
				"any(c.site) AS site",
				"argMinIf(s.os, (s.at, s.event), s.os != '') AS os",
				"argMinIf(s.channel, (s.at, s.event), s.kind = 'page_view') AS channel").
			SelectExpr(did, anyOf(q.narrowed)).
			From("steps AS s INNER JOIN starts AS c ON c.person = s.person AND c.day = s.day").
			Where(chq.RawCond(sameDay)).
			GroupBy("s.person", "s.day"))
}

// sameDay is that a step s is one of the arrival c. The step at its end goes along, or nothing would be left of whoever
// reached the outcome in the millisecond they came. walk leaves it out.
const sameDay = "s.at >= c.came AND s.at <= c.ends"

// addVisits adds starts: each visit with the person, the day, when they came, the page or screen they landed on, whether
// they had come before, whether they reached the outcome, when what they do no longer counts, which is then or at the end of
// the day, and whether they had a page view before that.
func (q question) addVisits(query *chq.Query) {
	query.
		With("arriving", q.scan(q.from, q.until, arrivalKinds...)).
		With("came", chq.NewQuery().
			Select("person", "day", "min(at) AS came", "minIf((at, event), opens) AS landing", "minIf(at, kind = 'page_view') AS paged").
			From("arriving").
			GroupBy("person", "day"))
	q.addReached(query)
	query.
		With("starts", chq.NewQuery().
			Select("c.person AS person", "c.day AS day", "c.came AS came", "c.landing AS landing").
			SelectExpr("toUInt8(multiIf(startsWith(c.person, ?), ?, n.first_day = c.day, ?, ?)) AS visitor",
				cookieless.IDPrefix, unknowable, firstTime, cameBefore).
			SelectExpr("toUnixTimestamp64Milli(toDateTime64(toDate(c.day + 1), 3, ?)) AS next_day", q.zone().String()).
			Select("(r.reached_at > 0 AND r.reached_at < next_day) AS reached", "if(reached, r.reached_at, next_day) AS ends",
				"(c.paged > 0 AND c.paged < ends) AS site").
			From("came AS c LEFT ANY JOIN reached AS r ON r.person = c.person LEFT ANY JOIN newcomers AS n ON n.person = c.person").
			// What people do after they first reached it can't have led them there.
			Where(chq.RawCond("(r.reached_at = 0 OR r.reached_at >= c.came)")))
}

// addReached adds reached: everybody who reached the outcome before the window's end, when they first did, and with which
// event. Only events that meet all of only count.
func (q question) addReached(query *chq.Query, only ...chq.Condition) {
	kinds := []string{q.outcome.GetKind()}
	if slices.Contains(arrivalKinds, q.outcome.GetKind()) {
		kinds = arrivalKinds // or it isn't known who only landed on the outcome's page
	}
	query.
		With("reaching", q.scan(time.UnixMilli(0), q.until, kinds...).
			SelectExpr("ifNull("+q.reaches.SQL()+", 0) AS reaches", q.reaches.Args()...).
			Where(only...)).
		With("outcomes", chq.NewQuery().
			Select("person",
				fmt.Sprintf("groupArraySortedIf(%d)((at, event), reaches) AS first_ones", mostCopies+1),
				"argMinIf(event, (at, event), arrives) AS arrival",
				"argMinIf(event, (at, event), opens) AS landing").
			From("reaching").
			GroupBy("person", "day")).
		// Neither what a day began with nor its landing is reaching anything. An outcome has one kind, so only one of the two
		// can be among the first ones.
		With("reached", chq.NewQuery().
			Select("person", "min(o.1) AS reached_at", "argMin(o.2, o) AS reached_by").
			From("outcomes ARRAY JOIN arrayFilter(x -> x.2 != arrival AND x.2 != landing, first_ones) AS o").
			GroupBy("person"))
}

// addNewPeople adds starts as addVisits does, for newcomers. Their first day is 24 hours long, and the outcome is to come
// back from day 7 on and before day 14.
func (q question) addNewPeople(query *chq.Query) {
	query.
		With("arriving", q.scan(q.from, q.until.Add(secondWeekOver), arrivalKinds...)).
		With("came", chq.NewQuery().
			Select("person", "day", "min(at) AS came", "minIf((at, event), opens) AS landing", "minIf(at, kind = 'page_view') AS paged").
			From("arriving").
			Where(chq.RawCond("person IN (SELECT person FROM newcomers)")).
			GroupBy("person", "day").
			HavingExpr("came < ?", q.until.UnixMilli())).
		With("starts", chq.NewQuery().
			Select("c.person AS person", "c.day AS day", "c.came AS came", "c.landing AS landing").
			SelectExpr("toUInt8(?) AS visitor", firstTime).
			SelectExpr("max(a.at >= c.came + ? AND a.at < c.came + ?) AS reached", (7*day).Milliseconds(), secondWeekOver.Milliseconds()).
			SelectExpr("c.came + ? AS ends", day.Milliseconds()).
			Select("(c.paged > 0 AND c.paged < ends) AS site").
			From("arriving AS a INNER JOIN came AS c ON c.person = a.person AND c.day = a.day").
			GroupBy("c.person", "c.day", "c.came", "c.landing", "c.paged"))
}

// count counts everybody who came, who did each idea, and who did anything of each kind.
func (s *Service) count(ctx context.Context, q question) (counted, error) {
	n := counted{did: make([]side, len(q.did)), ofKind: make([]side, len(q.kinds))}
	query := q.query().
		Select("reached", "count()", "countIf(site)", "min(came)").
		SelectExpr("countIf(startsWith(person, ?))", cookieless.IDPrefix).
		SelectExpr("sumForEach(arrayMap(i -> toUInt64(bitTest(did, i)), range(?)))", kindBit+len(q.kinds)).
		From("arrivals").
		GroupBy("reached")
	err := s.each(ctx, "ideas count", q.projectID, query, func(rows driver.Rows) error {
		var (
			reached                      uint8
			came, onSite, withoutCookies uint64
			first                        int64
			did                          []uint64
		)
		if err := rows.Scan(&reached, &came, &onSite, &first, &withoutCookies, &did); err != nil {
			return err
		}
		part := func(s *side) *float64 {
			if reached == 1 {
				return &s.reached
			}
			return &s.not
		}
		*part(&n.came), *part(&n.onSite) = float64(came), float64(onSite)
		for i := range n.did {
			*part(&n.did[i]) = float64(did[i])
		}
		for i := range n.ofKind {
			*part(&n.ofKind[i]) = float64(did[kindBit+i])
		}
		n.cookieless += int64(withoutCookies)
		if at := time.UnixMilli(first).UTC(); n.first.IsZero() || at.Before(n.first) {
			n.first = at
		}
		return nil
	})
	if err == nil && q.outcome == nil {
		n.cookieless, err = s.withoutCookies(ctx, q)
	}
	return n, err
}

// withoutCookies counts the visitors without cookies who came in the window, once a day. Theirs is a day in UTC, whatever the
// project's zone, since that is how long they keep an id.
func (s *Service) withoutCookies(ctx context.Context, q question) (int64, error) {
	query := chq.NewQuery().
		SelectExpr("uniqExact(e.distinct_id, intDiv(toUnixTimestamp64Milli(e.occur_time), ?))", day.Milliseconds()).
		From("events e").
		Where(
			chq.Eq("e.project_id", q.projectID),
			chq.BotFilter(false, "e"),
			chq.Active("e"),
			chq.Gte("e.occur_time", q.from),
			chq.Lt("e.occur_time", q.until),
			chq.In("e.kind", arrivalKinds),
			chq.RawCond("startsWith(e.distinct_id, ?)", cookieless.IDPrefix),
		)
	var n uint64
	err := s.each(ctx, "ideas cookieless count", q.projectID, query, func(rows driver.Rows) error { return rows.Scan(&n) })
	return int64(n), err
}

// arrivals is who is in the sample at these rates. Whose turn it is goes by who they are, so it stays the same people from
// night to night. It fails when more than most people come, which is all there is room for.
func (s *Service) arrivals(ctx context.Context, q question, r rates, most int) (crowd, error) {
	drawn := func(rate side) chq.Condition {
		most := func(rate float64) int64 { return int64(math.Ceil(min(all, rate))) }
		return chq.RawCond("draw < if(reached, ?, ?)", most(rate.reached), most(rate.not))
	}
	read := drawn(r.whoever)
	for i, rate := range r.did {
		read = chq.Or(read, chq.And(chq.RawCond("bitTest(did, ?)", i), drawn(rate)))
	}
	for i, rate := range r.ofKind {
		read = chq.Or(read, chq.And(chq.RawCond("bitTest(did, ?)", kindBit+i), drawn(rate)))
	}
	// A copy of a step stands right beside it. What came takes none of the steps' places, or an idea about it would change what
	// another one says. The step after the last that counts says until when they were there. ClickHouse works the same array
	// out once.
	first := func(n int, is string) string {
		return fmt.Sprintf("arraySlice(arrayCompact(groupArraySortedIf(%d)((toUInt32(s.at - c.came), s.event, s.matches), bitAnd(s.matches, %d) %s)), 1, %d)",
			n*mostCopies, uint64(passive), is, n)
	}
	theirs := "arraySort(arrayConcat(" + first(mostSteps+1, "= 0") + ", " + first(mostSteps, "> 0") + "))"
	query := q.query().
		With("chosen", chq.NewQuery().
			Select("person", "day", "came", "visitor", "reached", "ends", "os", "channel",
				"toUInt32(cityHash64(person, day) % 1000000) AS draw", "toUInt32(cityHash64(person)) AS who").
			From("arrivals").
			Where(read)).
		Select(
			"any(c.came)", "any(c.visitor)", "any(c.reached)", "any(c.ends)", "any(c.draw)", "any(c.who)", "any(c.os)", "any(c.channel)",
			"tupleElement("+theirs+", 1)", "tupleElement("+theirs+", 3)").
		From("steps AS s INNER JOIN chosen AS c ON c.person = s.person AND c.day = s.day").
		Where(chq.RawCond(sameDay)).
		GroupBy("s.person", "s.day").
		WithMaxBlockSize(rowsAtOnce)

	c := crowd{arrivals: make([]arrival, 0, most), narrowed: q.narrowed, rates: r}
	groups := map[group]int{}
	err := s.each(ctx, "ideas arrivals", q.projectID, query, func(rows driver.Rows) error {
		var (
			came, ends      int64
			visits, reached uint8
			draw, who       uint32
			system, channel string
			ms              []uint32
			matches         []uint64
		)
		if len(c.arrivals) == most {
			return fmt.Errorf("more people came than the %d there is room for", most)
		}
		if err := rows.Scan(&came, &visits, &reached, &ends, &draw, &who, &system, &channel, &ms, &matches); err != nil {
			return err
		}
		a := arrival{at: time.UnixMilli(came).In(q.zone()), draw: float64(draw), reached: reached == 1, who: who}
		g := group{month: a.at.Format("2006-01"), system: system, source: channel, visitor: visitor(visits)}
		if _, known := groups[g]; !known {
			groups[g] = len(c.groups)
			c.groups = append(c.groups, g)
		}
		a.group = groups[g]
		steps := make([]step, len(ms))
		for i := range steps {
			steps[i] = step{ms: ms[i], matches: matches[i]}
		}
		a.walk(steps, uint32(ends-came), q.narrowed)
		c.arrivals = append(c.arrivals, a)
		return nil
	})
	if err != nil {
		return crowd{}, err
	}
	slices.SortFunc(c.arrivals, func(a, b arrival) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.draw, b.draw)) })
	return c, nil
}

// countingFrom is from when on new people count: settlingIn after the first of the project's visitors came, who are 1 in
// 100, since somebody always tries it out before. It is zero while nobody has come in a year whom pug can recognize later.
func (s *Service) countingFrom(ctx context.Context, projectID string, now time.Time) (time.Time, error) {
	came := chq.NewQuery().
		Select("1").
		From("events e").
		Where(
			chq.Eq("e.project_id", projectID),
			chq.BotFilter(false, "e"),
			chq.Active("e"),
			chq.Gte("e.occur_time", now.Add(-longest)),
			chq.Lt("e.occur_time", now),
			chq.In("e.kind", arrivalKinds),
			chq.RawCond("NOT startsWith(e.distinct_id, ?)", cookieless.IDPrefix),
		).
		Limit(1)
	seen := chq.NewQuery().
		Select("toUnixTimestamp64Milli(minMerge(first_seen_state)) AS first_seen").
		From("distinct_id_activity_states").
		Where(chq.Eq("project_id", projectID), chq.Eq("bot", 0)).
		GroupBy("distinct_id")
	query := chq.NewQuery().
		With("came", came).
		With("seen", seen).
		Select("quantileExact(0.01)(first_seen)").
		From("seen").
		Where(chq.RawCond("(SELECT count() FROM came) > 0"))
	var first int64
	err := s.each(ctx, "ideas first visitors", projectID, query, func(rows driver.Rows) error { return rows.Scan(&first) })
	if err != nil || first == 0 {
		return time.Time{}, err
	}
	return time.UnixMilli(first).UTC().Add(settlingIn), nil
}

// each runs a query and hands scan each row of its answer.
func (s *Service) each(ctx context.Context, what, projectID string, query *chq.Query, scan func(driver.Rows) error) error {
	sql, args, err := query.WithJoinDefaults().Build()
	if err != nil {
		return broken(ctx, fmt.Errorf("build the %s query: %w", what, err))
	}
	return s.ch.EachRow(ctx, what, projectID, sql, args, scan)
}
