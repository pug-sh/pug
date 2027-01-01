package insights

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// A user flow counts paths: with after or before, what each person did after an event, before it, or between two, and
// without them what each session began with. This file finds the paths, and paths_answer.go counts them.

const (
	// visitPause is how long somebody does nothing until their visit is over. pug's SDKs end a session after it too, but
	// its id won't do here: a customer's server can send one session for everybody.
	visitPause = 30 * time.Minute
	// maxVisit is how long a visit lasts at most, so that a query knows how far to read.
	maxVisit = 24 * time.Hour
)

const (
	defaultUserFlowMaxHops  = 5
	defaultPathMaxHops      = 4 // with after or before
	defaultUserFlowMaxNodes = 7 // per step (per depth), since more of them are a tangle
	defaultUserFlowMaxLinks = 250

	// defaultUserFlowNodeKind is the resolved value when NodeKind is UNSPECIFIED.
	// Not a silent fallback: resolved explicitly in resolveUserFlowParams, not via
	// a switch fallthrough.
	defaultUserFlowNodeKind = insightsv1.UserFlowQuery_NODE_KIND_EVENT_KIND

	userFlowOthersNodeID = "$others"
)

type userFlowResolved struct {
	nodeKind     insightsv1.UserFlowQuery_NodeKind
	nodeProperty string
	maxHops      int32
	maxNodes     int32
	maxLinks     int32
}

func resolveUserFlowParams(uf *insightsv1.UserFlowQuery) userFlowResolved {
	r := userFlowResolved{
		nodeKind:     uf.GetNodeKind(),
		nodeProperty: uf.GetNodeProperty(),
		maxHops:      uf.GetMaxHops(),
		maxNodes:     uf.GetMaxNodes(),
		maxLinks:     uf.GetMaxLinks(),
	}
	if r.nodeKind == insightsv1.UserFlowQuery_NODE_KIND_UNSPECIFIED {
		r.nodeKind = defaultUserFlowNodeKind
	}
	if r.maxHops == 0 {
		r.maxHops = defaultUserFlowMaxHops
		if picksEvent(uf) {
			r.maxHops = defaultPathMaxHops
		}
	}
	if r.maxNodes == 0 {
		r.maxNodes = defaultUserFlowMaxNodes
	}
	if r.maxLinks == 0 {
		r.maxLinks = defaultUserFlowMaxLinks
	}
	return r
}

// pathRole is what a node of a path stands for. The queries write it as a number.
type pathRole uint8

const (
	pathStep     pathRole = iota // an event's kind or its property's value
	pathOthers                   // the steps of a column that aren't among its most common ones
	pathPicked                   // an event that the query names
	pathCameBack                 // a pause that is longer than a visitPause
	pathMore                     // the steps that there is no column for
	pathArrived                  // nothing any more, on the way to the last column
	pathEnd                      // no node: the path ends before it
	pathGoesOn                   // no node: the path goes on, but the columns don't
)

// The queries go by numbers, since of a large project's events nothing else fits into memory: ClickHouse keeps an array of
// numbers in one piece, but one of strings or tuples in a piece for each element.
//
// An event is a number of 128 bits. Its upper half is a stamp, the time in milliseconds and then stampBits of a hash of its
// id, so events of one time have an order too. Its lower half is a mark, a hash of its name whose last bits are the flags
// below. A node is a mark without flags, or for what isn't a step, the number of its role.
const (
	stampBits = 22
	flagBits  = 5
	nameMask  = ^uint64(1<<flagBits - 1)
)

const (
	isShown    = 1 << iota // the event is a step
	isStart                // a path can begin with it
	isTarget               // a path can end with it
	likePicked             // it has the kind of the picked event
	likeTarget             // it has the kind of the target
)

// number is what a role is among the nodes. No name has a hash that small: they start at firstName.
func (r pathRole) number() uint64 { return uint64(r) << flagBits }

const firstName = uint64(8) << flagBits

// numberOf is SQL for what a name is among the nodes.
func numberOf(name string) string { return fmt.Sprintf("bitAnd(cityHash64(%s), %d)", name, nameMask) }

// has is SQL for whether a mark x has a flag.
func has(flag int) string { return fmt.Sprintf("bitAnd(x, %d) > 0", flag) }

// pathScan is what a user flow asks.
type pathScan struct {
	projectID string
	spec      *insightsv1.InsightQuerySpec
	flow      userFlowResolved

	from, to time.Time // the dates of the picked event, or of a session's events
	now      time.Time
	picked   *commonv1.EventFilter // the event that a path is walked from, away from it, or nil for the start of a session
	target   *commonv1.EventFilter // the one it has to get to, or nil
	backward bool                  // the picked event is the last one, not the first
	visit    bool                  // a path ends with its visit
	limit    time.Duration         // and at most this far from the picked event
}

// picksEvent reports whether a user flow is about an event, rather than about the start of each session.
func picksEvent(uf *insightsv1.UserFlowQuery) bool { return uf.HasAfter() || uf.HasBefore() }

func newPathScan(req *insightsv1.QueryRequest, projectID string, now time.Time) pathScan {
	uf := req.GetSpec().GetUserFlow()
	s := pathScan{
		projectID: projectID, spec: req.GetSpec(), flow: resolveUserFlowParams(uf),
		from: req.GetTimeRange().GetFrom().AsTime(), to: req.GetTimeRange().GetTo().AsTime(), now: now,
		picked: uf.GetAfter(), target: uf.GetBefore(),
		visit: !uf.HasWithin(), limit: maxVisit,
	}
	if uf.HasWithin() {
		s.limit = uf.GetWithin().AsDuration()
	}
	if !uf.HasAfter() {
		s.picked, s.target, s.backward = uf.GetBefore(), nil, uf.HasBefore()
	}
	return s
}

// columns is how many nodes a path has room for, its first one included.
func (s pathScan) columns() int { return int(s.flow.maxHops) + 1 }

// walks adds the CTE walks to q. It has a row for each person who did the picked event in the dates, and then q needs
// identity_union too, or for each session:
//
//	user_key  who, or which session
//	nodes     the path from the picked event on, away from it, as numbers. It has at most a node for each column.
//	ended     whether nothing comes after the last node, rather than more than there are columns
//	arrived   whether they got to the target in time
//	pending   whether that, or their path, can still change
//
// The people of a chart and those of a list are the same, since both start from here.
func (s pathScan) walks(q *chq.Query) (*chq.Query, error) {
	if s.picked == nil {
		sessions, err := s.sessions()
		if err != nil {
			return nil, err
		}
		return q.With("walks", sessions), nil
	}
	picked, err := s.pickedEvents()
	if err != nil {
		return nil, err
	}
	events, err := s.eventsAround()
	if err != nil {
		return nil, err
	}
	return q.
		With("picked", picked).
		With("events_around", events).
		With("people", s.people()).
		With("timelines", s.timelines()).
		With("reaches", s.reaches()).
		With("ways", s.ways()).
		With("trails", s.trails()).
		With("trimmed", s.trimmed()).
		With("walks", s.nodes()), nil
}

// ofPeople are the conditions on an event e that hold for every insight about people, and for each event that says what they
// did.
func (s pathScan) ofPeople() []chq.Condition {
	return []chq.Condition{
		chq.Eq("e.project_id", s.projectID),
		cookielessExclusionCond(excludeCookielessForPersons(s.spec), "e"),
		botExclusionCond(excludeBots(s.spec), "e"),
		s.takesPart(),
	}
}

// takesPart holds for the events e that a path goes by. A passive one can come while nobody is there. It is no step and makes no
// visit longer, unless the chart asks for it by its kind.
func (s pathScan) takesPart() chq.Condition {
	var named []string
	for _, event := range []*commonv1.EventFilter{s.picked, s.target, s.spec.GetUserFlow().GetScope()} {
		if kind := event.GetKind(); kind != "" {
			named = append(named, kind)
		}
	}
	return chq.Or(chq.Active("e"), chq.When(len(named) > 0, chq.In("e.kind", named)))
}

// isPicked is what an event e has to be for a path to be walked from it, but for its time: the filters of the chart and
// of its dashboard are about this event alone. On every step, they would tear holes into the paths.
func (s pathScan) isPicked() (chq.Condition, error) {
	event, err := chq.EventConditionAliased([]*commonv1.EventFilter{s.picked}, s.projectID, "e")
	if err != nil {
		return chq.Condition{}, fmt.Errorf("user flow: %w", err)
	}
	filters, err := s.filters()
	if err != nil {
		return chq.Condition{}, err
	}
	return chq.And(event, filters), nil
}

// filters are those of the chart and of its dashboard on an event e.
func (s pathScan) filters() (chq.Condition, error) {
	filters, err := buildTopLevelFilterCondition(s.spec.GetFilterGroups(), s.spec.GetFilterGroupsOperator(), s.projectID, "e", chq.Span{From: s.from, To: s.to})
	if err != nil {
		return chq.Condition{}, fmt.Errorf("user flow: %w", err)
	}
	return filters, nil
}

// sessions has the walk of each session from its first event on. One with an event of a bot has none.
func (s pathScan) sessions() (*chq.Query, error) {
	scope, err := s.inScope()
	if err != nil {
		return nil, err
	}
	read := chq.And(s.isNamed(), s.takesPart())
	if excludeBots(s.spec) {
		// A bot's event is read even if it can't be a step, since it takes its whole session out. What is left has only steps.
		read = chq.Or(read, chq.RawCond("e.bot"))
	}
	filters, err := s.filters()
	if err != nil {
		return nil, err
	}
	q := chq.NewQuery().
		Select("e.session_id AS user_key",
			fmt.Sprintf("arrayCompact(arrayMap(x -> toUInt64(x), arraySort(groupArray(bitOr(bitShiftLeft(toUInt128(%s), 64), %s))))) AS steps",
				eventStamp, numberOf(s.name())),
			fmt.Sprintf("arraySlice(steps, 1, %d) AS nodes", s.columns()),
			fmt.Sprintf("length(steps) <= %d AS ended", s.columns()),
			"false AS arrived", "false AS pending").
		From("events e").
		Where(
			chq.Eq("e.project_id", s.projectID),
			chq.Gte("e.occur_time", s.from),
			chq.Lt("e.occur_time", s.to),
			chq.Neq("e.session_id", "00000000-0000-0000-0000-000000000000"),
			cookielessExclusionCond(excludeCookielessForPersons(s.spec), "e"),
			read,
			scope,
			filters,
		).
		GroupBy("user_key")
	botSessionHaving(q, excludeBots(s.spec))
	return q, nil
}

const eventMillis = "toUnixTimestamp64Milli(e.occur_time)"

var eventStamp = fmt.Sprintf("bitShiftLeft(toUInt64(%s), %d) + cityHash64(e.event_id) %% %d", eventMillis, stampBits, 1<<stampBits)

// pickedEvents has the stamp of each person's first picked event in the dates, its time, and the time of their last one.
func (s pathScan) pickedEvents() (*chq.Query, error) {
	is, err := s.isPicked()
	if err != nil {
		return nil, err
	}
	return chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS user_key", "min("+eventStamp+") AS stamp", "min("+eventMillis+") AS first", "max("+eventMillis+") AS last").
		From(profiles.IdentityJoinedEvents()).
		Where(s.ofPeople()...).
		Where(is, chq.Gte("e.occur_time", s.from), chq.Lt("e.occur_time", s.to)).
		GroupBy("user_key"), nil
}

// span is the time that paths can go through, which is more than the dates.
func (s pathScan) span() []chq.Condition {
	from, to := s.from, s.to
	switch {
	case s.backward:
		from = s.from.Add(-s.limit)
	case s.picked != nil:
		to = conversionEnd(s.to, s.limit, s.now)
	}
	return []chq.Condition{chq.Gte("e.occur_time", from), chq.Lt("e.occur_time", to)}
}

// name is SQL for what an event e is called as a step. Without a name it can't be one.
func (s pathScan) name() string {
	if s.flow.nodeKind == insightsv1.UserFlowQuery_NODE_KIND_PROPERTY {
		return chq.PropertyExprAliased(s.flow.nodeProperty, "e")
	}
	return "e.kind"
}

// isNamed holds for the events e that have a name, unless it's one to leave out.
func (s pathScan) isNamed() chq.Condition {
	named := chq.RawCond(s.name() + " != ''")
	if out := s.spec.GetUserFlow().GetLeaveOut(); len(out) > 0 {
		left := chq.In(s.name(), out)
		named = chq.And(named, chq.RawCond("NOT ("+left.SQL()+")", left.Args()...))
	}
	return named
}

// inScope holds for the events e that the steps are picked from.
func (s pathScan) inScope() (chq.Condition, error) {
	scope := s.spec.GetUserFlow().GetScope()
	if scope == nil {
		return chq.Condition{}, nil
	}
	in, err := chq.EventConditionAliased([]*commonv1.EventFilter{scope}, s.projectID, "e")
	if err != nil {
		return chq.Condition{}, fmt.Errorf("user flow: %w", err)
	}
	return in, nil
}

// isStep holds for the events e that a path shows as steps.
func (s pathScan) isStep() (chq.Condition, error) {
	scope, err := s.inScope()
	if err != nil {
		return chq.Condition{}, err
	}
	return chq.And(s.isNamed(), scope), nil
}

// eventsAround has every event that can be on a path or say where one ends, also those that aren't shown.
func (s pathScan) eventsAround() (*chq.Query, error) {
	shown, err := s.isStep()
	if err != nil {
		return nil, err
	}
	flags := map[int]chq.Condition{isShown: shown, likePicked: isKindOf(s.picked)}
	if s.target != nil {
		starts, err := s.isPicked()
		if err != nil {
			return nil, err
		}
		flags[isStart] = chq.And(starts, chq.Lt("e.occur_time", s.to))
		if flags[isTarget], err = chq.EventConditionAliased([]*commonv1.EventFilter{s.target}, s.projectID, "e"); err != nil {
			return nil, fmt.Errorf("user flow: %w", err)
		}
		flags[likeTarget] = isKindOf(s.target)
	}
	mark, args := []string{numberOf(s.name())}, []any(nil)
	for _, flag := range slices.Sorted(maps.Keys(flags)) {
		mark = append(mark, fmt.Sprintf("if(%s, %d, 0)", flags[flag].SQL(), flag))
		args = append(args, flags[flag].Args()...)
	}
	return chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS user_key", eventMillis+" AS ms", eventStamp+" AS stamp").
		SelectExpr("bitOr(bitShiftLeft(toUInt128(stamp), 64), "+strings.Join(mark, " + ")+") AS event", args...).
		From(profiles.IdentityJoinedEvents()).
		Where(s.ofPeople()...).
		Where(s.span()...), nil
}

// isKindOf holds for the events e of the kind that filter names, or for all if it names none.
func isKindOf(filter *commonv1.EventFilter) chq.Condition {
	if filter.GetKind() == "" {
		return chq.RawCond("1")
	}
	return chq.Eq("e.kind", filter.GetKind())
}

// timeUnit is what times are compared in to tell whether somebody got to the target, in milliseconds. A funnel of the two
// events goes by whole seconds, or if one event could be both, by milliseconds (see funnelLevelExpr). The numbers of the
// two charts are the same only if this does too.
func (s pathScan) timeUnit() int64 {
	if s.target != nil && excludeEachOther(s.picked, s.target) {
		return 1000
	}
	return 1
}

// people has each person's events in the order that their path is walked. One that was delivered twice is in there once.
func (s pathScan) people() *chq.Query {
	limit, unit, sorted := s.limit.Milliseconds(), s.timeUnit(), "arraySort"
	near := fmt.Sprintf("e.stamp >= p.stamp AND e.ms <= p.first + %d", limit)
	switch {
	case s.backward:
		sorted = "arrayReverseSort"
		near = fmt.Sprintf("e.stamp <= p.stamp AND e.ms >= p.first - %d", limit)
	case s.target != nil: // a later one can be what led to the target, and that can come first in its unit of time
		near = fmt.Sprintf("intDiv(e.ms, %[1]d) BETWEEN intDiv(p.first, %[1]d) AND intDiv(p.last, %[1]d) + %[2]d", unit, limit/unit)
	}
	return chq.NewQuery().
		Select("e.user_key AS user_key", "arrayCompact(x -> bitShiftRight(x, 64), "+sorted+"(groupArray(e.event))) AS events").
		From("events_around AS e INNER JOIN picked AS p ON p.user_key = e.user_key").
		Where(chq.RawCond(near)).
		GroupBy("user_key")
}

// timelines takes the events of people apart, and adds what says where a path can go. Each is an array beside marks: the
// lambdas get them as arguments, since one that looked into an array from outside would copy it for each of its elements.
func (s pathScan) timelines() *chq.Query {
	q := chq.NewQuery().
		Select("user_key", "arrayMap(x -> toUInt64(x), events) AS marks", fmt.Sprintf("arrayMap(x -> toInt64(bitShiftRight(x, %d)), events) AS ms", 64+stampBits)).
		Select(fmt.Sprintf("arrayMap(d -> abs(d) > %d, arrayDifference(ms)) AS pauses", visitPause.Milliseconds()), "arrayCumSum(pauses) AS visits").
		From("people")
	if s.target == nil {
		return q
	}
	clock := fmt.Sprintf("intDiv(m, %d)", s.timeUnit())
	if s.visit {
		clock += " + bitShiftLeft(toInt64(visit), 42)" // so no limit reaches into another visit
	}
	targets := "arrayMap((x, time) -> if(" + has(isTarget) + ", time, -1), marks, times)"
	return q.Select(
		"arrayMap((m, visit) -> "+clock+", ms, visits) AS times",
		// The time of the next target after each event, and that of the last one before it, or -1.
		"arrayPushBack(arrayPopFront(arrayReverseFill(time -> time >= 0, "+targets+")), -1) AS next_times",
		"arrayPushFront(arrayPopBack(arrayFill(time -> time >= 0, "+targets+")), -1) AS last_times",
	)
}

// reaches adds to timelines from which place in marks a path begins, at which it ends, whether that is the target, and
// whether there is time left.
func (s pathScan) reaches() *chq.Query {
	q := chq.NewQuery().Select("user_key", "marks", "pauses").From("timelines")
	if s.target == nil {
		ends := "length(marks)" // people has none that is further away
		if s.visit {
			ends = "arrayLastIndex(visit -> visit = 0, visits)"
		}
		return q.Select("1 AS begins", ends+" AS ends", "false AS arrived", s.timeLeft("1")+" AS time_left")
	}
	inTime := func(next, start string) string {
		return fmt.Sprintf("%[1]s >= 0 AND %[1]s - %[2]s <= %[3]d", next, start, s.limit.Milliseconds()/s.timeUnit())
	}
	reachable := fmt.Sprintf("m <= ms[begins] + %d", s.limit.Milliseconds())
	if s.visit {
		reachable += " AND visit = visits[begins]"
	}
	return q.Select(
		// The first that led there, as in a funnel. In the same unit of time it doesn't matter which of the two was first.
		"arrayFirstIndex((x, time, next, last) -> "+has(isStart)+" AND ("+inTime("next", "time")+" OR last = time), marks, times, next_times, last_times) AS led",
		"led > 0 AS arrived",
		"if(arrived, led, arrayFirstIndex(x -> "+has(isStart)+", marks)) AS begins",
		"multiIf(NOT arrived, arrayLastIndex((m, visit) -> "+reachable+", ms, visits), "+inTime("next_times[led]", "times[led]")+
			", arrayFirstIndex((x, place) -> "+has(isTarget)+" AND place > led, marks, arrayEnumerate(marks)), led) AS ends",
		s.timeLeft("arrayLastIndex(x -> "+has(isStart)+", marks)")+" AS time_left",
	)
}

// timeLeft is SQL for whether there is time left for somebody whose time runs from the event at a place, so that one more
// event would still count now.
func (s pathScan) timeLeft(place string) string {
	if s.backward || !s.to.Add(s.limit).After(s.now) {
		return "false" // for nobody. Without now in it, ClickHouse's query cache can answer the next request.
	}
	unit := s.timeUnit()
	left := fmt.Sprintf("intDiv(ms[%s], %d) + %d >= %d", place, unit, s.limit.Milliseconds()/unit, s.now.UnixMilli()/unit)
	if s.visit {
		left += fmt.Sprintf(" AND visits[%s] = visits[-1] AND ms[-1] >= %d", place, s.now.Add(-visitPause).UnixMilli())
	}
	return left
}

// ways takes from reaches the events that a path has after the picked one, and the names of its two ends.
func (s pathScan) ways() *chq.Query {
	return chq.NewQuery().
		Select("user_key", "arrived", "time_left", "ends - begins AS away",
			"arraySlice(marks, begins + 1, away) AS further", "arraySlice(pauses, begins + 1, away) AS breaks",
			fmt.Sprintf("bitAnd(marks[begins], %d) AS first_name", nameMask), fmt.Sprintf("bitAnd(marks[ends], %d) AS last_name", nameMask)).
		From("reaches")
}

// trails has the marks of what somebody did after the picked event, without the target but with a pause before it.
func (s pathScan) trails() *chq.Query {
	return chq.NewQuery().
		Select("user_key", "arrived", "time_left", "first_name", "last_name",
			fmt.Sprintf("arrayFilter(x -> x > 0, arrayFlatten(arrayMap((x, pause, place) -> "+
				"[if(pause, %d, 0), if(%s AND NOT (arrived AND place = away), x, 0)], further, breaks, arrayEnumerate(further)))) AS trail",
				pathCameBack.number(), has(isShown))).
		From("ways")
}

// trimmed makes steps of trails: without the first marks that are like the picked event, which swallows them, or the last
// ones that the target swallows. Of neighbours with the same name one is left.
func (s pathScan) trimmed() *chq.Query {
	like := func(flag uint64, name string) string {
		return fmt.Sprintf("bitAnd(x, %d) = %s + %d", nameMask|flag, name, flag)
	}
	return chq.NewQuery().
		Select("user_key", "arrived", "time_left",
			"arrayFirstIndex(x -> NOT "+like(likePicked, "first_name")+", arrayPushBack(trail, 0)) AS from_place",
			"if(arrived, arrayLastIndex(x -> NOT "+like(likeTarget, "last_name")+", trail), length(trail)) AS to_place",
			fmt.Sprintf("arrayCompact(arrayMap(x -> bitAnd(x, %d), arraySlice(trail, from_place, greatest(to_place - from_place + 1, 0)))) AS steps", nameMask)).
		From("trails")
}

// nodes fits the steps into the columns.
func (s pathScan) nodes() *chq.Query {
	columns := s.columns()
	drawn := fmt.Sprintf("arraySlice(arrayPushFront(steps, %d), 1, %d)", pathPicked.number(), columns)
	// Who can still change the answer: without a target, whoever's path has room for more.
	pending := "time_left AND ended"
	if s.target != nil {
		pending = "time_left AND NOT arrived"
		// Whoever arrived is in the last column, however many steps it took.
		between := columns - 2
		drawn = fmt.Sprintf("if(arrived, arrayConcat([%[1]d], arrayResize("+
			"if(length(steps) > %[2]d, arrayPushBack(arraySlice(steps, 1, %[3]d), %[4]d), steps), %[2]d, %[5]d), [%[1]d]), %[6]s)",
			pathPicked.number(), between, between-1, pathMore.number(), pathArrived.number(), drawn)
	}
	return chq.NewQuery().
		Select("user_key", "arrived", fmt.Sprintf("NOT arrived AND length(steps) < %d AS ended", columns), drawn+" AS nodes", pending+" AS pending").
		From("trimmed")
}
