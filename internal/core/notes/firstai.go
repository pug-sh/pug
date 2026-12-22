package notes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/attribution"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// firstAIKey is the group key of a project's first AI visit note, of which it
// has one, ever.
const firstAIKey = "first-ai"

// utmSourceDim is the rollup's dimension of utm_source values.
const utmSourceDim = "$utmSource"

// aiReferrals holds every read of page views that ingest didn't tag as a
// bot's, over [from, to), whose referrer domain or utm_source the channel
// taxonomy files as an AI assistant's, matched as it matches them: a referrer
// domain that is one of attribution.AIDomains or a subdomain of one, or a
// utm_source, without case, that is one of attribution.AISources or such a
// domain.
func aiReferrals(from, to time.Time, more ...chq.Condition) []chq.Condition {
	const isDomain = "arrayExists(d -> %[1]s = d OR endsWith(%[1]s, concat('.', d)), ?)"
	domains := attribution.AIDomains()
	return append([]chq.Condition{
		chq.Eq("kind", "page_view"),
		chq.In("dim_name", []string{referrerDim, utmSourceDim}),
		chq.BotFilter(false, ""),
		chq.Gte("bucket", from.UTC()),
		chq.Lt("bucket", to.UTC()),
		chq.Or(
			chq.And(chq.Eq("dim_name", referrerDim), chq.RawCond(fmt.Sprintf(isDomain, "dim_value"), domains)),
			chq.And(chq.Eq("dim_name", utmSourceDim), chq.Or(
				chq.RawCond("has(?, lower(dim_value))", attribution.AISources()),
				chq.RawCond(fmt.Sprintf(isDomain, "lower(dim_value)"), domains),
			)),
		),
	}, more...)
}

// aiVisits returns, for each of projectIDs with any, its visitors from AI
// assistants over [from, to).
func (r reader) aiVisits(ctx context.Context, projectIDs []string, from, to time.Time) (map[string]views, error) {
	query, args, err := chq.NewQuery().
		Select("project_id", "uniqMerge(uniq_state) AS visitors", "min(bucket) AS first_half", "max(bucket) AS last_half").
		From(rollup30m.Table).
		Where(aiReferrals(from, to, chq.In("project_id", projectIDs))...).
		GroupBy("project_id").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the AI visits query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read AI visits: %w", err)
	}
	defer rows.Close()
	out := make(map[string]views, len(projectIDs))
	for rows.Next() {
		var (
			projectID string
			visitors  uint64
			v         views
		)
		if err := rows.Scan(&projectID, &visitors, &v.first, &v.last); err != nil {
			return nil, fmt.Errorf("scan a project's AI visits: %w", err)
		}
		v.visitors = int64(visitors)
		out[projectID] = v
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read AI visits: %w", err)
	}
	return out, nil
}

// firstAIInZone judges one zone's projects on two days: yesterday, up to its
// end, then today. Yesterday's last pass ran before that day's last visitors
// came, so today's count them.
func (s *Service) firstAIInZone(ctx context.Context, r reader, z zoneProjects, now time.Time, res *Result) error {
	starts := dayStarts(z.loc, now, bestGateDays+2)
	today := starts[bestGateDays+1]
	yesterdayErr := s.firstAIOnDay(ctx, r, z, starts[:bestGateDays+1], today, res)
	todayErr := s.firstAIOnDay(ctx, r, z, starts[1:], now, res)
	return errors.Join(yesterdayErr, todayErr)
}

// firstAIOnDay judges one zone's projects on the last of the days that start at
// starts, up to until: that day's end, or now. A project with visitors from AI
// assistants that day has its note of that day extended, or is judged for one
// when it has no note of the key, of any age and dismissed or not. The new notes
// come first, for bestDaysInZone's reason. It stops at the pass's deadline, which
// milestones reports.
func (s *Service) firstAIOnDay(ctx context.Context, r reader, z zoneProjects, starts []time.Time, until time.Time, res *Result) error {
	if ctx.Err() != nil {
		return nil
	}
	day := starts[bestGateDays]
	zone := slog.String("time_zone", z.loc.String())
	visits, err := r.aiVisits(ctx, z.ids, day, until)
	if err != nil {
		return failed(ctx, "read a day's visitors from AI assistants", err, zone)
	}
	if len(visits) == 0 {
		return nil
	}
	notes, err := s.notes.LivePugNotes(ctx, annotationsv1.Origin_ORIGIN_MILESTONE, firstAIKey, time.Time{})
	if err != nil {
		return failed(ctx, "look up first AI visit notes", err, zone)
	}
	var (
		unnoted, growing []string
		errs             []error
	)
	for _, id := range z.ids {
		n := notes[id]
		switch _, ok := visits[id]; {
		case !ok:
		case n == nil:
			unnoted = append(unnoted, id)
		case !n.Span.Start.Before(day) && n.Span.Start.Before(until):
			growing = append(growing, id)
		}
	}
	if len(unnoted) > 0 {
		errs = append(errs, s.noteFirstAI(ctx, r, z, unnoted, visits, starts, until, res))
	}
	for _, id := range growing {
		if ctx.Err() != nil {
			break
		}
		errs = append(errs, s.extendFirstAI(ctx, Project{ID: id, Loc: z.loc}, notes[id], visits[id], until, res))
	}
	return errors.Join(errs...)
}

// noteFirstAI notes the first visitors from AI assistants of those of ids, one
// zone's projects without a note of the key, whose visits, on the last of the days
// that start at starts, were their first. A project is a candidate when it had
// none in the bestGateDays days before that one. It is noted when it had none
// before that one at all, and had page views on bestMinHistoryDays of the
// bestHistoryDays before it since it was created, so that neither a new project's
// every first nor the first pug could see is a milestone. Visits that a wrong
// clock dated (views.happened) count for neither. The second read takes in the
// first's days again: a visitor in each makes two, which no wrong clock explains.
func (s *Service) noteFirstAI(ctx context.Context, r reader, z zoneProjects, ids []string, visits map[string]views,
	starts []time.Time, until time.Time, res *Result,
) error {
	day := starts[bestGateDays]
	zone := slog.String("time_zone", z.loc.String())
	recent, err := r.aiVisits(ctx, ids, starts[0], day)
	if err != nil {
		return failed(ctx, "read the candidates' recent visitors from AI assistants", err, zone)
	}
	cands := slices.DeleteFunc(ids, func(id string) bool { return recent[id].happened(z.created[id]) })
	res.Candidates += len(cands)
	if len(cands) == 0 {
		return nil
	}
	before, err := r.aiVisits(ctx, cands, time.Unix(0, 0), day)
	if err != nil {
		return failed(ctx, "read the candidates' earlier visitors from AI assistants", err, zone)
	}
	cands = slices.DeleteFunc(cands, func(id string) bool { return before[id].happened(z.created[id]) })
	if len(cands) == 0 {
		return nil
	}
	hstarts := dayStarts(z.loc, day, bestHistoryDays+1)
	history, err := r.dailyVisitors(ctx, cands, hstarts[:bestHistoryDays], day, chq.Eq("kind", "page_view"))
	if err != nil {
		return failed(ctx, "read the candidates' history", err, zone)
	}
	var errs []error
	for _, id := range cands {
		if ctx.Err() != nil {
			break
		}
		if !hasHistory(history[id].visitors, hstarts, z.created[id]) {
			continue
		}
		v := visits[id]
		span := coreannotations.Span{Start: v.first, End: halfEnd(v.last, until)}
		d := annotationsv1.FirstAiVisit_builder{VisitorCount: proto.Int64(v.visitors)}.Build()
		if err := s.writeFirstAI(ctx, Project{ID: id, Loc: z.loc}, nil, span, d, res); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// extendFirstAI grows a first AI visit note to cover v, its day's visitors from
// AI assistants up to until. It is written only when they or its span changed.
func (s *Service) extendFirstAI(ctx context.Context, p Project, n *coreannotations.PugNote, v views, until time.Time, res *Result) error {
	stored, _ := n.Details.(*annotationsv1.MilestoneDetails)
	span := coreannotations.Span{Start: n.Span.Start, End: later(n.Span.End, halfEnd(v.last, until))}
	if v.first.Before(span.Start) {
		span.Start = v.first
	}
	if v.visitors == stored.GetFirstAiVisit().GetVisitorCount() && sameSpan(span, n.Span) {
		return nil
	}
	d := annotationsv1.FirstAiVisit_builder{VisitorCount: proto.Int64(v.visitors)}.Build()
	return s.writeFirstAI(ctx, p, n, span, d, res)
}

// writeFirstAI writes a project's first AI visit note over span. live is the
// note the pass read for p, which the write extends, or nil for a new note. A
// project has one, ever, so any note of the key is the one to extend.
func (s *Service) writeFirstAI(ctx context.Context, p Project, live *coreannotations.PugNote, span coreannotations.Span,
	d *annotationsv1.FirstAiVisit, res *Result,
) error {
	return s.note(ctx, s.cfg.Milestones, coreannotations.PugNoteWrite{
		ProjectID: p.ID,
		Origin:    annotationsv1.Origin_ORIGIN_MILESTONE,
		GroupKey:  firstAIKey,
		Live:      live,
		Span:      span,
		Text:      firstAIText(d, span, p.Loc),
		Details:   annotationsv1.MilestoneDetails_builder{FirstAiVisit: d}.Build(),
		Emoji:     milestoneEmoji,
		Category:  commonannotationsv1.Category_CATEGORY_TRAFFIC,
	}, res)
}

// firstAIText words a first AI visit note: its visitors and its day, in loc.
func firstAIText(d *annotationsv1.FirstAiVisit, span coreannotations.Span, loc *time.Location) string {
	day := localDate(loc, span.Start).Format("Jan 2")
	if n := d.GetVisitorCount(); n != 1 {
		return fmt.Sprintf("First visitors from AI assistants: %s on %s.", thousands(n), day)
	}
	return "First visitor from an AI assistant on " + day + "."
}
