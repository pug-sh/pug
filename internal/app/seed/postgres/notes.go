package seed

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"

	chseed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	dbtypes "github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// SeedDemoNotes writes the notes of the demo's script (chseed.Notes) that began
// by now and that the project doesn't have yet, as the demo user.
func SeedDemoNotes(ctx context.Context, pg *pgxpool.Pool, project dbread.Project, now time.Time) error {
	tx, err := pg.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin the demo's notes: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	author, err := dbread.New(tx).GetCustomerByEmail(ctx, userEmail)
	if err != nil {
		return fmt.Errorf("find the demo user: %w", err)
	}
	// Two runs at once, such as the worker's and `pug seed`'s, would both find a
	// note missing and write it. The second waits here until it can see the first's.
	if _, err := tx.Exec(ctx, "SELECT 1 FROM projects WHERE id = $1 FOR NO KEY UPDATE", project.ID); err != nil {
		return fmt.Errorf("lock the demo project: %w", err)
	}
	// A note is known by its start, which no two of the script's share. Someone
	// else's can share it, since a note for a day starts at midnight too.
	rows, err := tx.Query(ctx, "SELECT start_time FROM annotations WHERE project_id = $1 AND author_id = $2", project.ID, author.ID)
	if err != nil {
		return fmt.Errorf("read the demo's notes: %w", err)
	}
	stored, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	if err != nil {
		return fmt.Errorf("read the demo's notes: %w", err)
	}
	for _, n := range chseed.Notes(project.CreateTime.Time, now) {
		if slices.ContainsFunc(stored, n.Start.Equal) {
			continue
		}
		if err := dbwrite.New(tx).CreateAnnotation(ctx, dbwrite.CreateAnnotationParams{
			ID: xid.New().String(), ProjectID: project.ID, AuthorID: author.ID,
			StartTime: dbtypes.NewTimestamptz(n.Start), EndTime: dbtypes.NewTimestamptz(n.End),
			Text: n.Text, Emoji: n.Emoji, Category: n.Category.String(),
		}); err != nil {
			return fmt.Errorf("write a demo note: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit the demo's notes: %w", err)
	}
	return nil
}
