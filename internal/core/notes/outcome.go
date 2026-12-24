package notes

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/profiles"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// The next-step rule: docs/architecture/notes-pass.md's "Outcome".
const (
	// stepWindow is how long after a visitor's first page view a next step
	// counts.
	stepWindow = goals.Window
	// pendingWindow is how long after that page view a visitor with no next step
	// counts as pending. The last pass that judges a day runs minutes before the
	// next day ends, and that day is an hour short when clocks go forward, so a
	// full stepWindow would leave the day's last visitors pending for good.
	pendingWindow = 22 * time.Hour
)

// outcome counts what the visitors from domain to the project over span did:
// how many took a next step. A note keeps the usual counts stored when it
// started; one with none stored, a new note or one written before pug counted
// them, counts them over the historyDays before its start, from when the project
// was created on: an event dated before that is an import's or a wrong clock's.
func (r reader) outcome(ctx context.Context, projectID, domain string, created time.Time, span coreannotations.Span,
	stored *annotationsv1.TrafficSourceOutcome,
) (*annotationsv1.TrafficSourceOutcome, error) {
	counts, err := r.nextSteps(ctx, projectID, domain, span.Start, span.End)
	if err != nil {
		return nil, err
	}
	usual := stepCounts{visitors: stored.GetUsualVisitorCount(), stepped: stored.GetUsualNextStepVisitorCount()}
	if stored == nil {
		from := span.Start.Add(-historyDays * 24 * time.Hour)
		if created.After(from) {
			from = created
		}
		if usual, err = r.nextSteps(ctx, projectID, "", from, span.Start); err != nil {
			return nil, err
		}
	}
	o := annotationsv1.TrafficSourceOutcome_builder{
		VisitorCount:              proto.Int64(counts.visitors),
		NextStepVisitorCount:      proto.Int64(counts.stepped),
		UsualVisitorCount:         proto.Int64(usual.visitors),
		UsualNextStepVisitorCount: proto.Int64(usual.stepped),
		PendingVisitorCount:       proto.Int64(counts.pending),
	}.Build()
	o.SetUsualComparison(usualComparison(o))
	return o, nil
}

// stepCounts counts visitors, those who took a next step, and those who took
// none but still have time to.
type stepCounts struct{ visitors, stepped, pending int64 }

// nextSteps counts the project's distinct visitors with a page view over
// [from, to), from domain unless it is "", and those of them who took a next
// step within stepWindow of their first such page view, so up to a stepWindow
// after to. A visitor is a distinct id, as in the note's own count, but a step is
// its person's: identify() gives a visitor another id, under which they sign up
// or buy. It reads events, those that ingest didn't tag as a bot's.
func (r reader) nextSteps(ctx context.Context, projectID, domain string, from, to time.Time) (stepCounts, error) {
	arrivals := chq.NewQuery().
		Select("e.distinct_id AS distinct_id", profiles.IdentityUserKeyExpr()+" AS user_key", "min(e.occur_time) AS arrived_at").
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.Eq("e.kind", "page_view"),
			chq.BotFilter(false, "e"),
			chq.When(domain != "", chq.Eq("e.referrer_domain", domain)),
			chq.Gte("e.occur_time", from.UTC()),
			chq.Lt("e.occur_time", to.UTC()),
		).
		GroupBy("distinct_id", "user_key")
	steps := chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS user_key", "e.occur_time AS occur_time").
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.BotFilter(false, "e"),
			chq.Gte("e.occur_time", from.UTC()),
			chq.Lt("e.occur_time", to.Add(stepWindow).UTC()),
			goals.NextStep(),
		)
	// ASOF: each arrival meets only its person's first step after it. Meeting every step of theirs would cost a person with
	// many ids as many rows as their ids times their steps, and a site that identifies everyone as one user has such a person.
	visitors := chq.NewQuery().
		Select("a.arrived_at AS arrived_at").
		SelectExpr("s.occur_time >= a.arrived_at AND s.occur_time < a.arrived_at + toIntervalSecond(?) AS stepped",
			int64(stepWindow/time.Second)).
		From("arrivals AS a ASOF LEFT JOIN steps AS s ON s.user_key = a.user_key AND s.occur_time >= a.arrived_at")
	inTime := chq.Gt("arrived_at", r.now.Add(-pendingWindow))
	query, args, err := profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		With("arrivals", arrivals).
		With("steps", steps).
		With("visitors", visitors).
		Select("count()", "countIf(stepped)").
		SelectExpr("countIf(NOT stepped AND "+inTime.SQL()+")", inTime.Args()...).
		From("visitors").
		WithJoinDefaults().
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return stepCounts{}, fmt.Errorf("build the next steps query: %w", err)
	}
	var visited, stepped, pending uint64
	if err := r.ch.QueryRow(ctx, query, args...).Scan(&visited, &stepped, &pending); err != nil {
		return stepCounts{}, fmt.Errorf("read next steps: %w", err)
	}
	return stepCounts{visitors: int64(visited), stepped: int64(stepped), pending: int64(pending)}, nil
}
