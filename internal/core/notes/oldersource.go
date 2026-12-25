package notes

import (
	"context"
	"errors"
	"log/slog"
	"time"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/goals"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// maxOlderNotes is the most older notes a pass writes or fails on.
const maxOlderNotes = 10

// olderSources runs the older_traffic_source source: it gives the traffic source notes from before pug counted how many
// next steps are usual in as much time that number, and the text that goes with it. Nothing else in them changes, since
// people erased by now would lower a new count. It can go, with annotations/oldersource.go, a release or two from now, once
// all its candidates are skips.
func (s *Service) olderSources(ctx context.Context, projects []Project, now time.Time) (Result, error) {
	var res Result
	if !s.cfg.TrafficSources {
		return res, nil
	}
	older, err := s.notes.SourceNotesWithoutUsual(ctx)
	if err != nil {
		return res, failed(ctx, "look up the older traffic source notes", err)
	}
	var errs []error
	for _, p := range projects {
		res.Candidates += len(older[p.ID])
		for _, n := range older[p.ID] {
			if res.Extended+len(errs) == maxOlderNotes || ctx.Err() != nil {
				break
			}
			if err := s.addUsual(ctx, reader{ch: s.ch, now: now}, p, n, &res); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return res, errors.Join(cutShort(ctx, "the older traffic source notes", errs)...)
}

// addUsual counts how many of the project's visitors usually take a next step in as much time as n covers, and writes that
// to n. A note of a site that pug tracked for no such time before it stays as it is.
func (s *Service) addUsual(ctx context.Context, r reader, p Project, n *coreannotations.PugNote, res *Result) error {
	attrs := []any{slog.String("project_id", p.ID), slog.String("annotation_id", n.ID)}
	spans, err := r.spansBefore(ctx, p.ID, p.Created, p.Loc, n.Span)
	if err != nil {
		return failed(ctx, "read a project's first page view", err, attrs...)
	}
	if len(spans) == 0 {
		res.Skipped++
		return nil
	}
	q := question{did: []chq.Condition{goals.NextStep()}}
	counts, err := r.nextSteps(ctx, p.ID, landing("", q), q, spans...)
	if err != nil {
		return failed(ctx, "read a project's usual next steps", err, attrs...)
	}
	details, _ := n.Details.(*annotationsv1.TrafficSourceDetails)
	details.GetOutcome().SetUsualNextStepVisitorsInSpan(*average(counts, 0))
	rebuilt, err := s.rebuilt(ctx, attrs...)
	if err != nil {
		return err
	}
	if !rebuilt {
		err = s.notes.RewritePugNote(ctx, p.ID, n, sourceText(details, n.Span, p.Loc))
	}
	switch {
	case rebuilt || errors.Is(err, coreannotations.ErrChanged):
		res.Skipped++
	case err != nil:
		return failed(ctx, "write note", err, attrs...)
	default:
		res.Extended++
		slog.InfoContext(ctx, "an older note got its usual number", attrs...)
	}
	return nil
}
