package goals

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

const (
	// Window is how long after arriving a visitor can reach a goal.
	Window = 24 * time.Hour
	// countDays is how many days before now visitors are counted over.
	countDays = 30
)

// Counts are a project's visitors over the last countDays days.
type Counts struct {
	Visitors int64 // who did it
	// AfterArriving are those of them who did it within Window after arriving. Notes count that only for people who
	// arrived on a website.
	AfterArriving int64
}

// Count counts the visitors behind each of events, bots left out. It fails with what the reader failed with.
func (s *Service) Count(ctx context.Context, projectID string, events []*commonv1.EventFilter, now time.Time) ([]Counts, error) {
	counts := make([]Counts, len(events))
	if len(events) == 0 {
		return counts, nil
	}
	kinds, reached := make([]string, len(events)), make([]string, len(events))
	args := []any{len(events) + 1}
	for i, event := range events {
		cond, err := Condition(event, projectID)
		if err != nil {
			return nil, queryError(ctx, "count", err)
		}
		kinds[i], reached[i] = event.GetKind(), cond.SQL()
		args = append(args, cond.Args()...)
	}
	did := doneBy(projectID, now).
		SelectExpr("toUInt64(arrayJoin(arrayFilter((n, reached) -> reached, range(1, ?), ["+strings.Join(reached, ", ")+"]))) AS goal", args...).
		Where(chq.RawCond("has(?, e.kind)", kinds))
	query, queryArgs, err := afterArriving(projectID, now, chq.UnionAll(did), "goal").Build()
	if err != nil {
		return nil, queryError(ctx, "count", err)
	}
	err = s.ch.EachRow(ctx, "goals count", projectID, query, queryArgs, func(rows driver.Rows) error {
		var goal, visitors, afterArriving uint64
		if err := rows.Scan(&goal, &visitors, &afterArriving); err != nil {
			return err
		}
		counts[goal-1] = Counts{Visitors: int64(visitors), AfterArriving: int64(afterArriving)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return counts, nil
}

// Preview counts what a goal on event would. It returns an InvalidEventError for one that is too long for Create.
func (s *Service) Preview(ctx context.Context, projectID string, event *commonv1.EventFilter, now time.Time) (Counts, error) {
	if _, err := encode(event); err != nil {
		recordFailure(ctx, "preview", err)
		return Counts{}, err
	}
	counts, err := s.Count(ctx, projectID, []*commonv1.EventFilter{event}, now)
	if err != nil {
		return Counts{}, err
	}
	return counts[0], nil
}

// queryError logs and records an error in building a query. The reader does that for one in running it.
func queryError(ctx context.Context, op string, err error) error {
	err = fmt.Errorf("build the goals query: %w", err)
	recordFailure(ctx, op, err)
	return err
}

// doneBy selects who did something in a project over the last countDays days, as user_key, and when, as occur_time. The
// caller adds what.
func doneBy(projectID string, now time.Time) *chq.Query {
	return chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS user_key", "e.occur_time AS occur_time").
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.BotFilter(false, "e"),
			chq.Gte("e.occur_time", now.AddDate(0, 0, -countDays).UTC()),
			chq.Lt("e.occur_time", now.UTC()),
		)
}

// afterArriving counts, by the columns by of done, doneBy queries, who did it, as visitors, and who did it within Window
// after arriving, as after_arriving. Somebody arrives with the first page view, and in an app with the first screen, of each
// of their distinct ids on each UTC day. One who lands on a goal's page hasn't reached it by that, unless they had arrived
// less than Window before: a note looks a Window ahead of each arrival, so it counts that one too.
func afterArriving(projectID string, now time.Time, done *chq.UnionQuery, by ...string) *chq.Query {
	// From midnight, since the first of the days needs its arrivals too.
	since := now.AddDate(0, 0, -countDays).Add(-Window).UTC().Truncate(24 * time.Hour)
	arrivals := chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS user_key", "min(e.occur_time) AS arrived_at").
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.In("e.kind", []string{"page_view", "screen_view"}),
			chq.BotFilter(false, "e"),
			chq.Gte("e.occur_time", since),
			chq.Lt("e.occur_time", now.UTC()),
		).
		// By kind too: a visit to the site in the evening is an arrival after a morning in the app.
		GroupBy("e.distinct_id", "user_key", "e.kind", "toDate(e.occur_time, 'UTC')")
	return profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		With("arrivals", arrivals).
		WithUnion("done", done).
		Select(by...).
		Select("uniqExact(d.user_key) AS visitors").
		SelectExpr("uniqExactIf(d.user_key, d.occur_time < a.arrived_at + toIntervalSecond(?)) AS after_arriving", int64(Window/time.Second)).
		// ASOF: each thing done meets its person's last arrival before it. One with none meets a time in 1970.
		From("done AS d ASOF LEFT JOIN arrivals AS a ON a.user_key = d.user_key AND a.arrived_at < d.occur_time").
		GroupBy(by...).
		WithJoinDefaults()
}
