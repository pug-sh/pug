package savedevents

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/cookieless"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/crawler"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

// previewDays is how many days before now a preview counts.
const previewDays = 30

// Counts are how often something was done, and by how many users, each as a chart counts it: events of visitors without a
// cookie too, users by the id that the event came with and without those visitors.
type Counts struct{ Events, Users int64 }

// Preview is what a saved event would count over the last previewDays days. Bots are left out, unless one of its events is what
// only they do.
type Preview struct {
	Total Counts   // of all its events as one
	Each  []Counts // of each by itself: an event that fits two of them counts in both
	// Several is how many people did more than one of them, whichever of their ids each came under. An event that fits two of
	// them is the first.
	Several int64
}

// Preview counts what a saved event of events would. It returns an InvalidError for events that Create can't store for their
// length.
func (s *Service) Preview(ctx context.Context, projectID string, events []*commonv1.EventFilter, now time.Time) (Preview, error) {
	query, args, err := previewQuery(projectID, events, now)
	if err != nil {
		recordFailure(ctx, "preview", err)
		return Preview{}, err
	}
	preview := Preview{Each: make([]Counts, len(events))}
	// The reader records its own failures.
	err = s.ch.EachRow(ctx, "saved event preview", projectID, query, args, func(rows driver.Rows) error {
		var event, did, users, several uint64
		if err := rows.Scan(&event, &did, &users, &several); err != nil {
			return err
		}
		counts := Counts{Events: int64(did), Users: int64(users)}
		if event == 0 {
			preview.Total, preview.Several = counts, int64(several)
		} else {
			preview.Each[event-1] = counts
		}
		return nil
	})
	if err != nil {
		return Preview{}, err
	}
	return preview, nil
}

// onlyBotsDo reports whether nobody but bots does event: a crawler's request, or one with a filter that only bots pass. The
// dashboard includes bots in a chart of such an event by itself.
func onlyBotsDo(event *commonv1.EventFilter) bool {
	return event.GetKind() == crawler.EventKind || slices.ContainsFunc(event.GetFilters(), onlyBotsPass)
}

// onlyBotsPass reports whether f refuses what people have for a property about bots: "false" for whether they are one, and
// nothing for the others.
func onlyBotsPass(f *commonv1.PropertyFilter) bool {
	switch property := f.GetProperty(); {
	case property == autoprop.PropBot:
		return !chq.Passes(f, "false")
	case property == autoprop.PropBotReason, strings.HasPrefix(property, autoprop.PropCrawlerPrefix):
		return !chq.MatchesNoValue(f)
	}
	return false
}

// previewQuery has a row for each of events that came in, by its place from 1, and one for all of them, at 0.
func previewQuery(projectID string, events []*commonv1.EventFilter, now time.Time) (string, []any, error) {
	if _, err := encode(events); err != nil {
		return "", nil, err
	}
	kinds, fits := make([]string, len(events)), make([]string, len(events))
	var args []any
	for i, event := range events {
		cond, err := chq.EventConditionAliased([]*commonv1.EventFilter{event}, projectID, "e")
		if err != nil {
			return "", nil, fmt.Errorf("build the condition of event %d: %w", i, err)
		}
		kinds[i], fits[i] = event.GetKind(), "toUInt8("+cond.SQL()+")"
		args = append(args, cond.Args()...)
	}
	done := chq.NewQuery().
		Select(
			profiles.IdentityUserKeyExpr()+" AS user_key",
			"e.distinct_id AS distinct_id",
			"NOT startsWith(e.distinct_id, '"+cookieless.IDPrefix+"') AS known",
		).
		SelectExpr("["+strings.Join(fits, ", ")+"] AS fits", args...).
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.In("e.kind", kinds),
			chq.BotFilter(slices.ContainsFunc(events, onlyBotsDo), "e"),
			chq.Gte("e.occur_time", now.AddDate(0, 0, -previewDays).UTC()),
			chq.Lt("e.occur_time", now.UTC()),
		)
	// By person too, for whoever did several.
	people := chq.NewQuery().
		Select(
			"arrayJoin(arrayConcat([0], arrayFilter((i, fit) -> fit, arrayEnumerate(fits), fits))) AS event",
			"count() AS did",
			"uniqStateIf(distinct_id, known) AS ids",
			"uniqExactIf(indexOf(fits, 1), known) AS different",
		).
		From("done").
		Where(chq.RawCond("has(fits, 1)")).
		GroupBy("user_key", "event")
	return profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		With("done", done).
		With("people", people).
		Select("toUInt64(event) AS event", "sum(did) AS did", "uniqMerge(ids) AS users", "countIf(different > 1) AS several").
		From("people").
		GroupBy("event").
		WithJoinDefaults().
		Build()
}
