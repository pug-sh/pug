package seed

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/ideas"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// SeedDemoIdeas writes down the ideas of the shop's owner, as the demo user, in a demo that hasn't had any yet, whatever pug has tried
// there by itself. A deleted idea keeps its row, so none that somebody removes comes back.
func SeedDemoIdeas(ctx context.Context, db DB, projectID string) error {
	comesBack := ideasv1.Outcome_builder{SecondWeekReturn: &ideasv1.SecondWeekReturn{}}.Build()
	orders := ideasv1.Outcome_builder{SameDayEvent: ideasv1.SameDayEvent_builder{Event: efilter("purchase")}.Build()}.Build()
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		// Whoever adds an idea holds this lock, so one that they add and remove just now counts as well.
		if err := dbwrite.New(tx).LockProjectForIdeas(ctx, projectID); err != nil {
			return fmt.Errorf("lock the demo's project: %w", err)
		}
		var had bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM ideas WHERE project_id = $1 AND NOT found)", projectID).Scan(&had); err != nil {
			return fmt.Errorf("look for the demo's ideas: %w", err)
		}
		if had {
			return nil
		}
		owner, err := dbread.New(tx).GetCustomerByEmail(ctx, userEmail)
		if err != nil {
			return fmt.Errorf("find the demo user: %w", err)
		}
		svc := ideas.NewService(tx, nil, goals.NewService(tx, nil))
		for _, i := range []struct {
			event   string
			outcome *ideasv1.Outcome
		}{
			{"wishlist_added", comesBack}, {"help_article_viewed", comesBack}, {"video_started", orders},
		} {
			if _, err := svc.Create(ctx, projectID, owner.ID, efilter(i.event), i.outcome); err != nil {
				return fmt.Errorf("write down the demo's idea about %s: %w", i.event, err)
			}
		}
		return nil
	})
}
