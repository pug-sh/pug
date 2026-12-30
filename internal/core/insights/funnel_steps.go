package insights

import (
	"fmt"
	"strings"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// placesPerMilli is how many places a millisecond has (see placesExpr): 64 for the last step an event fits, of which
// it uses half, 32 for the first, 256 for its id and 32 for the step. Ten years of them, the longest range there is,
// stay below 2^63.
const placesPerMilli = 64 * 32 * 256 * 32

// stepsCanShareEvent reports whether one event could fit two of these steps, such as a page view of /pricing in "any
// page view, then one of /pricing". It says yes if it can't tell.
func stepsCanShareEvent(steps []*insightsv1.EventQuery) bool {
	for i, a := range steps {
		for _, b := range steps[i+1:] {
			if !excludeEachOther(a.GetEvent(), b.GetEvent()) {
				return true
			}
		}
	}
	return false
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
func funnelLevelExpr(req *insightsv1.QueryRequest, conds []string) (string, error) {
	windowSec, err := EffectiveWindowSec(req)
	if err != nil {
		return "", err
	}
	if !stepsCanShareEvent(req.GetSpec().GetEvents()) {
		return fmt.Sprintf("windowFunnel(%d)(toDateTime(e.occur_time), %s)", windowSec, strings.Join(conds, ", ")), nil
	}
	from := req.GetTimeRange().GetFrom().AsTime()
	window := req.GetTimeRange().GetTo().AsTime().Sub(from)
	if limit := req.GetSpec().GetConversionWindow().AsDuration(); limit > 0 {
		window = min(window, limit)
	}
	args := []string{placesExpr(conds, from) + " AS places"}
	for i := range conds {
		args = append(args, fmt.Sprintf("arrayMap(p -> p %% 32 = %d, places)", 31-i))
	}
	// Half a millisecond more, since the last event may have a later place in its millisecond than the first in its own.
	return fmt.Sprintf("windowFunnelArray(%d)(%s)",
		window.Milliseconds()*placesPerMilli+placesPerMilli/2-1, strings.Join(args, ", ")), nil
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

// placedEventsExprs is SQL for a person's places in order, as the time and the step (from 0) of each.
func placedEventsExprs(from time.Time) (times, stepMatches string) {
	const places = "arraySort(groupArrayArray(places))"
	return fmt.Sprintf("arrayMap(p -> fromUnixTimestamp64Milli(%d + toInt64(intDiv(p, %d))), %s)", from.UnixMilli(), placesPerMilli, places),
		fmt.Sprintf("arrayMap(p -> toInt64(31 - p %% 32), %s)", places)
}
