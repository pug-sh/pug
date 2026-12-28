package seed

import (
	"context"
	"fmt"

	"github.com/pug-sh/pug/internal/core/goals"
)

func seedDemoGoals(ctx context.Context, db DB, projectID string) error {
	svc := goals.NewService(db, nil)
	for _, g := range []struct{ name, event string }{
		{"Sign up", "signup"}, {"Try the Pug Club", "trial_started"}, {"Place an order", "purchase"},
	} {
		if _, err := svc.Create(ctx, projectID, g.name, efilter(g.event)); err != nil {
			return fmt.Errorf("add the demo's goal %q: %w", g.name, err)
		}
	}
	return nil
}
