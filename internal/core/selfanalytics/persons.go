package selfanalytics

import (
	"context"
	"time"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// demoEmails are the demo's accounts, whom nothing is told of.
var demoEmails = []string{coreauth.DemoUserEmail, coreauth.DemoViewerEmail, coreauth.DemoAdminEmail}

// subject is what an event is about: a customer, or an organization, for which its first admin stands.
type subject struct{ customerID, orgID string }

// silent reports whether nothing may be sent about what happened to somebody at that time: anything while they are opted out, and
// whatever is from before they opted in again.
func silent(person dbread.ListToldPersonsRow, at time.Time) bool {
	return person.OptedOut || at.Before(person.AnalyticsOptInTime.Time)
}

// persons returns whom the events about each subject are told of. A subject that is missing has nobody, or is the demo's.
// For the others, silent says what may be sent (see ListToldPersons).
func persons(ctx context.Context, r *dbread.Queries, subjects []subject) (map[subject]dbread.ListToldPersonsRow, error) {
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
		return nil, failed(ctx, "look up whom events are told of", err)
	}
	told := make(map[subject]dbread.ListToldPersonsRow, len(rows))
	for _, row := range rows {
		about := subject{orgID: row.OrgID}
		if row.OrgID == "" {
			about = subject{customerID: row.CustomerID}
		}
		told[about] = row
	}
	return told, nil
}
