package dashboards

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/rs/xid"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/sharelinks"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestDbwriteShareToDbread_FieldParity fails the build if the read/write
// dashboard_shares structs drift in field count: a forgotten field in
// dbwriteShareToDbread compiles cleanly but silently zeroes a column.
func TestDbwriteShareToDbread_FieldParity(t *testing.T) {
	r := reflect.TypeFor[dbread.DashboardShare]().NumField()
	w := reflect.TypeFor[dbwrite.DashboardShare]().NumField()
	if r != w {
		t.Fatalf("dbread.DashboardShare has %d fields, dbwrite has %d: keep dbwriteShareToDbread in sync", r, w)
	}
}

func newShareTestService(t *testing.T) (*Service, *testutil.TestPostgres) {
	t.Helper()
	db := testutil.SetupPostgres(t)
	return NewService(db.PgRO, db.PgW), db
}

func seedProject(t *testing.T, ctx context.Context, db *testutil.TestPostgres) string {
	t.Helper()
	orgID := xid.New().String()
	projectID := xid.New().String()
	if _, err := db.PgW.Exec(ctx, `INSERT INTO orgs (id, display_name) VALUES ($1, $2)`, orgID, "org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := db.PgW.Exec(ctx,
		`INSERT INTO projects (id, org_id, display_name) VALUES ($1, $2, $3)`,
		projectID, orgID, "proj"); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	return projectID
}

func countShares(t *testing.T, ctx context.Context, db *testutil.TestPostgres, dashboardID string) int {
	t.Helper()
	var n int
	if err := db.PgW.QueryRow(ctx, `SELECT count(*) FROM dashboard_shares WHERE dashboard_id = $1`, dashboardID).Scan(&n); err != nil {
		t.Fatalf("count shares: %v", err)
	}
	return n
}

// TestSetShare_ProjectScoped directly pins the project_id predicate in
// UpsertDashboardShare: a caller in another project must not be able to create
// or toggle a share for a dashboard they don't own, and no row may be written.
// This is the tenant-isolation guard the review flagged (C2): a regression
// dropping the predicate would let one tenant share another's dashboard.
func TestSetShare_ProjectScoped(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc, db := newShareTestService(t)
	ctx := context.Background()
	projectA := seedProject(t, ctx, db)
	projectB := seedProject(t, ctx, db)

	dashA, err := svc.CreateDashboard(ctx, projectA, "A", "",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}

	w := dbwrite.New(db.PgW)

	// Foreign project: not found, and crucially no row created.
	if _, err := setShare(ctx, w, projectB, dashA.ID, proto.Bool(true), nil); !errors.Is(err, ErrDashboardNotFound) {
		t.Fatalf("setShare cross-project: err = %v, want ErrDashboardNotFound", err)
	}
	if n := countShares(t, ctx, db, dashA.ID); n != 0 {
		t.Errorf("cross-project setShare created %d rows, want 0", n)
	}

	// Owning project: succeeds with a crypto token.
	share, err := setShare(ctx, w, projectA, dashA.ID, proto.Bool(true), nil)
	if err != nil {
		t.Fatalf("setShare owner: %v", err)
	}
	if share == nil || len(share.ShareToken) != 64 {
		t.Fatalf("owner setShare token = %v, want 64-hex", share)
	}
}

// TestSetShare_PreservesTokenAcrossToggle pins the ON CONFLICT contract: the id
// and share_token survive a disable/re-enable cycle (the public link is stable),
// and a disabled share collapses to nil via enabledShare.
func TestSetShare_PreservesTokenAcrossToggle(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc, db := newShareTestService(t)
	ctx := context.Background()
	projectID := seedProject(t, ctx, db)
	dash, err := svc.CreateDashboard(ctx, projectID, "D", "",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}
	w := dbwrite.New(db.PgW)

	enabled, err := setShare(ctx, w, projectID, dash.ID, proto.Bool(true), nil)
	if err != nil || enabled == nil {
		t.Fatalf("enable: %v share=%v", err, enabled)
	}
	token := enabled.ShareToken

	disabled, err := setShare(ctx, w, projectID, dash.ID, proto.Bool(false), nil)
	if err != nil {
		t.Fatalf("disable: %v", err)
	}
	if disabled != nil {
		t.Errorf("disabled share should collapse to nil, got %v", disabled)
	}

	reenabled, err := setShare(ctx, w, projectID, dash.ID, proto.Bool(true), nil)
	if err != nil || reenabled == nil {
		t.Fatalf("re-enable: %v share=%v", err, reenabled)
	}
	if reenabled.ShareToken != token {
		t.Errorf("re-enabled token = %q, want preserved %q", reenabled.ShareToken, token)
	}
}

// TestLookupShare_ThreeWay pins lookupShare's contract: the share while it is
// enabled, nil while it is disabled, and nil for no row.
func TestLookupShare_ThreeWay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc, db := newShareTestService(t)
	ctx := context.Background()
	projectID := seedProject(t, ctx, db)
	dash, err := svc.CreateDashboard(ctx, projectID, "D", "",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}
	r := dbread.New(db.PgRO)
	w := dbwrite.New(db.PgW)

	// No row yet.
	if got, err := lookupShare(ctx, r, dash.ID); err != nil || got != nil {
		t.Fatalf("no-row lookupShare = (%v, %v), want (nil, nil)", got, err)
	}
	// Enabled.
	if _, err := setShare(ctx, w, projectID, dash.ID, proto.Bool(true), nil); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if got, err := lookupShare(ctx, r, dash.ID); err != nil || got == nil {
		t.Fatalf("enabled lookupShare = (%v, %v), want non-nil", got, err)
	}
	// Disabled.
	if _, err := setShare(ctx, w, projectID, dash.ID, proto.Bool(false), nil); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if got, err := lookupShare(ctx, r, dash.ID); err != nil || got != nil {
		t.Fatalf("disabled lookupShare = (%v, %v), want (nil, nil)", got, err)
	}
}

// TestUpdateDashboard_ListReflectsShare pins S1: ListDashboards populates
// share_id (via Share) consistently with Get, only for enabled shares.
func TestUpdateDashboard_ListReflectsShare(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc, db := newShareTestService(t)
	ctx := context.Background()
	projectID := seedProject(t, ctx, db)
	shared, err := svc.CreateDashboard(ctx, projectID, "Shared", "",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatalf("CreateDashboard shared: %v", err)
	}
	private, err := svc.CreateDashboard(ctx, projectID, "Private", "",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatalf("CreateDashboard private: %v", err)
	}
	if _, err := svc.UpdateDashboard(ctx, projectID, shared.ID, UpdateDashboardInput{
		DisplayName:        "Shared",
		DefaultTimeRange:   commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS,
		DefaultGranularity: insightsv1.Granularity_GRANULARITY_DAY,
		IsPublic:           proto.Bool(true),
	}); err != nil {
		t.Fatalf("enable share: %v", err)
	}

	list, err := svc.ListDashboards(ctx, projectID)
	if err != nil {
		t.Fatalf("ListDashboards: %v", err)
	}
	got := map[string]*dbread.DashboardShare{}
	for _, dw := range list {
		got[dw.Dashboard.ID] = dw.Share
	}
	if got[shared.ID] == nil || got[shared.ID].ShareToken == "" {
		t.Errorf("shared dashboard missing Share in List: %v", got[shared.ID])
	}
	if got[private.ID] != nil {
		t.Errorf("private dashboard should have nil Share in List, got %v", got[private.ID])
	}
}

// The switch and the password are set apart: whichever a call leaves out stays, and the link's address always does.
func TestSetShare_SwitchAndPassword(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc, db := newShareTestService(t)
	projectID := seedProject(t, t.Context(), db)
	dash, err := svc.CreateDashboard(t.Context(), projectID, "D", "",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatal(err)
	}
	w := dbwrite.New(db.PgW)

	address := ""
	for _, step := range []struct {
		name     string
		enabled  *bool
		hash     *string
		wantOn   bool
		wantHash string
	}{
		{"a password before there is a link", nil, proto.String("first"), false, "first"},
		{"on", proto.Bool(true), nil, true, "first"},
		{"off", proto.Bool(false), nil, false, "first"},
		{"on again", proto.Bool(true), nil, true, "first"},
		{"another password", nil, proto.String("second"), true, "second"},
		{"no password", nil, proto.String(""), true, ""},
		{"both at once", proto.Bool(false), proto.String("third"), false, "third"},
	} {
		share, err := setShare(t.Context(), w, projectID, dash.ID, step.enabled, step.hash)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if (share != nil) != step.wantOn || share != nil && share.PasswordHash.String != step.wantHash {
			t.Errorf("%s: returned %v", step.name, share)
		}
		var on bool
		var token, hash string
		if err := db.PgRO.QueryRow(t.Context(), `select enabled, share_token, coalesce(password_hash, '') from dashboard_shares`).Scan(&on, &token, &hash); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if on != step.wantOn || hash != step.wantHash {
			t.Errorf("%s: stored on %t with the hash %q, want %t with %q", step.name, on, hash, step.wantOn, step.wantHash)
		}
		if address == "" {
			address = token
		}
		if token != address {
			t.Errorf("%s: the link's address changed", step.name)
		}
	}

	if _, err := db.PgW.Exec(t.Context(), `update dashboard_shares set password_hash = ''`); err == nil {
		t.Error("the table took an empty hash, which stands for a link without a password")
	}
}

// Until somebody is in, a link with a password gives nothing of the dashboard.
func TestSharePassword_ClosesTheLink(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc, db := newShareTestService(t)
	projectID := seedProject(t, t.Context(), db)
	dash, err := svc.CreateDashboard(t.Context(), projectID, "D", "",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatal(err)
	}
	update := func(isPublic *bool, password *string) *dbread.DashboardShare {
		t.Helper()
		updated, err := svc.UpdateDashboard(t.Context(), projectID, dash.ID, UpdateDashboardInput{DisplayName: "D", IsPublic: isPublic, SharePassword: password})
		if err != nil {
			t.Fatal(err)
		}
		return updated.Share
	}
	opens := func(token string) bool {
		t.Helper()
		shared, err := svc.GetSharedDashboard(t.Context(), token, sharelinks.Viewer{})
		if errors.Is(err, sharelinks.ErrLocked) {
			if !reflect.ValueOf(shared).IsZero() {
				t.Errorf("a locked link gives %v", shared)
			}
			return false
		}
		if err != nil || shared.Dashboard.ID != dash.ID {
			t.Fatalf("GetSharedDashboard = %v, %v", shared, err)
		}
		return true
	}

	share := update(proto.Bool(true), proto.String("a password"))
	link, err := svc.SharedLink(t.Context(), share.ShareToken)
	if err != nil {
		t.Fatal(err)
	}
	if link.Token != share.ShareToken || bcrypt.CompareHashAndPassword([]byte(link.PasswordHash), []byte("a password")) != nil {
		t.Errorf("the link is %v, want its token and the hash of its password", link)
	}
	if opens(share.ShareToken) {
		t.Error("a link made with its password opens without it")
	}
	if update(nil, nil); opens(share.ShareToken) {
		t.Error("a new name took the password away")
	}
	if update(nil, proto.String("")); !opens(share.ShareToken) {
		t.Error("the link stays closed without a password")
	}

	update(proto.Bool(false), nil)
	if link, err := svc.SharedLink(t.Context(), share.ShareToken); !errors.Is(err, ErrDashboardNotFound) || link != (sharelinks.Link{}) {
		t.Errorf("a link that is off: %v, %v, want ErrDashboardNotFound", link, err)
	}
}

// A version from before the password opens every link that is on, so going back to one switches off the links that ask for it.
func TestMigration060Down(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc, db := newShareTestService(t)
	projectID := seedProject(t, t.Context(), db)
	for name, hash := range map[string]*string{"without a password": nil, "with a password": proto.String("a hash")} {
		dash, err := svc.CreateDashboard(t.Context(), projectID, name, "",
			commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := setShare(t.Context(), dbwrite.New(db.PgW), projectID, dash.ID, proto.Bool(true), hash); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := testutil.PostgresMigrations(t, db).DownTo(t.Context(), 59); err != nil {
		t.Fatal(err)
	}
	var on []string
	if err := db.PgW.QueryRow(t.Context(), `select array_agg(d.display_name::text) from dashboard_shares s
		join dashboards d on d.id = s.dashboard_id where s.enabled`).Scan(&on); err != nil {
		t.Fatal(err)
	}
	if want := []string{"without a password"}; !slices.Equal(on, want) {
		t.Errorf("the links that are on: %q, want %q", on, want)
	}
}
