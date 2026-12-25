package alerts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/deps/postgres"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

const (
	// sourceQuiet is how long ago a surge's note can have ended for people still
	// to be emailed about it.
	sourceQuiet = time.Hour
	// A project gets at most sourceMaxEmails about its surges in sourceWindow.
	sourceWindow    = 24 * time.Hour
	sourceMaxEmails = 2
	// sourceMaxWait is how long an email about a surge may wait to be sent, since
	// the surge may be over by then.
	sourceMaxWait = 3 * time.Hour
	// chartMargin is how much the linked chart shows before the surge, and after
	// the email.
	chartMargin = 24 * time.Hour
)

// sourceNote is a traffic source note that people may be emailed about.
type sourceNote struct {
	row           dbread.ListAlertNotesRow
	id, projectID string
	visitors      int64
	// big is whether they are many for the project, and automated whether at least
	// half of them look it.
	big, automated bool
	end, created   time.Time
}

// heardSource is a surge that people were emailed about.
type heardSource struct {
	id, projectID string
	visitors      int64 // by now
	queued        time.Time
}

// emailSources calls queue for each note worth an email: of a surge that is still
// going on, is big for its project, isn't mostly robots, and isn't one of too many.
// A surge counts for that last rule once queue reports that someone will hear of
// it. held is how many notes only that rule leaves out.
func emailSources(notes []sourceNote, heard []heardSource, now time.Time, queue func(sourceNote) bool) (held int) {
	// The biggest first, since a second one has to be bigger than the first.
	notes = slices.SortedStableFunc(slices.Values(notes), func(a, b sourceNote) int { return cmp.Compare(b.visitors, a.visitors) })
	heard = slices.Clone(heard)
	for _, n := range notes {
		if !n.big || n.automated || now.Sub(n.end) > sourceQuiet {
			continue
		}
		// Who already has an email about it gets no other, but someone who began to
		// get alerts since does.
		if slices.ContainsFunc(heard, func(h heardSource) bool { return h.id == n.id }) {
			queue(n)
			continue
		}
		// The window ends when the note was written. If it ended now, a surge that
		// was held back would get its email a day late.
		var others []heardSource
		for _, h := range heard {
			if h.projectID == n.projectID && h.queued.After(n.created.Add(-sourceWindow)) {
				others = append(others, h)
			}
		}
		if len(others) >= sourceMaxEmails || len(others) > 0 && n.visitors <= others[0].visitors {
			held++
			continue
		}
		if queue(n) {
			heard = append(heard, heardSource{id: n.id, projectID: n.projectID, visitors: n.visitors, queued: now})
		}
	}
	return held
}

// queueSurges queues the emails about the traffic source notes among notes that
// are worth one, and counts those held back. A note it can't read stops no other.
// Unless the kind is sent, it only logs.
func (s *Service) queueSurges(ctx context.Context, notes []dbread.ListAlertNotesRow, sent bool, now time.Time, res *Result) error {
	var sources []sourceNote
	var errs []error
	for _, n := range notes {
		if Kind(n.Origin) != TrafficSource {
			continue
		}
		d := &annotationsv1.TrafficSourceDetails{}
		if err := decode(n.ID, n.Details, d); err != nil {
			errs = append(errs, recorded(ctx, err))
			continue
		}
		sources = append(sources, sourceNote{
			row:       n,
			id:        n.ID,
			projectID: n.ProjectID,
			visitors:  d.GetVisitorCount(),
			big:       coreannotations.BigSurge(d.GetVisitorCount(), d, n.StartTime.Time, n.ProjectCreateTime.Time),
			end:       n.EndTime.Time,
			created:   n.CreateTime.Time,
		})
	}
	if len(sources) == 0 {
		return errors.Join(errs...)
	}
	first := slices.MinFunc(sources, func(a, b sourceNote) int { return a.row.StartTime.Time.Compare(b.row.StartTime.Time) })
	bursts, err := s.notes.BurstVisitors(ctx, first.row.StartTime.Time)
	if err != nil {
		return errors.Join(append(errs, recorded(ctx, fmt.Errorf("list the bursts beside the surges: %w", err)))...)
	}
	for i, n := range sources {
		surge := coreannotations.Span{Start: n.row.StartTime.Time, End: n.end}
		sources[i].automated = coreannotations.MostlyAutomated(n.visitors, surge, bursts[n.projectID])
	}
	rows, err := s.read.ListAlertedTrafficSources(ctx, postgres.NewTimestamptz(now.Add(-maxAge-sourceWindow)))
	if err != nil {
		return errors.Join(append(errs, recorded(ctx, fmt.Errorf("list the surges emailed about: %w", err)))...)
	}
	var heard []heardSource
	for _, r := range rows {
		d := &annotationsv1.TrafficSourceDetails{}
		if err := decode(r.ID, r.Details, d); err != nil {
			errs = append(errs, recorded(ctx, err)) // It still counts as one of the project's emails.
		}
		heard = append(heard, heardSource{
			id: r.ID, projectID: r.ProjectID, visitors: d.GetVisitorCount(), queued: r.QueuedTime.Time,
		})
	}
	picked := map[string]bool{}
	res.Held = emailSources(sources, heard, now, func(n sourceNote) bool {
		picked[n.id] = true
		added, err := s.queue(ctx, noteNews(n.row), sent, now, res)
		if err != nil {
			errs = append(errs, err)
		}
		// Nothing is added for a surge whose emails all failed or were canceled.
		// Nobody heard of it, so it doesn't hold back a smaller one.
		return added > 0 || !sent
	})
	for _, n := range sources {
		if !picked[n.id] {
			slog.DebugContext(ctx, "no email about a surge", slog.String("annotation_id", n.id), slog.String("project_id", n.projectID),
				slog.Int64("visitors", n.visitors), slog.Bool("big", n.big), slog.Bool("automated", n.automated),
				slog.Time("end_time", n.end), slog.Time("create_time", n.created))
		}
	}
	return errors.Join(errs...)
}

// nowAutomated reports whether most visitors of an email's surge look automated by now. Pug can note a burst while the email
// waits for another try, so this goes by the note as it is, and not by the email's copy.
func (s *Service) nowAutomated(ctx context.Context, e dbread.GetPendingAlertEmailRow) (bool, error) {
	d := &annotationsv1.TrafficSourceDetails{}
	if err := decode(e.SubjectID, e.NoteDetails, d); err != nil {
		return false, recorded(ctx, err)
	}
	bursts, err := s.notes.ProjectBurstVisitors(ctx, e.ProjectID, e.StartTime.Time)
	if err != nil {
		return false, recorded(ctx, fmt.Errorf("list the bursts beside the surge: %w", err))
	}
	surge := coreannotations.Span{Start: e.StartTime.Time, End: e.EndTime.Time}
	return coreannotations.MostlyAutomated(d.GetVisitorCount(), surge, bursts), nil
}

// sourceAlert is what an email about a surge says.
func sourceAlert(ctx context.Context, e dbread.GetPendingAlertEmailRow, cfg PassConfig) (coreemail.TrafficSourceAlert, error) {
	d := &annotationsv1.TrafficSourceDetails{}
	if err := decode(e.SubjectID, e.Details, d); err != nil {
		return coreemail.TrafficSourceAlert{}, err
	}
	loc := zone(ctx, e)
	since, asOf := e.StartTime.Time, e.CreateTime.Time
	var chart coreemail.SourceChart
	if c := d.GetChart(); c != nil {
		chart = coreemail.SourceChart{
			ColumnLength: c.GetColumnDuration().AsDuration(),
			Visitors:     c.GetVisitorCounts(),
			Others:       c.GetOtherVisitorCounts(),
		}
		// The last column ends when pug counted the visitors, and the note can wait
		// for its email.
		asOf = c.GetStartTime().AsTime().Add(time.Duration(len(chart.Visitors)) * chart.ColumnLength)
	}
	var goals []coreemail.GoalCount
	for _, g := range d.GetOutcome().GetGoals() {
		goals = append(goals, coreemail.GoalCount{Name: g.GetDisplayName(), VisitorCount: g.GetVisitorCount()})
	}
	return coreemail.TrafficSourceAlert{
		ProjectName:          e.ProjectName,
		Domain:               d.GetReferrerDomain(),
		VisitorCount:         d.GetVisitorCount(),
		Since:                since.In(loc),
		AsOf:                 asOf.In(loc),
		UsualDailyVisitors:   d.GetUsualDailyVisitors(),
		DayCount:             d.GetDayCount(),
		LandingPath:          d.GetLandingPage().GetPath(),
		LandingVisitorCount:  d.GetLandingPage().GetPeakDayVisitorCount(),
		Goals:                goals,
		NextStepVisitorCount: d.GetOutcome().GetNextStepVisitorCount(),
		Chart:                chart,
		ChartURL:             cfg.noteURL(e, since.Add(-chartMargin), asOf.Add(chartMargin), insightsv1.Granularity_GRANULARITY_HOUR),
		UnsubscribeURL:       cfg.unsubscribeURL(e),
	}, nil
}
