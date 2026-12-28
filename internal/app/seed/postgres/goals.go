package seed

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pug-sh/pug/internal/core/goals"
)

// SeedDemoGoals gives the demo the goals that it doesn't have yet.
func SeedDemoGoals(ctx context.Context, pg *pgxpool.Pool, projectID string) error {
	svc := goals.NewService(pg, nil)
	for _, g := range []struct{ name, event string }{
		{"Sign up", "signup"}, {"Try the Pug Club", "trial_started"}, {"Place an order", "purchase"},
	} {
		if _, err := svc.Create(ctx, projectID, g.name, efilter(g.event)); err != nil && !errors.Is(err, goals.ErrNameTaken) {
			return fmt.Errorf("add the demo's goal %q: %w", g.name, err)
		}
	}
	return nil
}
