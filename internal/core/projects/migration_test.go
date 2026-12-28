package projects_test

import (
	"testing"

	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

// Every project had a recordings cap until 058, 5,000 unless an admin changed it. Only
// a changed one still holds the project back.
func TestMigration058KeepsAChosenCap(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	ctx := t.Context()
	w := dbwrite.New(pg.PgW)
	org, err := w.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: xid.New().String(), DisplayName: "acme"})
	if err != nil {
		t.Fatalf("CreateOrg: %v", err)
	}
	caps := map[string]int64{xid.New().String(): 5000, xid.New().String(): 300, xid.New().String(): 0}
	for id := range caps {
		if _, err := w.CreateProject(ctx, dbwrite.CreateProjectParams{ID: id, OrgID: org.ID, DisplayName: id}); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
	}

	migrations := testutil.PostgresMigrations(t, pg)
	if _, err := migrations.DownTo(ctx, 57); err != nil {
		t.Fatalf("migrate down to 057: %v", err)
	}
	for id, limit := range caps {
		if _, err := pg.PgW.Exec(ctx, "update projects set recording_monthly_cap = $1 where id = $2", limit, id); err != nil {
			t.Fatalf("set a cap of %d: %v", limit, err)
		}
	}
	if _, err := migrations.UpByOne(ctx); err != nil {
		t.Fatalf("apply 058: %v", err)
	}
	for id, limit := range caps {
		var capped bool
		var got int64
		if err := pg.PgW.QueryRow(ctx, "select recording_capped, recording_monthly_cap from projects where id = $1", id).
			Scan(&capped, &got); err != nil {
			t.Fatalf("read the project capped at %d: %v", limit, err)
		}
		if capped != (limit != 5000) || got != limit {
			t.Errorf("a cap of %d reads as %d, in force %t", limit, got, capped)
		}
	}
}
