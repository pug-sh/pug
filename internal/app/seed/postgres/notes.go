package seed

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	chseed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	"github.com/pug-sh/pug/internal/core/annotations"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// SeedDemoNotes writes the notes of the demo's script (chseed.Notes) that began
// by now and that the project doesn't have yet, as the demo user.
func SeedDemoNotes(ctx context.Context, pg *pgxpool.Pool, project dbread.Project, now time.Time) error {
	notes := chseed.Notes(project.CreateTime.Time, now)
	if len(notes) == 0 {
		return nil
	}
	author, err := dbread.New(pg).GetCustomerByEmail(ctx, userEmail)
	if err != nil {
		return fmt.Errorf("find the demo user: %w", err)
	}

	svc := annotations.NewService(pg)
	stored := map[int64]bool{} // by start, which no two of the script's notes share
	for token := ""; ; {
		page, next, err := svc.List(ctx, project.ID, notes[0].Start, notes[len(notes)-1].End, 500, token)
		if err != nil {
			return err
		}
		for _, n := range page {
			if n.GetOrigin() == annotationsv1.Origin_ORIGIN_PERSON {
				stored[n.GetStartTime().GetSeconds()] = true
			}
		}
		if next == "" {
			break
		}
		token = next
	}
	for _, n := range notes {
		if stored[n.Start.Unix()] {
			continue
		}
		if _, err := svc.Create(ctx, project.ID, author.ID, annotations.PersonNote{
			Text: n.Text, Start: n.Start, End: n.End, Emoji: n.Emoji, Category: n.Category,
		}); err != nil {
			return err
		}
	}
	return nil
}
