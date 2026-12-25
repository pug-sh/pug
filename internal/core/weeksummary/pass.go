package weeksummary

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

const (
	// dueHour is when last week is due on a Monday, by the project's clock, and dueFor how long it stays so.
	dueHour = 8
	dueFor  = 24 * time.Hour
	// projectTimeout keeps a project whose counts are slow from using up the pass.
	projectTimeout = 2 * time.Minute
	// keepDetails is how long a stored week keeps its details. An email about it is given up long before.
	keepDetails = 7 * 24 * time.Hour
)

// Job stores the weeks that are due, for the weekly email.
type Job struct {
	read  *dbread.Queries
	write *dbwrite.Queries
	weeks *Service
}

// NewJob returns the job that stores the weeks that are due. It reads from the writer too, so that it sees every week
// that is stored.
func NewJob(pgW *pgxpool.Pool, weeks *Service) *Job {
	return &Job{read: dbread.New(pgW), write: dbwrite.New(pgW), weeks: weeks}
}

// Result counts the projects whose week was due and not stored yet, and what became of them. Quiet weeks are stored too.
type Result struct{ Due, Stored, Quiet, Failed int }

// Pass stores last week for each live project where someone turned the weekly email on, from 8:00 AM on Monday by its
// clock and for a day, quiet or not. A week that is stored is never worked out again. A project that fails doesn't stop
// the others, and the next pass tries it again. Each pass takes them in another order, so that a few slow ones can't use
// up every pass before the others get a turn. It also empties the details of weeks stored over seven days ago.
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
	for _, p := range projects {
		// One error for a pass out of time, not one for each project left.
		if err := ctx.Err(); err != nil {
			errs = append(errs, recorded(ctx, fmt.Errorf("cut short: %w", err)))
			break
		}
		if err := j.store(ctx, p, now, &res); err != nil {
			res.Failed++
			errs = append(errs, fmt.Errorf("project %s: %w", p.ID, err))
		}
	}
	slog.InfoContext(ctx, "weekly pass", slog.Int("due", res.Due), slog.Int("stored", res.Stored),
		slog.Int("quiet", res.Quiet), slog.Int("failed", res.Failed))
	return res, errors.Join(errs...)
}

// store stores p's last week when it is due and isn't stored yet.
func (j *Job) store(ctx context.Context, p dbread.ListWeekSummaryProjectsRow, now time.Time, res *Result) error {
	ctx, cancel := context.WithTimeout(ctx, projectTimeout)
	defer cancel()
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
	summary, err := j.weeks.Summarize(ctx, Project{ID: p.ID, CreateTime: p.CreateTime.Time, Timezone: p.ReportingTimezone}, monday, now)
	if err != nil {
		return err // Recorded where it failed.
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

// forStorage takes out of s who wrote its notes, and from which app, since the copy outlives a note they delete. It also
// takes out the NULs, which anyone can put in a referrer or a path, and jsonb refuses.
func forStorage(s *findingsv1.WeekSummary) {
	for _, n := range slices.Concat(s.GetWorked(), s.GetWentWrong()) {
		n.ClearAuthorDisplayName()
		n.ClearClientHost()
	}
	for _, c := range s.GetChanges() {
		c.SetValue(strings.ReplaceAll(c.GetValue(), "\x00", ""))
		values := c.GetSteadyValues()
		for i, v := range values {
			values[i] = strings.ReplaceAll(v, "\x00", "")
		}
	}
}

// recorded logs and records an error where it is found, and returns it.
func recorded(ctx context.Context, err error) error {
	slog.ErrorContext(ctx, "weekly pass step failed", slogx.Error(err))
	telemetry.RecordError(ctx, err)
	return err
}
