package insights

import (
	"errors"
	"fmt"
	"strings"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// funnelScan is which events e the queries of a funnel read, and whose each of them is.
type funnelScan struct {
	person string          // SQL for the person
	key    string          // the same, or with same_properties SQL for their try, a hash of the person and the values
	value  string          // SQL for what a try goes by; empty without same_properties
	steps  []chq.Condition // each step's, in their order
	where  []chq.Condition // the events that fit a step and the request's filters
	named  chq.Condition   // those that belong to a try; no condition without same_properties
	split  int             // splitStep
}

func newFunnelScan(req *insightsv1.QueryRequest, projectID string, now time.Time) (funnelScan, error) {
	spec := req.GetSpec()
	if len(spec.GetEvents()) == 0 {
		return funnelScan{}, errors.New("funnel: at least one step required")
	}
	from, to := req.GetTimeRange().GetFrom().AsTime(), req.GetTimeRange().GetTo().AsTime()
	end := conversionEnd(to, conversionLimit(req), now)
	filters, err := buildTopLevelFilterCondition(spec.GetFilterGroups(), spec.GetFilterGroupsOperator(), projectID, "e", chq.Span{From: from, To: end})
	if err != nil {
		return funnelScan{}, fmt.Errorf("funnel: %w", err)
	}
	scan := funnelScan{person: profiles.IdentityUserKeyExpr(), key: profiles.IdentityUserKeyExpr(), split: splitStep(spec)}
	for i, step := range spec.GetEvents() {
		cond, err := buildFunnelStepCondition(step, projectID, "e", i)
		if err != nil {
			return funnelScan{}, err
		}
		scan.steps = append(scan.steps, cond)
	}
	if end.After(to) { // the others can come later, but not the first step
		scan.steps[0] = chq.And(scan.steps[0], chq.Lt("e.occur_time", to))
	}
	scan.where = []chq.Condition{
		chq.Eq("e.project_id", projectID),
		chq.Gte("e.occur_time", from),
		chq.Lt("e.occur_time", end),
		cookielessExclusionCond(excludeCookielessForPersons(spec), "e"),
		botExclusionCond(excludeBots(spec), "e"),
		chq.Or(scan.steps...),
		filters,
	}
	if properties := spec.GetSameProperties(); len(properties) > 0 {
		values, named := make([]string, len(properties)), make([]chq.Condition, len(properties))
		for i, property := range properties {
			values[i] = chq.PropertyExprAliased(property, "e")
			named[i] = chq.RawCond(values[i] + " != ''")
		}
		scan.key = "cityHash64(" + scan.person + ", " + strings.Join(values, ", ") + ")"
		scan.value = strings.Join(values, " || ', ' || ")
		scan.named = chq.And(named...)
	}
	return scan, nil
}

// splitStep is the step that the values of a funnel's breakdowns come from, counted from 1. It is 0 without breakdowns.
func splitStep(spec *insightsv1.InsightQuerySpec) int {
	if len(spec.GetBreakdowns()) == 0 {
		return 0
	}
	return max(1, int(spec.GetBreakdownStep()))
}

// funnelRows returns the query behind every number of a funnel, and behind the list of its people, with the scan it is
// about. It has a row for each person, or with same_properties for each try: who it is, under that name, the furthest
// step it got to as level, which is 0 for none, and the values of the breakdowns (see selectBreakdowns). The events of
// no try are the one called 0, which is at no step. It reads identity_union.
func funnelRows(req *insightsv1.QueryRequest, projectID, who string, now time.Time) (funnelScan, *chq.Query, error) {
	scan, err := newFunnelScan(req, projectID, now)
	if err != nil {
		return funnelScan{}, nil, err
	}
	stepExprs, stepArgs := scan.stepSQL()
	level, err := funnelLevelExpr(req, stepExprs, scan.named)
	if err != nil {
		return funnelScan{}, nil, fmt.Errorf("funnel: %w", err)
	}
	key := scan.key
	if !scan.named.IsZero() {
		key = fmt.Sprintf("if(%s, %s, 0)", scan.named.SQL(), scan.key)
	}
	q := chq.NewQuery().Select(key+" AS "+who).SelectExpr(level+" AS level", stepArgs...)
	scan.selectBreakdowns(q, req.GetSpec())
	return scan, q.From(profiles.IdentityJoinedEvents()).Where(scan.where...).GroupBy(who), nil
}

// stepSQL returns each step's condition as SQL, and the arguments of all of them in that order.
func (s funnelScan) stepSQL() (exprs []string, args []any) {
	for _, step := range s.steps {
		exprs, args = append(exprs, step.SQL()), append(args, step.Args()...)
	}
	return exprs, args
}

// selectBreakdowns adds the values of the breakdowns to q, which has a level for each person or try, as breakdown_0,
// breakdown_1 and so on. They are those of their first step, the earliest event that fits step 1. What they did before
// it can have others, or none.
//
// With a later breakdown_step, they are those of the first event that got them there after the steps before it, however
// long that took. Of two at one moment the smaller values count, as in selectFirstStep. Whoever never got there has none,
// and is before that step, which is what the column before says.
func (s funnelScan) selectBreakdowns(q *chq.Query, spec *insightsv1.InsightQuerySpec) {
	values := make([]string, len(spec.GetBreakdowns()))
	for i, bd := range spec.GetBreakdowns() {
		values[i] = chq.PropertyExprAliased(bd.GetProperty(), "e")
	}
	if s.split <= 1 {
		selectFirstStep(q, "e.occur_time", values, s.steps[0])
		return
	}

	// Which event comes after which has to be as in funnelLevelExpr: by whole seconds, or by places.
	moment := func(int) string { return "e.occur_time" }
	after := func(reached string) string { return "toStartOfSecond(" + reached + ")" }
	if stepsCanShareEvent(spec.GetEvents()) {
		moment = func(step int) string { return fmt.Sprintf("arrayFirst(p -> p %% 32 = %d, places)", 31-step) }
		after = func(reached string) string { return reached }
	}
	first, last := s.steps[0], s.split-1
	q.SelectExpr(fmt.Sprintf("minIf(%s, %s) AS reached_1", moment(0), first.SQL()), first.Args()...)
	for i := 1; i < last; i++ {
		q.SelectExpr(fmt.Sprintf("arrayMin(arrayFilter(t -> t >= %s, groupArrayIf(%s, %s))) AS reached_%d",
			after(fmt.Sprintf("reached_%d", i)), moment(i), s.steps[i].SQL(), i+1), s.steps[i].Args()...)
	}
	q.SelectExpr(fmt.Sprintf("arrayMin(arrayFilter(t -> t.1 >= %s, groupArrayIf((%s, %s), %s))) AS arrival",
		after(fmt.Sprintf("reached_%d", last)), moment(last), strings.Join(values, ", "), s.steps[last].SQL()), s.steps[last].Args()...)
	for i := range values {
		q.Select(fmt.Sprintf("if(level >= %d, arrival.%d, '') AS breakdown_%d", s.split, i+2, i))
	}
	q.Select(fmt.Sprintf("toBool(level < %d) AS before", s.split))
}

// selectFirstStep adds values to q as breakdown_0, breakdown_1 and so on: those of the earliest event for which begins
// holds.
//
// Imported events often share a moment. Every query has to take the same of two first steps in one, or the chart would
// have somebody under other values than the list of its people. So the values are compared too, and the smaller ones
// count. The event's id wouldn't do: an event that arrived twice is there twice until ClickHouse merges the two, under
// one id, and can have another country each time.
func selectFirstStep(q *chq.Query, at string, values []string, begins chq.Condition) {
	first := fmt.Sprintf("minIf((%s, %s), %s)", at, strings.Join(values, ", "), begins.SQL())
	for i := range values {
		q.SelectExpr(fmt.Sprintf("%s.%d AS breakdown_%d", first, i+2, i), begins.Args()...)
	}
}

// stepMatchExpr is SQL for the first step, counted from 0, that an event fits, or -1. It has each step's condition once,
// in their order.
func stepMatchExpr(conds []string) string {
	var branches strings.Builder
	for i, cond := range conds {
		fmt.Fprintf(&branches, "%s, %d, ", cond, i)
	}
	return "multiIf(" + branches.String() + "-1)"
}

// placesPerMilli is how many places a millisecond has (see placesExpr): 64 for the last step an event fits, of which
// it uses half, 32 for the first, 256 for its id and 32 for the step. They stay below 2^63 for 17 years, the ten that
// dates can span and maxAfterDates.
const placesPerMilli = 64 * 32 * 256 * 32

// stepsCanShareEvent reports whether one event could fit two of these steps, such as a page view of /pricing in "any
// page view, then one of /pricing". It says yes if it can't tell.
func stepsCanShareEvent(steps []*insightsv1.EventQuery) bool {
	for i, a := range steps {
		for _, b := range steps[i+1:] {
			if canShareEvent(a, b) {
				return true
			}
		}
	}
	return false
}

// canShareEvent goes by each pair of events that two steps stand for. It leaves out the filters that a chart adds to a saved
// event, so it can say yes where those rule it out.
func canShareEvent(a, b *insightsv1.EventQuery) bool {
	for _, x := range standsFor(a) {
		for _, y := range standsFor(b) {
			if !excludeEachOther(x, y) {
				return true
			}
		}
	}
	return false
}

// standsFor is the events of a saved event, or the one event that any other step is.
func standsFor(step *insightsv1.EventQuery) []*commonv1.EventFilter {
	if chq.IsSavedEvent(step.GetEvent().GetKind()) {
		return step.GetOneOf()
	}
	return []*commonv1.EventFilter{step.GetEvent()}
}

// excludeEachOther reports whether no event can fit both a and b: they name two kinds, or want two things of a property.
func excludeEachOther(a, b *commonv1.EventFilter) bool {
	if a.GetKind() != "" && b.GetKind() != "" && a.GetKind() != b.GetKind() {
		return true
	}
	for _, f := range a.GetFilters() {
		for _, g := range b.GetFilters() {
			if chq.NeverBoth(f, g) {
				return true
			}
		}
	}
	return false
}

// funnelLevelExpr is SQL for how many steps a person took within the conversion window. It has each step's condition
// once, in their order, and they are about the events e.
//
// An event stands for one step at most, but windowFunnel takes it for every step it fits, so a single purchase would
// do for "purchase, then purchase". Its strict_once mode doesn't, but keeps every way through the steps in memory: a
// few people with 10,000 events are too much for it. So if two steps can share an event, windowFunnel goes by places
// instead of times.
//
// If named is a condition, only the events that it holds for count.
func funnelLevelExpr(req *insightsv1.QueryRequest, conds []string, named chq.Condition) (string, error) {
	windowSec, err := EffectiveWindowSec(req)
	if err != nil {
		return "", err
	}
	var onlyIf, condition string
	if !named.IsZero() {
		onlyIf, condition = "If", ", "+named.SQL()
	}
	if !stepsCanShareEvent(req.GetSpec().GetEvents()) {
		return fmt.Sprintf("windowFunnel%s(%d)(toDateTime(e.occur_time), %s%s)", onlyIf, windowSec, strings.Join(conds, ", "), condition), nil
	}
	args := []string{placesExpr(conds, req.GetTimeRange().GetFrom().AsTime()) + " AS places"}
	for i := range conds {
		args = append(args, fmt.Sprintf("arrayMap(p -> p %% 32 = %d, places)", 31-i))
	}
	return fmt.Sprintf("windowFunnelArray%s(%d)(%s%s)", onlyIf, conversionPlaces(req), strings.Join(args, ", "), condition), nil
}

// conversionPlaces is how far after the place of the first step that of the last can be.
func conversionPlaces(req *insightsv1.QueryRequest) int64 {
	window := req.GetTimeRange().GetTo().AsTime().Sub(req.GetTimeRange().GetFrom().AsTime())
	if limit := conversionLimit(req); limit > 0 {
		window = min(limit, window+maxAfterDates)
	}
	// Half a millisecond more, since the last event may have a later place in its millisecond than the first in its own.
	return window.Milliseconds()*placesPerMilli + placesPerMilli/2 - 1
}

// placesExpr is SQL for the places of an event e, an array with one for each step that it fits. A place is a number
// that sorts like the event's time and tells the step. An event's place for a step comes before its places for the
// steps in front of it, so whoever took a step with an event finds the next one only in a later event.
//
// Events of the same millisecond can follow each other. They go by the last step they fit, then by the first, and
// equal ones by their ids, of which one pair in 256 has the same number and counts as one event. With two steps, or
// with equal ones, that order misses nobody else. With more steps that partly overlap, no order would do: somebody
// can miss a step then, but nobody gets one too many.
func placesExpr(conds []string, from time.Time) string {
	return fmt.Sprintf(
		"arrayMap(s -> toUInt64(((((toUnixTimestamp64Milli(e.occur_time) - %d) * 64 + steps[-1]) * 32 + steps[1]) * 256"+
			" + cityHash64(e.event_id) %% 256) * 32 - s), arrayFilter((s, fits) -> fits, range(1, %d), [%s]) AS steps)",
		from.UnixMilli(), len(conds)+1, strings.Join(conds, ", "))
}

// placeExpr is SQL for the place of an event e that fits one step only, whose time is its millisecond or its second,
// whichever unit is. Events of the same one go by their steps.
func placeExpr(conds []string, from time.Time, unit time.Duration) string {
	at := "toUnixTimestamp64Milli(e.occur_time)"
	if unit == time.Second {
		at = "toUnixTimestamp(e.occur_time) * 1000"
	}
	return fmt.Sprintf("toUInt64((%s - %d) * %d + 31 * (1 + %s))", at, from.Truncate(unit).UnixMilli(), placesPerMilli, stepMatchExpr(conds))
}

// placed is the time and the step (from 0) of a place.
func placed(place uint64, from time.Time) (time.Time, int64) {
	return time.UnixMilli(from.UnixMilli() + int64(place/placesPerMilli)), int64(31 - place%32)
}

// selectPath adds the places of each person's or try's events to q, which has a level for each of them, as path. An event
// is in it once for each step that it fits.
func (s funnelScan) selectPath(q *chq.Query, req *insightsv1.QueryRequest) {
	var onlyIf, condition string
	if !s.named.IsZero() {
		onlyIf, condition = "If", ", "+s.named.SQL()
	}
	if stepsCanShareEvent(req.GetSpec().GetEvents()) {
		q.Select("groupArrayArray" + onlyIf + "(places" + condition + ") AS path") // the places that level goes by
		return
	}
	stepExprs, stepArgs := s.stepSQL()
	place := placeExpr(stepExprs, req.GetTimeRange().GetFrom().AsTime(), time.Millisecond)
	q.SelectExpr("groupArray"+onlyIf+"("+place+condition+") AS path", stepArgs...)
}

// placedEventsExprs is SQL for a path in order, as the time and the step (from 0) of each of its places.
func placedEventsExprs(from time.Time) (times, stepMatches string) {
	const places = "arraySort(path)"
	return fmt.Sprintf("arrayMap(p -> fromUnixTimestamp64Milli(%d + toInt64(intDiv(p, %d))), %s)", from.UnixMilli(), placesPerMilli, places),
		fmt.Sprintf("arrayMap(p -> toInt64(31 - p %% 32), %s)", places)
}
