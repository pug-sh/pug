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

// SeedDemoNotes writes those of notes that the project doesn't have yet, as the
// demo user. Only whoever holds the demo's lock may call it, since two at once
// could each write a note.
func SeedDemoNotes(ctx context.Context, pg *pgxpool.Pool, projectID string, notes []chseed.Note) error {
	if len(notes) == 0 {
		return nil
	}
	tx, err := pg.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin the demo's notes: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	author, err := dbread.New(tx).GetCustomerByEmail(ctx, userEmail)
	if err != nil {
		return fmt.Errorf("find the demo user: %w", err)
	}
	// A note is known by its start, which no two of the script's share. Someone
	// else's can share it, since a note for a day starts at midnight too.
	rows, err := tx.Query(ctx, "SELECT start_time FROM annotations WHERE project_id = $1 AND author_id = $2", projectID, author.ID)
	if err != nil {
		return fmt.Errorf("read the demo's notes: %w", err)
	}
	stored, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	if err != nil {
		return fmt.Errorf("read the demo's notes: %w", err)
	}
	for _, n := range notes {
		if slices.ContainsFunc(stored, n.Start.Equal) {
			continue
		}
		if err := dbwrite.New(tx).CreateAnnotation(ctx, dbwrite.CreateAnnotationParams{
			ID: xid.New().String(), ProjectID: projectID, AuthorID: author.ID,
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
