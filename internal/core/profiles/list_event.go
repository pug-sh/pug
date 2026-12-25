package profiles

import (
	"context"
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
}

// EventSummary is what a listed person did of a ListEvent. Count is at least 1.
type EventSummary struct {
	Count int64
}

// limitedReader runs a project's ClickHouse query within the limits every
// insight query has, as *insights.Executor does. insights imports this package,
// so it can't be named here.
type limitedReader interface {
	EachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error
}

// WithLimitedReader gives s the reader its lists by event run through, and
// returns s. Such a list reads events over any range, so unlike the others it
// needs limits, and a service without the reader can't make one.
func (s *Service) WithLimitedReader(r limitedReader) *Service {
	s.limited = r
	return s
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
func withListEvent(q *chq.Query, projectID string, e ListEvent, includeBots bool) *chq.Query {
	ids := chq.NewQuery().
		Select("project_id", "distinct_id", "count() AS times").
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
		Select(IdentityUserKeyExpr()+" AS person_id", "sum(e.times) AS times").
		From("event_ids e LEFT ANY JOIN identity_union i ON i.project_id = e.project_id AND i.distinct_id = e.distinct_id").
		GroupBy("person_id")
	return q.
		With("event_ids", ids).
		With("event_people", people).
		From("persons p INNER JOIN event_people ep ON ep.person_id = p.id").
		Select("toInt64(ep.times) AS event_count").
		// IdentityUserKeyExpr tells an id that nobody owns by its empty
		// profile_id, which join_use_nulls would make NULL.
		WithJoinDefaults()
}
