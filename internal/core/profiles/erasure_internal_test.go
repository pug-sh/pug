package profiles

import (
	"context"
	"testing"

	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/rs/xid"
)

// TestComplianceRequests_OpenStatusUniqueIndex pins finding I2: the partial unique
// indexes reject a second OPEN (pending/processing) request for the same subject,
// and isComplianceOpenRequestConflict recognizes the violation so the prelude can
// return the winner instead of erroring. Covers both the external_id and
// profile_id indexes.
func TestComplianceRequests_OpenStatusUniqueIndex(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	projectID := seedProjectInternal(t, ctx, pg)
	svc := NewService(pg.PgW, nil)

	cases := []struct {
		name   string
		params dbwrite.CreateComplianceRequestParams
	}{
		{"external_id", dbwrite.CreateComplianceRequestParams{ExternalID: postgres.NewOptionalText("dup@example.com")}},
		{"profile_id", dbwrite.CreateComplianceRequestParams{ProfileID: postgres.NewOptionalText(xid.New().String())}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first := tc.params
			first.ID, first.ProjectID, first.Kind = xid.New().String(), projectID, string(ComplianceKindErase)
			if _, err := svc.write.CreateComplianceRequest(ctx, first); err != nil {
				t.Fatalf("first insert: %v", err)
			}
			second := tc.params
			second.ID, second.ProjectID, second.Kind = xid.New().String(), projectID, string(ComplianceKindErase)
			_, err := svc.write.CreateComplianceRequest(ctx, second)
			if err == nil {
				t.Fatal("second open insert for same subject succeeded, want unique violation")
			}
			if !isComplianceOpenRequestConflict(err) {
				t.Errorf("isComplianceOpenRequestConflict(%v) = false, want true", err)
			}
		})
	}
}

func seedProjectInternal(t *testing.T, ctx context.Context, pg *testutil.TestPostgres) string {
	t.Helper()
	orgID := xid.New().String()
	projectID := xid.New().String()
	if _, err := pg.PgW.Exec(ctx, `INSERT INTO orgs (id, display_name) VALUES ($1, $2)`, orgID, "test-org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pg.PgW.Exec(ctx,
		`INSERT INTO projects (id, org_id, display_name) VALUES ($1, $2, $3)`,
		projectID, orgID, "test-project",
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	return projectID
}
