package alerts

import (
	"context"
	"errors"
	"fmt"
	"time"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/deps/postgres"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/tzx"
)

// queueWeeks queues the emails about each week that stood out. Unless the kind is
// sent, it only logs.
func (s *Service) queueWeeks(ctx context.Context, sent bool, now time.Time, res *Result) error {
	weeks, err := s.read.ListAlertWeeks(ctx, postgres.NewTimestamptz(now.Add(-maxAge)))
	if err != nil {
		return recorded(ctx, fmt.Errorf("list weeks: %w", err))
	}
	res.Weeks = len(weeks)
	var errs []error
	for _, w := range weeks {
		if ctx.Err() != nil {
			break
		}
		if _, err := s.queue(ctx, news{kind: WeekSummary, projectID: w.ProjectID, id: w.ID}, sent, now, res); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// weekAlert is what an email about a week says. Its days are in the zone they were
// counted in, whatever the project's is by now.
func weekAlert(e dbread.GetPendingAlertEmailRow, cfg PassConfig) (coreemail.WeekSummary, error) {
	w := &findingsv1.WeekSummary{}
	if err := decode(e.SubjectID, e.Details, w); err != nil {
		return coreemail.WeekSummary{}, err
	}
	loc, err := tzx.Load(w.GetTimeZone())
	if err != nil {
		return coreemail.WeekSummary{}, fmt.Errorf("load the zone of week %s: %w", e.SubjectID, err)
	}
	// The app reads the end of a chart's window as its last day, so it stops short
	// of the next Monday.
	from, to := w.GetTimeRange().GetFrom().AsTime(), w.GetTimeRange().GetTo().AsTime().Add(-time.Millisecond)
	chart := cfg.chartURL(e.ProjectID, from, to, insightsv1.Granularity_GRANULARITY_DAY)
	return coreemail.NewWeekSummary(e.ProjectName, w, loc, chart, cfg.unsubscribeURL(e)), nil
}
