package profiles

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/cookieless"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

// ListEvent keeps the people who did an event in a time range. Where is the
// event and its filters, on events' own columns, and is zero for any event. An
// event at From counts, and one at To doesn't.
type ListEvent struct {
	Where    chq.Condition
	From, To time.Time
	Measure  *ListEventMeasure
}

// ListEventAggregation is how a ListEventMeasure puts a person's numbers
// together.
type ListEventAggregation string

const (
	ListEventSum ListEventAggregation = "sum"
	ListEventAvg ListEventAggregation = "avg"
	ListEventMin ListEventAggregation = "min"
	ListEventMax ListEventAggregation = "max"
)

// ListEventMeasure is a number made from a person's matching events. Property
// goes into the query as text, so the caller must have checked it as
// chq.PropertyExpr asks.
type ListEventMeasure struct {
	Aggregation ListEventAggregation
	Property    string
}

// EventSummary is what a listed person did of a ListEvent. Count is at least 1.
// Value is the event's Measure, and nil when it has none or none of the
// person's events holds a number.
type EventSummary struct {
	Count int64
	Value *float64
}

// limitedReader runs a project's ClickHouse query within the limits every
// insight query has, as *insights.Executor does. insights imports this package,
// so it can't be named here.
type limitedReader interface {
	EachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error
}

// WithLimitedReader gives s the reader its lists by event run through, and
// returns s. Such a list reads events over any range, so unlike the others it
// needs limits, and List refuses it without the reader.
func (s *Service) WithLimitedReader(r limitedReader) *Service {
	s.limited = r
	return s
}

// columns returns what event_ids adds up for the measure, and the Float64 that
// event_people makes of it, which is NULL for a person with no number. An
// average keeps its sum and its count of numbers, since the average of two ids'
// averages is not the person's.
//
// A number is what toFloat64OrNull reads as a finite one. As a decimal, "-" would
// be 0. The lowest and the highest are those floats, but a sum adds decimals: a
// float sum depends on the order of its rows, which changes from run to run, and
// the next page reads the list again and seeks past the last sum it saw, so it
// would skip or repeat the people around it. No sum of numbers under 1e40 can
// overflow, so it leaves out one of 1e40 or more. Digits past the eighteenth
// after the point are cut.
//
// The sum goes back to a float through its text. Straight from the decimal,
// 590.31 comes back as 590.3100000000001.
func (m ListEventMeasure) columns() (parts []string, value string, err error) {
	text := chq.PropertyExpr(m.Property)
	float := "toFloat64OrNull(" + text + ")"
	decimal := fmt.Sprintf("if(abs(%s) < 1e40, toDecimal256OrNull(%s, 18), NULL)", float, text)
	switch m.Aggregation {
	case ListEventMin, ListEventMax:
		f := string(m.Aggregation)
		return []string{fmt.Sprintf("%[1]s(if(isFinite(%[2]s), %[2]s, NULL)) AS part", f, float)}, f + "(e.part)", nil
	case ListEventSum:
		return []string{"sum(" + decimal + ") AS part"}, "toFloat64(toString(sum(e.part)))", nil
	case ListEventAvg:
		return []string{"sum(" + decimal + ") AS part", "count(" + decimal + ") AS numbers"},
			"toFloat64(toString(sum(e.part))) / sum(e.numbers)", nil
	default:
		return nil, "", fmt.Errorf("profiles: unknown event aggregation %q", m.Aggregation)
	}
}

// withListEvent narrows personsQuery to the people who did e, and selects what
// they did, in EventSummary's order.
//
// event_ids adds the matching events up by distinct_id before any id is looked
// up, so the join to identity_union sees each id once, not each event.
// event_people then adds up a person's ids, so persons joins at most one row
// each. An id that nobody owns is the person's own, as in anon_persons. Ids of
// deleted people end up as such people too, and persons leaves them out.
//
// The bots, cookieless visitors and crawlers left out are those that a ranking
// of users in insights leaves out, or persons does.
func withListEvent(q *chq.Query, projectID string, e ListEvent, includeBots bool) (*chq.Query, error) {
	var parts []string
	value := "CAST(NULL AS Nullable(Float64))"
	if e.Measure != nil {
		var err error
		if parts, value, err = e.Measure.columns(); err != nil {
			return nil, err
		}
	}
	ids := chq.NewQuery().
		Select("project_id", "distinct_id", "count() AS times").
		Select(parts...).
		From("events").
		Where(
			chq.Eq("project_id", projectID),
			chq.Gte("occur_time", e.From),
			chq.Lt("occur_time", e.To),
			chq.BotFilter(includeBots, ""),
			chq.RawCond("NOT startsWith(distinct_id, '"+cookieless.IDPrefix+"')"),
			chq.RawCond("NOT startsWith(distinct_id, '"+crawlerIDPrefix+"')"),
			e.Where,
		).
		GroupBy("project_id", "distinct_id")
	people := chq.NewQuery().
		Select(IdentityUserKeyExpr()+" AS person_id", "sum(e.times) AS times", value+" AS value").
		From("event_ids e LEFT ANY JOIN identity_union i ON i.project_id = e.project_id AND i.distinct_id = e.distinct_id").
		GroupBy("person_id")
	return q.
		With("event_ids", ids).
		With("event_people", people).
		From("persons p INNER JOIN event_people ep ON ep.person_id = p.id").
		Select("toInt64(ep.times) AS event_count", "ep.value AS event_value").
		// IdentityUserKeyExpr tells an id that nobody owns by its empty
		// profile_id, which join_use_nulls would make NULL.
		WithJoinDefaults(), nil
}
