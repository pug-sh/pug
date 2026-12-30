package selfanalytics

import (
	"context"
	"fmt"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// demoEmails are the demo's accounts, whom nothing is told of.
var demoEmails = []string{coreauth.DemoUserEmail, coreauth.DemoViewerEmail, coreauth.DemoAdminEmail}

// subject is what an event is about: a customer, or an organization, for which its first admin stands.
type subject struct{ customerID, orgID string }

// persons returns the customer whom the events about each subject are told of. A subject without one has nobody, or somebody
// who is left out (see ListToldPersons).
func persons(ctx context.Context, r *dbread.Queries, subjects []subject) (map[subject]string, error) {
	params := dbread.ListToldPersonsParams{DemoEmails: demoEmails}
	for _, s := range subjects {
		if s.orgID != "" {
			params.OrgIds = append(params.OrgIds, s.orgID)
		} else {
			params.CustomerIds = append(params.CustomerIds, s.customerID)
		}
	}
	rows, err := r.ListToldPersons(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("look up whom events are told of: %w", err)
	}
	told := make(map[subject]string, len(rows))
	for _, row := range rows {
		about := subject{orgID: row.OrgID}
		if row.OrgID == "" {
			about = subject{customerID: row.CustomerID}
		}
		told[about] = row.CustomerID
	}
	return told, nil
}
