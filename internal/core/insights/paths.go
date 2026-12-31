package insights

import (
	"fmt"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// A user flow with after or before goes by people, not by sessions: what each did after an event, before it, or between
// two. This file finds their paths, and paths_answer.go counts them.

const (
	// visitPause is how long somebody does nothing until their visit is over. pug's SDKs end a session after it too, but
	// its id won't do here: a customer's server can send one session for everybody.
	visitPause = 30 * time.Minute
	// maxVisit is how long a visit lasts at most, so that a query knows how far to read.
	maxVisit = 24 * time.Hour
)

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

// pathScan is what a user flow with after or before asks.
type pathScan struct {
	projectID string
	spec      *insightsv1.InsightQuerySpec
	flow      userFlowResolved

	from, to time.Time // the dates of the picked event
	now      time.Time
	picked   *commonv1.EventFilter // the event that a path is walked from, away from it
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
		s.picked, s.target, s.backward = uf.GetBefore(), nil, true
	}
	return s
}

// columns is how many nodes a path has room for, its picked events included.
func (s pathScan) columns() int { return int(s.flow.maxHops) + 1 }

// walks is a query with the CTE walks, one row for each person who did the picked event in the dates:
//
//	user_key  who
//	nodes     their path from the picked event on, away from it, as (role, name). It has at most a node for each column.
//	ended     whether nothing comes after the last node, rather than more than there are columns
//	arrived   whether they got to the target in time
//	pending   whether that, or their path, can still change
//
// The people of a chart and those of a list are the same, since both start from here.
func (s pathScan) walks() (*chq.Query, error) {
	picked, err := s.pickedEvents()
	if err != nil {
		return nil, err
	}
	events, err := s.eventsAround()
	if err != nil {
		return nil, err
	}
	return profiles.WithIdentityUnion(chq.NewQuery(), s.projectID).
		With("picked", picked).
		With("events_around", events).
		With("people", s.people()).
		With("timelines", s.timelines()).
		With("reaches", s.reaches()).
		With("ways", s.ways()).
		With("marks", s.marks()).
		With("trimmed", s.trimmed()).
		With("trails", s.trails()).
		With("walks", s.nodes()), nil
}

// ofPeople are the conditions on an event e that hold for every insight about people.
func (s pathScan) ofPeople() []chq.Condition {
	return []chq.Condition{
		chq.Eq("e.project_id", s.projectID),
		cookielessExclusionCond(excludeCookielessForPersons(s.spec), "e"),
		botExclusionCond(excludeBots(s.spec), "e"),
	}
}

// isPicked is what an event e has to be for a path to be walked from it, but for its time: the filters of the chart and
// of its dashboard are about this event alone. On every step, they would tear holes into the paths.
func (s pathScan) isPicked() (chq.Condition, error) {
	event, err := chq.EventConditionAliased([]*commonv1.EventFilter{s.picked}, s.projectID, "e")
	if err != nil {
		return chq.Condition{}, fmt.Errorf("user flow: %w", err)
	}
	filters, err := buildTopLevelFilterCondition(s.spec.GetFilterGroups(), s.spec.GetFilterGroupsOperator(), s.projectID, "e")
	if err != nil {
		return chq.Condition{}, fmt.Errorf("user flow: %w", err)
	}
	return chq.And(event, filters), nil
}

const eventMillis = "toUnixTimestamp64Milli(e.occur_time)"

// pickedEvents has each person's first picked event in the dates. Events of one millisecond go by their ids.
func (s pathScan) pickedEvents() (*chq.Query, error) {
	is, err := s.isPicked()
	if err != nil {
		return nil, err
	}
	return chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS user_key", "min(("+eventMillis+", e.event_id)) AS first").
		From(profiles.IdentityJoinedEvents()).
		Where(s.ofPeople()...).
		Where(is, chq.Gte("e.occur_time", s.from), chq.Lt("e.occur_time", s.to)).
		GroupBy("user_key"), nil
}

// eventsAround has every event that can be on a path or say where one ends, also those that aren't shown.
func (s pathScan) eventsAround() (*chq.Query, error) {
	from, to := s.from, conversionEnd(s.to, s.limit, s.now)
	if s.backward {
		from, to = s.from.Add(-s.limit), s.to
	}
	name := "CAST(e.kind AS String)"
	if s.flow.nodeKind == insightsv1.UserFlowQuery_NODE_KIND_PROPERTY {
		name = chq.PropertyExprAliased(s.flow.nodeProperty, "e")
	}
	shown := chq.RawCond(name + " != ''")
	if scope := s.spec.GetUserFlow().GetScope(); scope != nil {
		in, err := chq.EventConditionAliased([]*commonv1.EventFilter{scope}, s.projectID, "e")
		if err != nil {
			return nil, fmt.Errorf("user flow: %w", err)
		}
		shown = chq.And(shown, in)
	}
	if out := s.spec.GetUserFlow().GetLeaveOut(); len(out) > 0 {
		named := chq.In(name, out)
		shown = chq.And(shown, chq.RawCond("NOT ("+named.SQL()+")", named.Args()...))
	}
	starts, arrives := chq.RawCond("0"), chq.RawCond("0")
	if s.target != nil {
		is, err := s.isPicked()
		if err != nil {
			return nil, err
		}
		starts = chq.And(is, chq.Lt("e.occur_time", s.to))
		if arrives, err = chq.EventConditionAliased([]*commonv1.EventFilter{s.target}, s.projectID, "e"); err != nil {
			return nil, fmt.Errorf("user flow: %w", err)
		}
	}
	q := chq.NewQuery().Select(profiles.IdentityUserKeyExpr()+" AS user_key", eventMillis+" AS ms", "e.event_id AS id", name+" AS name")
	for _, column := range []struct {
		name string
		is   chq.Condition
	}{
		{"shown", shown}, {"starts", starts}, {"arrives", arrives}, {"picked_kind", isKindOf(s.picked)}, {"target_kind", isKindOf(s.target)},
	} {
		q.SelectExpr("toBool("+column.is.SQL()+") AS "+column.name, column.is.Args()...)
	}
	return q.
		From(profiles.IdentityJoinedEvents()).
		Where(s.ofPeople()...).
		Where(chq.Gte("e.occur_time", from), chq.Lt("e.occur_time", to)), nil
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

// people has each person's events in the order that their path is walked, each as (ms, id, name, shown, starts, arrives,
// picked_kind, target_kind). An event that was delivered twice is in there once.
func (s pathScan) people() *chq.Query {
	limit, sorted := s.limit.Milliseconds(), "arraySort"
	near := fmt.Sprintf("(e.ms, e.id) >= p.first AND e.ms <= tupleElement(p.first, 1) + %d", limit)
	switch {
	case s.backward:
		sorted = "arrayReverseSort"
		near = fmt.Sprintf("(e.ms, e.id) <= p.first AND e.ms >= tupleElement(p.first, 1) - %d", limit)
	case s.target != nil: // a later one can be what led to the target, and that can come first in its unit of time
		near = fmt.Sprintf("intDiv(e.ms, %[1]d) >= intDiv(tupleElement(p.first, 1), %[1]d)", s.timeUnit())
	}
	return chq.NewQuery().
		Select("e.user_key AS user_key", "arrayCompact(x -> x.2, "+sorted+"(x -> (x.1, x.2), "+
			"groupArray((e.ms, e.id, e.name, e.shown, e.starts, e.arrives, e.picked_kind, e.target_kind)))) AS events").
		From("events_around AS e INNER JOIN picked AS p ON p.user_key = e.user_key").
		Where(chq.RawCond(near)).
		GroupBy("user_key")
}

// timelines adds to people what says where a path can go. Each is an array beside events: the lambdas get them as
// arguments, since one that looked into an array from outside would copy it for each of its elements.
func (s pathScan) timelines() *chq.Query {
	q := chq.NewQuery().
		Select("user_key", "events", "arrayMap(x -> x.1, events) AS ms").
		Select(fmt.Sprintf("arrayMap(d -> abs(d) > %d, arrayDifference(ms)) AS pauses", visitPause.Milliseconds()), "arrayCumSum(pauses) AS visits").
		From("people")
	if s.target == nil {
		return q
	}
	// A value of the next event that arrives, after each, or -1.
	next := func(of string) string {
		return fmt.Sprintf("arrayPushBack(arrayPopFront(arrayReverseFill(v -> v >= 0, arrayMap((x, v) -> if(x.6, toInt64(v), -1), events, %s))), -1)", of)
	}
	return q.Select(
		fmt.Sprintf("arrayMap(m -> intDiv(m, %d), ms) AS times", s.timeUnit()),
		next("arrayEnumerate(events)")+" AS next_places",
		next("times")+" AS next_times",
		next("visits")+" AS next_visits",
		// And the time of the last one before each.
		"arrayPushFront(arrayPopBack(arrayFill(v -> v >= 0, arrayMap((x, v) -> if(x.6, toInt64(v), -1), events, times))), -1) AS last_times",
	)
}

// reaches adds to timelines from which place in events a path begins, at which it ends, whether that is the target, and
// whether there is time left.
func (s pathScan) reaches() *chq.Query {
	q := chq.NewQuery().Select("user_key", "events", "pauses").From("timelines")
	if s.target == nil {
		ends := "length(events)" // people has none that is further away
		if s.visit {
			ends = "arrayLastIndex(v -> v = 0, visits)"
		}
		return q.Select("1 AS begins", ends+" AS ends", "false AS arrived", s.timeLeft("1")+" AS time_left")
	}
	inTime := fmt.Sprintf("next_time >= 0 AND next_time - time <= %d", s.limit.Milliseconds()/s.timeUnit())
	reachable := fmt.Sprintf("m <= ms[begins] + %d", s.limit.Milliseconds())
	if s.visit {
		inTime += " AND next_visit = visit"
		reachable += " AND visit = visits[begins]"
	}
	return q.Select(
		"arrayMap((time, next_time, visit, next_visit) -> "+inTime+", times, next_times, visits, next_visits) AS leads",
		// The first that led there, as in a funnel. In the same unit of time it doesn't matter which of the two was first.
		"arrayFirstIndex((x, lead, time, last_time) -> x.5 AND (lead OR last_time = time), events, leads, times, last_times) AS led",
		"led > 0 AS arrived",
		"if(arrived, led, arrayFirstIndex(x -> x.5, events)) AS begins",
		"multiIf(arrived AND leads[led], next_places[led], arrived, led, arrayLastIndex((m, visit) -> "+reachable+", ms, visits)) AS ends",
		s.timeLeft("arrayLastIndex(x -> x.5, events)")+" AS time_left",
	)
}

// timeLeft is SQL for whether there is time left for somebody whose time runs from the event at a place.
func (s pathScan) timeLeft(place string) string {
	if s.backward || !s.to.Add(s.limit).After(s.now) {
		return "false" // for nobody. Without now in it, ClickHouse's query cache can answer the next request.
	}
	left := fmt.Sprintf("ms[%s] + %d > %d", place, s.limit.Milliseconds(), s.now.UnixMilli())
	if s.visit {
		left += fmt.Sprintf(" AND visits[%s] = visits[-1] AND ms[-1] >= %d", place, s.now.Add(-visitPause).UnixMilli())
	}
	return left
}

// ways takes from reaches the events that a path has after the picked one, and what its steps are compared with.
func (s pathScan) ways() *chq.Query {
	return chq.NewQuery().
		Select("user_key", "arrived", "time_left", "ends - begins AS away",
			"arraySlice(events, begins + 1, away) AS further", "arraySlice(pauses, begins + 1, away) AS breaks",
			"tupleElement(events[begins], 3) AS first_name", "tupleElement(events[ends], 3) AS last_name").
		From("reaches")
}

// The rest makes walks of ways, in several CTEs: a name in a SELECT stands for its whole expression wherever it is used, so
// with all of this in one, ClickHouse took most of a small question's time to analyse it.

// marks has what somebody did after the picked event, each as (role, name, whether it is like the picked event, whether it
// is like the target). The target itself isn't one of them, but a pause before it is.
func (s pathScan) marks() *chq.Query {
	return chq.NewQuery().
		Select("user_key", "arrived", "time_left",
			fmt.Sprintf("arrayFlatten(arrayMap((x, pause, place) -> arrayConcat(if(pause, [(%d, '', 0, 0)], []), "+
				"if(x.4 AND NOT (arrived AND place = away), [(%d, x.3, x.7 AND x.3 = first_name, x.8 AND x.3 = last_name)], [])), "+
				"further, breaks, arrayEnumerate(further))) AS named", pathCameBack, pathStep)).
		From("ways")
}

// trimmed takes from marks the first ones that are like the picked event, which swallows them, and says how many are left
// before the last ones that the target swallows.
func (s pathScan) trimmed() *chq.Query {
	return chq.NewQuery().
		Select("user_key", "arrived", "time_left",
			"arrayFilter((x, others) -> others > 0, named, arrayCumSum(x -> NOT x.3, named)) AS beyond",
			"if(arrived, arrayLastIndex(x -> NOT x.4, beyond), length(beyond)) AS kept").
		From("marks")
}

// trails has the steps, where neighbours with the same name are one.
func (s pathScan) trails() *chq.Query {
	return chq.NewQuery().
		Select("user_key", "arrived", "time_left", "arrayCompact(arrayMap(x -> (x.1, x.2), arraySlice(beyond, 1, kept))) AS steps").
		From("trimmed")
}

// nodes fits the steps into the columns.
func (s pathScan) nodes() *chq.Query {
	columns := s.columns()
	node := func(role pathRole) string { return fmt.Sprintf("(%d, '')", role) }
	drawn := fmt.Sprintf("arraySlice(arrayPushFront(steps, %s), 1, %d)", node(pathPicked), columns)
	// Who can still change the answer: without a target, whoever's path has room for more.
	pending := "time_left AND ended"
	if s.target != nil {
		pending = "time_left AND NOT arrived"
		// Whoever arrived is in the last column, however many steps it took.
		between := columns - 2
		drawn = fmt.Sprintf("if(arrived, arrayConcat([%[1]s], arrayResize("+
			"if(length(steps) > %[2]d, arrayPushBack(arraySlice(steps, 1, %[3]d), %[4]s), steps), %[2]d, %[5]s), [%[1]s]), %[6]s)",
			node(pathPicked), between, between-1, node(pathMore), node(pathArrived), drawn)
	}
	return chq.NewQuery().
		Select("user_key", "arrived", fmt.Sprintf("NOT arrived AND length(steps) < %d AS ended", columns), drawn+" AS nodes", pending+" AS pending").
		From("trails")
}
