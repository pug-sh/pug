package seed

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/ideas"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// SeedDemoIdeas writes down the ideas of the shop's owner, as the demo user, in a demo that hasn't had them yet. A deleted idea keeps its
// row, so it counts, and none that somebody removes comes back.
func SeedDemoIdeas(ctx context.Context, pg *pgxpool.Pool, projectID string) error {
	comesBack := ideasv1.Outcome_builder{SecondWeekReturn: &ideasv1.SecondWeekReturn{}}.Build()
	orders := ideasv1.Outcome_builder{SameDayEvent: ideasv1.SameDayEvent_builder{Event: efilter("purchase")}.Build()}.Build()
	all := []struct {
		event   string
		outcome *ideasv1.Outcome
	}{
		{"wishlist_added", comesBack}, {"help_article_viewed", comesBack}, {"video_started", orders},
	}
	var had int
	if err := pg.QueryRow(ctx, "SELECT count(*) FROM ideas WHERE project_id = $1", projectID).Scan(&had); err != nil {
		return fmt.Errorf("count the demo's ideas: %w", err)
	}
	if had >= len(all) {
		return nil
	}
	owner, err := dbread.New(pg).GetCustomerByEmail(ctx, userEmail)
	if err != nil {
		return fmt.Errorf("find the demo user: %w", err)
	}
	svc := ideas.NewService(pg, nil, goals.NewService(pg, nil))
	for _, i := range all {
		if _, err := svc.Create(ctx, projectID, owner.ID, efilter(i.event), i.outcome); err != nil {
			return fmt.Errorf("write down the demo's idea about %s: %w", i.event, err)
		}
	}
	return nil
}
