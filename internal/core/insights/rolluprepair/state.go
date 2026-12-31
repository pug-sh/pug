package rolluprepair

import (
	"context"
	"fmt"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
)

// State is what else is at work on a rollup. Two equal ones mean that no rebuild and no mutation has begun between them.
type State struct {
	// Busy says why the rollup can't be corrected now, and is empty when it can. A correction written meanwhile would outlive the rows
	// that it is about, or count a deleted project's events again.
	Busy  string
	begun string
}

// State reads it from ClickHouse's system tables.
func (r *Repairer) State(ctx context.Context, in Rollup) (State, error) {
	var s State
	if in == HalfHours {
		if err := r.each(ctx, rollup30m.BuildIDQuery(), func(rows driver.Rows) error { return rows.Scan(&s.begun) }); err != nil {
			return State{}, failed(ctx, "look for "+rollup30m.View, err)
		}
		if s.begun == "" {
			s.Busy = "it isn't built, or is being rebuilt"
		}
	}
	for _, table := range []string{"events", in.Table} {
		var unfinished, newest uint64
		if err := r.each(ctx, chq.NewQuery().
			Select("countIf(NOT is_done)", "max(toUInt64OrZero(extract(mutation_id, '[0-9]+')))").
			From("system.mutations").
			Where(chq.RawCond("database = currentDatabase()"), chq.Eq("table", table)),
			func(rows driver.Rows) error { return rows.Scan(&unfinished, &newest) }); err != nil {
			return State{}, failed(ctx, "look for the mutations of "+table, err)
		}
		if unfinished > 0 && s.Busy == "" {
			s.Busy = "ClickHouse hasn't finished a delete or another mutation of " + table
		}
		s.begun += fmt.Sprintf("/%d", newest)
	}
	return s, nil
}
