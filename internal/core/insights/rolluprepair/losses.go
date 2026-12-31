package rolluprepair

import (
	"context"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

// Loss is a project's month of which a correction would take off more than half.
type Loss struct {
	ProjectID string
	Month     time.Time // its first day, as midnight UTC
	// Counted is how many events the rollup counts in the month, and TooMany how many of them would go.
	Counted, TooMany int64
}

// Losses lists the months of which Correct would take off more than half. What it would add to them doesn't count, since that may
// have to wait for a later repair. Copies are seldom that many, unless a queue has delivered a batch over and over. Events that
// somebody deleted look the same, and their counts may still be wanted.
func (r *Repairer) Losses(ctx context.Context, in Rollup, groups []Group) ([]Loss, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	type month struct {
		projectID string
		start     time.Time
	}
	tooMany := map[month]int64{}
	for _, g := range groups {
		tooMany[month{g.ProjectID, g.Month()}] += max(0, g.Counted-g.Stored)
	}
	first, last := span(groups)
	rows, _ := in.between(monthOf(first), monthOf(last).AddDate(0, 1, 0))
	ctx, cancel, err := r.gently(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	var losses []Loss
	if err := r.each(ctx, chq.NewQuery().
		Select("project_id", "toStartOfMonth("+in.start+") AS month", "sum("+net+")").
		From(in.Table). // puglint:exempt (groups can be of any project)
		Where(rows, chq.Eq("dim_name", "$__total__")).
		GroupBy("project_id", "month").
		OrderBy("month", "project_id"),
		func(rows driver.Rows) error {
			var l Loss
			if err := rows.Scan(&l.ProjectID, &l.Month, &l.Counted); err != nil {
				return err
			}
			l.Month = inUTC(l.Month)
			l.TooMany = tooMany[month{l.ProjectID, l.Month}]
			if 2*l.TooMany > l.Counted {
				losses = append(losses, l)
			}
			return nil
		}); err != nil {
		return nil, failed(ctx, "count the months of "+in.Table, err)
	}
	return losses, nil
}
