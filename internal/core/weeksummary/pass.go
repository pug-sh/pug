package weeksummary

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

const (
	// dueHour is when last week is due on a Monday, by the project's clock, and dueFor how long it stays so: long enough
	// that a project whose week was put off can move to any zone, up to 26 hours ahead, and the next pass still stores it.
	dueHour = 8
	dueFor  = 30 * time.Hour
	// settleAfter is how long after it came due a week is stored even if it isn't sure which events stopped.
	settleAfter = 2 * time.Hour
	// projectTimeout keeps a project whose counts are slow from using up the pass, and lossTimeout the look for events
	// that pug lost in a week.
	projectTimeout = 2 * time.Minute
	lossTimeout    = 2 * time.Minute
	// keepDetails is how long a stored week keeps its details. An email about it is given up long before.
	keepDetails = 7 * 24 * time.Hour
)

// lossChecker tells whether pug kept the events of a span. It is *notes.Service, but in tests.
type lossChecker interface {
	// LostEvents returns an error when pug may have lost events in [from, to), or when it can't tell.
	LostEvents(ctx context.Context, from, to time.Time) error
}

// Job stores the weeks that are due, for the weekly email.
type Job struct {
	read   *dbread.Queries
	write  *dbwrite.Queries
	weeks  *Service
	losses lossChecker
}

// NewJob returns the job that stores the weeks that are due. It reads from the writer too, so that it sees every week
// that is stored.
func NewJob(pgW *pgxpool.Pool, weeks *Service, losses lossChecker) *Job {
	return &Job{read: dbread.New(pgW), write: dbwrite.New(pgW), weeks: weeks, losses: losses}
}

// Result counts the projects whose week was due and not stored yet, and what became of them. Quiet weeks are stored too,
// and those held back are not.
type Result struct{ Due, Stored, Quiet, Held, Failed int }

// Pass stores last week for each live project where someone turned the weekly email on, from 8:00 AM on Monday until
// 2:00 PM on Tuesday by its clock, quiet or not. A week that is stored is never worked out again. A project that fails
// doesn't stop the others, and the next pass tries it again. Each pass takes them in another order, so that a few slow
// ones can't use up every pass before the others get a turn. It also empties the details of weeks stored over 7 days ago.
//
// A week that isn't sure which events stopped fails too, since it might call a rename a stop. From 10:00 AM on it is
// stored as it is, so that a read that never works doesn't cost a project its email.
//
// It holds back a week in which pug itself may have lost events, because the email would tell people of its loss as
// theirs. The pass then fails, so that somebody looks, and the next one asks again.
func (j *Job) Pass(ctx context.Context, now time.Time) (Result, error) {
	var res Result
	var errs []error
	if err := j.write.ClearWeekSummaries(ctx, postgres.NewTimestamptz(now.Add(-keepDetails))); err != nil {
		errs = append(errs, recorded(ctx, fmt.Errorf("empty old weeks: %w", err)))
	}
	projects, err := j.read.ListWeekSummaryProjects(ctx)
	if err != nil {
		errs = append(errs, recorded(ctx, fmt.Errorf("list projects: %w", err)))
	}
	asked := map[insights.TimeWindow]bool{} // the spans of the weeks so far, and whether those are held back
	held := func(span insights.TimeWindow) bool {
		hold, ok := asked[span]
		if !ok {
			// One error for all the projects whose week it is.
			if err := j.lostEvents(ctx, span); err != nil {
				hold, errs = true, append(errs, err)
			}
			asked[span] = hold
		}
		return hold
	}
	for _, p := range projects {
		// One error for a pass out of time, not one for each project left.
		if err := ctx.Err(); err != nil {
			errs = append(errs, recorded(ctx, fmt.Errorf("cut short: %w", err)))
			break
		}
		if err := j.store(ctx, p, now, held, &res); err != nil {
			res.Failed++
			errs = append(errs, fmt.Errorf("project %s: %w", p.ID, err))
		}
	}
	slog.InfoContext(ctx, "weekly pass", slog.Int("due", res.Due), slog.Int("stored", res.Stored),
		slog.Int("quiet", res.Quiet), slog.Int("held", res.Held), slog.Int("failed", res.Failed))
	return res, errors.Join(errs...)
}

// lostEvents returns why the weeks of span are held back, nil when they aren't.
func (j *Job) lostEvents(ctx context.Context, span insights.TimeWindow) error {
	limited, cancel := context.WithTimeout(ctx, lossTimeout)
	defer cancel()
	if err := j.losses.LostEvents(limited, span.From, span.To); err != nil {
		return recorded(ctx, fmt.Errorf("hold back the weeks from %s UTC: %w", span.From.Format(time.DateTime), err))
	}
	return nil
}

// store stores p's last week when it is due, isn't stored yet and isn't held back.
func (j *Job) store(ctx context.Context, p dbread.ListWeekSummaryProjectsRow, now time.Time, held func(insights.TimeWindow) bool, res *Result) error {
	loc, err := tzx.Load(p.ReportingTimezone)
	if err != nil {
		return recorded(ctx, fmt.Errorf("load its time zone: %w", err))
	}
	monday, isDue := due(loc, now)
	if !isDue {
		return nil
	}
	week := postgres.NewDate(monday)
	stored, err := j.read.HasWeekSummary(ctx, dbread.HasWeekSummaryParams{ProjectID: p.ID, Week: week})
	if err != nil {
		return recorded(ctx, fmt.Errorf("look for its week: %w", err))
	}
	if stored {
		return nil
	}
	res.Due++
	if w := weekOf(loc, monday); held(insights.TimeWindow{From: w[0].UTC(), To: w[7].UTC()}) {
		res.Held++
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, projectTimeout)
	defer cancel()
	summary, sure, err := j.weeks.sumUp(ctx, Project{ID: p.ID, CreateTime: p.CreateTime.Time, Timezone: p.ReportingTimezone}, monday, now)
	if err != nil {
		return err // Recorded where it failed.
	}
	if _, settled := due(loc, now.Add(-settleAfter)); !sure && !settled {
		return errUnsure
	}
	forStorage(summary)
	details, err := protojson.Marshal(summary)
	if err != nil {
		return recorded(ctx, fmt.Errorf("encode its week: %w", err))
	}
	added, err := j.write.CreateWeekSummary(ctx, dbwrite.CreateWeekSummaryParams{
		ID:         xid.New().String(),
		ProjectID:  p.ID,
		Week:       week,
		Quiet:      summary.GetQuiet(),
		Details:    details,
		CreateTime: postgres.NewTimestamptz(now),
	})
	if err != nil {
		return recorded(ctx, fmt.Errorf("store its week: %w", err))
	}
	if added == 0 {
		return nil // Another pass stored it in the meantime.
	}
	res.Stored++
	if summary.GetQuiet() {
		res.Quiet++
	}
	return nil
}

// due returns the week that is due at now in loc, by its Monday, and whether one is.
func due(loc *time.Location, now time.Time) (monday time.Time, ok bool) {
	monday = LastWeek(loc, now)
	y, m, d := monday.AddDate(0, 0, 7).Date()
	from := time.Date(y, m, d, dueHour, 0, 0, 0, loc)
	return monday, !now.Before(from) && now.Before(from.Add(dueFor))
}

// forStorage takes out of s who wrote its notes, and from which app, since the copy outlives a note they delete.
func forStorage(s *findingsv1.WeekSummary) {
	for _, n := range slices.Concat(s.GetWorked(), s.GetWentWrong()) {
		n.ClearAuthorDisplayName()
		n.ClearClientHost()
	}
}

// recorded logs and records an error where it is found, and returns it.
func recorded(ctx context.Context, err error) error {
	slog.ErrorContext(ctx, "weekly pass step failed", slogx.Error(err))
	telemetry.RecordError(ctx, err)
	return err
}
