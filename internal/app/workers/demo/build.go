package demo

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	seed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/notes"
	"github.com/pug-sh/pug/internal/core/releases"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

const (
	oneDay = 24 * time.Hour
	// appLooksEvery is how often pug looks for a new version of the shop's app on a past day.
	appLooksEvery = 4 * time.Hour
	// logEvery is how many days of history a line in the log stands for.
	logEvery = 10
	// playEvery is how often Play writes.
	playEvery = 5 * time.Second
)

// allNotes switches every kind of note on, whatever the settings of the notes job say, which only that job has.
var allNotes = notes.Config{
	TrafficSources: true, TrafficGaps: true, Milestones: true, PageLaunches: true, ContentLaunches: true, CookielessShifts: true, Releases: true,
}

// BuildOptions says how Build writes a history.
type BuildOptions struct {
	Months int  // how long the history of a new demo is
	Rest   bool // after each day for as long as it took, so other projects' queries get their turn

	size float64          // the shop's, which is 1 unless a test says otherwise
	now  func() time.Time // time.Now, unless a test says otherwise
}

// Demo is a demo that is written up to its player's time.
type Demo struct {
	lock      *Lock
	pg        *pgxpool.Pool
	projectID string
	script    *seed.Script
	player    *seed.Player
	now       func() time.Time
}

// Build brings a demo of the script's up to now, from wherever the last one to write it stopped. While it isn't finished, pug's own rules
// look at each day once it is written, as they would have that night, and at the end the demo becomes the one that visitors get.
func Build(
	ctx context.Context, lock *Lock, pg *pgxpool.Pool, ch *chdb.Conn, project dbread.Project, kind pgseed.Kind, opts BuildOptions,
) (*Demo, error) {
	if opts.size == 0 {
		opts.size = 1
	}
	if opts.now == nil {
		opts.now = time.Now
	}
	finished, start := kind == pgseed.Finished, project.CreateTime.Time.UTC()
	if !finished {
		first, err := seed.FirstEvent(ctx, ch, project.ID)
		if err != nil {
			return nil, err
		}
		if first.IsZero() {
			start = seed.HistoryStart(opts.now(), opts.Months)
			// Only now, so one that somebody removes stays removed.
			if err := pgseed.SeedDemoGoals(ctx, pg, project.ID); err != nil {
				return nil, err
			}
		} else {
			start = seed.HistoryStart(first, 0)
		}
	}
	script := &seed.Script{ProjectID: project.ID, Start: start, Size: opts.size}
	player, err := seed.NewPlayer(ctx, ch, script, opts.now())
	if err != nil {
		return nil, err
	}
	d := &Demo{lock: lock, pg: pg, projectID: project.ID, script: script, player: player, now: opts.now}
	slog.InfoContext(ctx, "bringing the demo up to now", slog.String("project_id", project.ID),
		slog.Time("start", start), slog.Time("from", player.At()))
	if !finished {
		if err := d.writeDays(ctx, ch, opts.Rest); err != nil {
			return nil, err
		}
	}
	if err := d.writeUntil(ctx, d.now()); err != nil {
		return nil, err
	}
	if !finished {
		if err := pgseed.FinishDemo(ctx, pg, project.ID, start); err != nil {
			return nil, err
		}
		slog.InfoContext(ctx, "the demo is finished", slog.String("project_id", project.ID))
	}
	// Not before, or the nightly job could test them on a part of the history. A demo that was finished without them gets them too.
	if err := pgseed.SeedDemoIdeas(ctx, pg, project.ID); err != nil {
		return nil, err
	}
	return d, nil
}

// Play writes what happens in the shop as it happens, until ctx is done.
func (d *Demo) Play(ctx context.Context) error {
	for {
		if err := d.writeUntil(ctx, d.now()); err != nil {
			return err
		}
		if pause(ctx, playEvery) != nil {
			return nil
		}
	}
}

// writeDays writes each day that is over, and lets pug look at it before the next one.
func (d *Demo) writeDays(ctx context.Context, ch *chdb.Conn, rest bool) error {
	look := notes.NewService(ch, d.pg, coreannotations.NewService(d.pg), allNotes)
	apps := releases.NewService(ch, d.pg)
	for {
		day := d.player.At().Truncate(oneDay)
		end := day.Add(oneDay)
		if end.After(d.now()) {
			return nil
		}
		began := time.Now()
		if err := d.writeUntil(ctx, end); err != nil {
			return err
		}
		for at := day; at.Before(end); at = at.Add(appLooksEvery) {
			if err := apps.LookAtApps(ctx, d.projectID, at.Add(-appLooksEvery), at); err != nil {
				return fmt.Errorf("look at the shop's app on %s: %w", at, err)
			}
		}
		if err := look.Look(ctx, notes.Project{ID: d.projectID, Loc: time.UTC, Created: d.script.Start}, end.Add(-time.Millisecond)); err != nil {
			return fmt.Errorf("look at %s in the shop: %w", day.Format(time.DateOnly), err)
		}
		if n := int(end.Sub(d.script.Start) / oneDay); n%logEvery == 0 {
			slog.InfoContext(ctx, "part of the demo's history is written", slog.String("project_id", d.projectID), slog.Int("days", n))
		}
		if rest {
			if err := pause(ctx, time.Since(began)); err != nil {
				return err
			}
		}
	}
}

// writeUntil writes what happens before until, and the notes that the shop's owner has made by then.
func (d *Demo) writeUntil(ctx context.Context, until time.Time) error {
	for after := d.player.At(); after.Before(until); after = d.player.At() {
		if err := d.lock.check(ctx, d.projectID); err != nil {
			return err
		}
		if err := d.player.Step(ctx, until); err != nil {
			return err
		}
		if err := pgseed.SeedDemoNotes(ctx, d.pg, d.projectID, d.script.Notes(after, d.player.At())); err != nil {
			return err
		}
	}
	return nil
}

// pause waits for d, or until ctx is done, which is its error.
func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
