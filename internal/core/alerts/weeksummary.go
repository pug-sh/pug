package alerts

import (
	"fmt"
	"time"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/tzx"
)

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
