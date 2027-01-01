// Package rolluprepair is the operator CLI behind `pug clickhouse repair-rollups`.
package rolluprepair

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pug-sh/pug/internal/app/cron"
	corerepair "github.com/pug-sh/pug/internal/core/insights/rolluprepair"
)

// Options says what Repair looks at, and whether it corrects that. The zero Options lists everything.
type Options struct {
	ProjectID, Kind string // one project, and one kind of event
	// From and To are the first and the last day, as midnight UTC.
	From, To time.Time
	Apply    bool
}

// Repair lists where an event rollup counts otherwise than events does, by project, event and day, and with Apply corrects it.
// A rollup that it can't correct now doesn't keep it from the other one. To correct, it takes the lock of `pug cron repair-rollups`,
// and only then it uses Postgres.
func Repair(ctx context.Context, ch driver.Conn, pgW *pgxpool.Pool, out io.Writer, opts Options) error {
	if !opts.Apply {
		return repair(ctx, ch, out, opts)
	}
	err := cron.WithLock(ctx, pgW, cron.JobRepairRollups, func(ctx context.Context) error { return repair(ctx, ch, out, opts) })
	if errors.Is(err, cron.ErrLockHeld) {
		return errors.New("another repair is running, so run this again in a few minutes")
	}
	return err
}

func repair(ctx context.Context, ch driver.Conn, out io.Writer, opts Options) error {
	c := &command{repairer: corerepair.New(ch), out: tabwriter.NewWriter(out, 0, 0, 2, ' ', 0), opts: opts}
	var errs []error
	for _, r := range []struct {
		name   string
		rollup corerepair.Rollup
	}{
		{"30-minute rollup", corerepair.HalfHours},
		{"daily rollup", corerepair.Days},
	} {
		if err := errors.Join(c.repair(ctx, r.name, r.rollup), c.out.Flush()); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.name, err))
		}
	}
	return errors.Join(errs...)
}

type command struct {
	repairer *corerepair.Repairer
	out      *tabwriter.Writer
	opts     Options
	begun    bool // whether it has printed anything
}

func (c *command) repair(ctx context.Context, name string, rollup corerepair.Rollup) error {
	before, err := c.repairer.State(ctx, rollup)
	if err != nil {
		return err
	}
	if before.Busy != "" {
		return errors.New(before.Busy)
	}
	scope := corerepair.Scope{ProjectID: c.opts.ProjectID, Kind: c.opts.Kind, From: c.opts.From, To: c.opts.To}
	if !scope.To.IsZero() {
		scope.To = scope.To.AddDate(0, 0, 1)
	}
	groups, err := c.repairer.Find(ctx, rollup, scope)
	if err != nil {
		return err
	}

	if c.begun {
		fmt.Fprintln(c.out)
	}
	c.begun = true
	fmt.Fprintln(c.out, name)
	if len(groups) == 0 {
		fmt.Fprintln(c.out, "Nothing is off.")
		return nil
	}
	c.list(groups)
	if !c.opts.Apply {
		fmt.Fprintln(c.out, "Nothing was changed. Run this again with --apply to correct it.")
		return nil
	}
	if c.opts.ProjectID == "" {
		if groups, err = c.leaveOutLosses(ctx, rollup, groups); err != nil || len(groups) == 0 {
			return err
		}
	}
	if err := c.out.Flush(); err != nil { // a correction can take minutes
		return err
	}

	if err := c.repairer.Correct(ctx, rollup, groups); err != nil {
		return err
	}
	after, err := c.repairer.State(ctx, rollup)
	if err != nil {
		return err
	}
	if after != before {
		return errors.New("a rebuild or a delete began meanwhile, so run this again")
	}
	corrected := map[corerepair.Group]bool{}
	for _, g := range groups {
		corrected[uncounted(g)] = true
	}
	off, err := c.repairer.Find(ctx, rollup, scope)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(off, func(g corerepair.Group) bool { return corrected[uncounted(g)] }) {
		fmt.Fprintln(c.out, "Corrected, except where an event has just arrived. Run this again in a few minutes.")
		return nil
	}
	fmt.Fprintln(c.out, "Corrected.")
	return nil
}

// uncounted is g without its counts.
func uncounted(g corerepair.Group) corerepair.Group {
	g.Stored, g.Counted = 0, 0
	return g
}

// list prints groups, those of one day together.
func (c *command) list(groups []corerepair.Group) {
	days := map[corerepair.Group]*corerepair.Group{}
	var rows []*corerepair.Group
	for _, g := range groups {
		day := uncounted(g)
		day.Start = day.Start.Truncate(24 * time.Hour)
		if days[day] == nil {
			days[day] = new(day)
			rows = append(rows, days[day])
		}
		days[day].Stored += g.Stored
		days[day].Counted += g.Counted
	}
	slices.SortFunc(rows, func(a, b *corerepair.Group) int {
		return cmp.Or(a.Start.Compare(b.Start), cmp.Compare(a.ProjectID, b.ProjectID), cmp.Compare(a.Kind, b.Kind))
	})
	fmt.Fprintln(c.out, "PROJECT\tEVENT\tDAY\tSTORED\tCOUNTED")
	for _, r := range rows {
		fmt.Fprintf(c.out, "%s\t%s\t%s\t%d\t%d\n", r.ProjectID, r.Kind, r.Start.Format(time.DateOnly), r.Stored, r.Counted)
	}
}

// leaveOutLosses returns groups without the months of which a correction would take off more than half, and names those.
func (c *command) leaveOutLosses(ctx context.Context, rollup corerepair.Rollup, groups []corerepair.Group) ([]corerepair.Group, error) {
	losses, err := c.repairer.Losses(ctx, rollup, groups)
	if err != nil {
		return nil, err
	}
	for _, l := range losses {
		fmt.Fprintf(c.out, "Left out: %[1]s's %[2]s, which would lose %[3]d of its %[4]d events. If that is right, run this again with --project %[1]s.\n",
			l.ProjectID, l.Month.Format("January 2006"), l.TooMany, l.Counted)
	}
	return slices.DeleteFunc(groups, func(g corerepair.Group) bool {
		return slices.ContainsFunc(losses, func(l corerepair.Loss) bool { return l.ProjectID == g.ProjectID && l.Month.Equal(g.Month()) })
	}), nil
}
