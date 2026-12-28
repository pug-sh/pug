package seed

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	chseed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// DB is a pool, or the connection that holds the demo's lock. What is written through that one fails once the lock is lost.
type DB interface {
	dbwrite.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// A demo has these two rows in cron_state, with its project's id after the name. ClickHouse can't tell instead: the project's public key
// lets anyone send events, with any id and time. ListReleaseProjects reads the start as well.
const (
	startTask   = "demo.start."
	writtenTask = "demo.written."
)

// DemoProgress returns when the history of a demo starts, and the time up to which it is written. Before BeginDemo both are zero.
func DemoProgress(ctx context.Context, db dbread.DBTX, projectID string) (start, written time.Time, err error) {
	for task, at := range map[string]*time.Time{startTask: &start, writtenTask: &written} {
		row, err := dbread.New(db).GetCronState(ctx, task+projectID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, time.Time{}, fmt.Errorf("read how far the demo is written: %w", err)
		}
		*at = row.LastRunAt.Time.UTC()
	}
	return start, written, nil
}

// BeginDemo sets the start of a demo's history, which it is written up to so far, and gives the demo its goals. It is called once, so a
// goal that somebody removes stays removed.
func BeginDemo(ctx context.Context, db DB, projectID string, start time.Time) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := seedDemoGoals(ctx, tx, projectID); err != nil {
			return err
		}
		if err := saveTime(ctx, tx, startTask+projectID, start); err != nil {
			return err
		}
		return saveTime(ctx, tx, writtenTask+projectID, start)
	})
}

// SaveProgress says that a demo is written up to at, and writes the notes that its owner has made since the last time. The next run asks
// only for later ones, so a note that somebody removes stays removed.
func SaveProgress(ctx context.Context, db DB, projectID string, at time.Time, notes []chseed.Note) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := SeedDemoNotes(ctx, tx, projectID, notes); err != nil {
			return err
		}
		return saveTime(ctx, tx, writtenTask+projectID, at)
	})
}

func saveTime(ctx context.Context, tx pgx.Tx, task string, at time.Time) error {
	if err := dbwrite.New(tx).MarkCronRun(ctx, dbwrite.MarkCronRunParams{Task: task, LastRunAt: postgres.NewTimestamptz(at)}); err != nil {
		return fmt.Errorf("save the time of %s: %w", task, err)
	}
	return nil
}
