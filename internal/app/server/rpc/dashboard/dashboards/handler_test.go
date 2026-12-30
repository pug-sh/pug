package dashboards

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	chcol "github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// authCtx returns a context with a Principal that has a Project, what
// MustGetPrincipalWithProject expects in the happy path.
func authCtx(projectID string) context.Context {
	return authn.SetInfo(context.Background(), &rpc.Principal{
		Project: &dbread.Project{ID: projectID},
	})
}

// ----- Unauthenticated paths (no DB needed) ----------------------------
//
// Every handler entry must return CodeUnauthenticated when the context has
// no principal. Pins the auth-failure to CodeUnauthenticated mapping; a
// regression that drops the MustGetPrincipalWithProject call would silently
// fall through and panic on a nil service deref.

func TestHandler_Create_Unauthenticated(t *testing.T) {
	s := &Server{}
	_, err := s.Create(context.Background(), connect.NewRequest(dashboardsv1.DashboardsServiceCreateRequest_builder{
		DisplayName: proto.String("x"),
	}.Build()))
	assertCode(t, err, connect.CodeUnauthenticated)
}

func TestHandler_List_Unauthenticated(t *testing.T) {
	s := &Server{}
	_, err := s.List(context.Background(), connect.NewRequest(&dashboardsv1.DashboardsServiceListRequest{}))
	assertCode(t, err, connect.CodeUnauthenticated)
}

func TestHandler_Get_Unauthenticated(t *testing.T) {
	s := &Server{}
	_, err := s.Get(context.Background(), connect.NewRequest(dashboardsv1.DashboardsServiceGetRequest_builder{
		Id: proto.String("x"),
	}.Build()))
	assertCode(t, err, connect.CodeUnauthenticated)
}

func TestHandler_Update_Unauthenticated(t *testing.T) {
	s := &Server{}
	_, err := s.Update(context.Background(), connect.NewRequest(dashboardsv1.DashboardsServiceUpdateRequest_builder{
		Id:          proto.String("x"),
		DisplayName: proto.String("y"),
	}.Build()))
	assertCode(t, err, connect.CodeUnauthenticated)
}

func TestHandler_Delete_Unauthenticated(t *testing.T) {
	s := &Server{}
	_, err := s.Delete(context.Background(), connect.NewRequest(dashboardsv1.DashboardsServiceDeleteRequest_builder{
		Id: proto.String("x"),
	}.Build()))
	assertCode(t, err, connect.CodeUnauthenticated)
}

func TestHandler_QueryDashboard_Unauthenticated(t *testing.T) {
	s := &Server{}
	_, err := s.QueryDashboard(context.Background(), connect.NewRequest(dashboardsv1.DashboardsServiceQueryDashboardRequest_builder{
		DashboardId: proto.String("x"),
	}.Build()))
	assertCode(t, err, connect.CodeUnauthenticated)
}

// ----- Service-error to connect.Code mapping (integration) ---------------
//
// The handler translates sentinels (ErrDashboardNotFound, ErrDashboardTileNotFound,
// ErrDashboardTileDisplayNameConflict) into specific connect codes. A regression
// that adds a new sentinel without wiring it up would silently fall through to
// CodeInternal, a user-facing wrong-HTTP-status bug. These tests pin the
// mappings end-to-end against a real Postgres.

func TestHandler_Get_NotFound_MapsToCodeNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	s, projectID, _ := newIntegrationServer(t)

	_, err := s.Get(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceGetRequest_builder{
		Id: proto.String("nonexistent_dashboard"),
	}.Build()))
	assertCode(t, err, connect.CodeNotFound)
	assertReason(t, err, apperr.ReasonDashboardNotFound)
}

func TestHandler_QueryDashboard_NotFound_MapsToCodeNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	s, projectID, _ := newIntegrationServer(t)

	_, err := s.QueryDashboard(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceQueryDashboardRequest_builder{
		DashboardId: proto.String("nonexistent_dashboard"),
	}.Build()))
	assertCode(t, err, connect.CodeNotFound)
	assertReason(t, err, apperr.ReasonDashboardNotFound)
}

func TestHandler_QueryDashboard_ReturnsTrendResults(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	db := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	svc := coredashboards.NewService(db.PgRO, db.PgW)
	s := NewServer(svc, coreinsights.NewService(coreinsights.NewExecutor(ch.Conn), testutil.SetupRedis(t).Client))

	orgID := xid.New().String()
	projectID := xid.New().String()
	if _, err := db.PgW.Exec(ctx,
		`INSERT INTO orgs (id, display_name) VALUES ($1, $2)`,
		orgID, "test-org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := db.PgW.Exec(ctx,
		`INSERT INTO projects (id, org_id, display_name) VALUES ($1, $2, $3)`,
		projectID, orgID, "test-project",
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	seedDashboardQueryEvents(t, ctx, ch, projectID)

	dashboard, err := svc.CreateDashboard(ctx, projectID, "Overview", "",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_7_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}

	// The tile stores only what to measure; the window comes from the request
	// override (the seeded events are in 2024, outside any "last N days" preset).
	if _, err := svc.UpsertDashboard(ctx, projectID, dashboard.ID, coredashboards.UpsertDashboardInput{
		DisplayName:        "Overview",
		DefaultTimeRange:   commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_7_DAYS,
		DefaultGranularity: insightsv1.Granularity_GRANULARITY_DAY,
		Tiles: []coredashboards.UpsertTileInput{
			{Payload: coredashboards.TilePayload{
				DisplayName: "Page views",
				Content: coredashboards.InsightTile{Spec: insightsv1.InsightQuerySpec_builder{
					InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
					Events: []*insightsv1.EventQuery{
						insightsv1.EventQuery_builder{
							Event:       commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
							Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
						}.Build(),
					},
				}.Build()},
				ViewMode: dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_LINE,
			}},
		},
	}); err != nil {
		t.Fatalf("UpsertDashboard: %v", err)
	}

	queryFrom := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	queryTo := time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC)
	resp, err := s.QueryDashboard(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceQueryDashboardRequest_builder{
		DashboardId: proto.String(dashboard.ID),
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(queryFrom),
			To:   timestamppb.New(queryTo),
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()))
	if err != nil {
		t.Fatalf("QueryDashboard: %v", err)
	}
	tiles := resp.Msg.GetDashboard().GetTiles()
	if len(tiles) != 1 {
		t.Fatalf("tiles = %d, want 1", len(tiles))
	}

	tile := tiles[0]
	if tile.GetErrorMessage() != "" {
		t.Fatalf("unexpected tile error: %s", tile.GetErrorMessage())
	}
	series := tile.GetResult().GetTrends().GetSeries()
	if len(series) != 1 {
		t.Fatalf("series = %d, want 1", len(series))
	}
	if got := len(series[0].GetPoints()); got != 3 {
		t.Fatalf("points = %d, want 3 daily buckets", got)
	}
}

func TestHandler_Delete_NotFound_MapsToCodeNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	s, projectID, _ := newIntegrationServer(t)

	_, err := s.Delete(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceDeleteRequest_builder{
		Id: proto.String("nonexistent_dashboard"),
	}.Build()))
	assertCode(t, err, connect.CodeNotFound)
}

func TestHandler_Update_NotFound_MapsToCodeNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	s, projectID, _ := newIntegrationServer(t)

	_, err := s.Update(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceUpdateRequest_builder{
		Id:          proto.String("nonexistent_dashboard"),
		DisplayName: proto.String("renamed"),
	}.Build()))
	assertCode(t, err, connect.CodeNotFound)
}

// TestHandler_Update_EmptyDescriptionPreservesExisting pins the partial-update
// semantics encoded in UpdateDashboard's SQL: when the request sends an empty
// description, the existing one is preserved (`coalesce(nullif(...), description)`).
// This is the documented divergence from Upsert (which full-replaces); a future
// SQL refactor that drops the coalesce would silently start clearing
// descriptions on every name-only update.
func TestHandler_Update_EmptyDescriptionPreservesExisting(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	s, projectID, svc := newIntegrationServer(t)
	ctx := context.Background()

	dash, err := svc.CreateDashboard(ctx, projectID, "Board", "original description",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}

	// Empty description preserves the existing one.
	updateResp, err := s.Update(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceUpdateRequest_builder{
		Id:          proto.String(dash.ID),
		DisplayName: proto.String("Renamed"),
		Description: proto.String(""),
	}.Build()))
	if err != nil {
		t.Fatalf("Update with empty description: %v", err)
	}
	if got := updateResp.Msg.GetDashboard().GetDescription(); got != "original description" {
		t.Errorf("description after empty-update = %q, want %q (preserve)", got, "original description")
	}

	// Non-empty description overwrites it.
	updateResp, err = s.Update(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceUpdateRequest_builder{
		Id:          proto.String(dash.ID),
		DisplayName: proto.String("Renamed"),
		Description: proto.String("rewritten"),
	}.Build()))
	if err != nil {
		t.Fatalf("Update with new description: %v", err)
	}
	if got := updateResp.Msg.GetDashboard().GetDescription(); got != "rewritten" {
		t.Errorf("description after non-empty-update = %q, want %q (overwrite)", got, "rewritten")
	}
}

// TestHandler_Update_IsPublicPresenceSemantics pins the presence-aware sharing
// contract on Update: is_public is acted on only when the field is present.
// Enabling returns a share_id; a later Update that OMITS is_public must preserve
// the share (not silently disable it, the footgun this guards against); false
// disables it; and re-enabling returns the same token (ON CONFLICT preserves it).
func TestHandler_Update_IsPublicPresenceSemantics(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	s, projectID, svc := newIntegrationServer(t)
	ctx := context.Background()

	dash, err := svc.CreateDashboard(ctx, projectID, "Board", "desc",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}

	// Enable sharing.
	r1, err := s.Update(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceUpdateRequest_builder{
		Id:          proto.String(dash.ID),
		DisplayName: proto.String("Board"),
		IsPublic:    proto.Bool(true),
	}.Build()))
	if err != nil {
		t.Fatalf("Update enable: %v", err)
	}
	shareID := r1.Msg.GetDashboard().GetShareId()
	if shareID == "" {
		t.Fatal("enable: share_id empty, want non-empty")
	}

	// Omitting is_public (rename only) must preserve the share, NOT disable it.
	r2, err := s.Update(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceUpdateRequest_builder{
		Id:          proto.String(dash.ID),
		DisplayName: proto.String("Renamed"),
	}.Build()))
	if err != nil {
		t.Fatalf("Update omit is_public: %v", err)
	}
	if got := r2.Msg.GetDashboard().GetShareId(); got != shareID {
		t.Errorf("omit is_public: share_id = %q, want preserved %q", got, shareID)
	}

	// Disable.
	r3, err := s.Update(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceUpdateRequest_builder{
		Id:          proto.String(dash.ID),
		DisplayName: proto.String("Renamed"),
		IsPublic:    proto.Bool(false),
	}.Build()))
	if err != nil {
		t.Fatalf("Update disable: %v", err)
	}
	if got := r3.Msg.GetDashboard().GetShareId(); got != "" {
		t.Errorf("disable: share_id = %q, want empty", got)
	}

	// Re-enabling preserves the same token across the disable/re-enable cycle.
	r4, err := s.Update(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceUpdateRequest_builder{
		Id:          proto.String(dash.ID),
		DisplayName: proto.String("Renamed"),
		IsPublic:    proto.Bool(true),
	}.Build()))
	if err != nil {
		t.Fatalf("Update re-enable: %v", err)
	}
	if got := r4.Msg.GetDashboard().GetShareId(); got != shareID {
		t.Errorf("re-enable: share_id = %q, want preserved %q", got, shareID)
	}
}

// Whoever can open the dashboard sees whether its link has a password, and nobody what is stored of it.
func TestHandler_SharePassword(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	s, projectID, db := newIntegrationServerAndDB(t)
	ctx := authCtx(projectID)
	created, err := s.Create(ctx, connect.NewRequest(dashboardsv1.DashboardsServiceCreateRequest_builder{DisplayName: proto.String("Board")}.Build()))
	if err != nil {
		t.Fatal(err)
	}
	id := created.Msg.GetDashboard().GetId()

	for _, step := range []struct {
		name     string
		isPublic *bool
		password *string
		want     bool
	}{
		{"shared", proto.Bool(true), nil, false},
		{"with a password", nil, proto.String("a password"), true},
		{"renamed", nil, nil, true},
		{"no longer shared", proto.Bool(false), nil, false},
		{"shared again", proto.Bool(true), nil, true},
		{"without its password", nil, proto.String(""), false},
	} {
		updated, err := s.Update(ctx, connect.NewRequest(dashboardsv1.DashboardsServiceUpdateRequest_builder{
			Id: &id, DisplayName: proto.String(step.name), IsPublic: step.isPublic, SharePassword: step.password,
		}.Build()))
		if err != nil {
			t.Fatalf("%s: Update: %v", step.name, err)
		}
		read, err := s.Get(ctx, connect.NewRequest(dashboardsv1.DashboardsServiceGetRequest_builder{Id: &id}.Build()))
		if err != nil {
			t.Fatalf("%s: Get: %v", step.name, err)
		}
		listed, err := s.List(ctx, connect.NewRequest(&dashboardsv1.DashboardsServiceListRequest{}))
		if err != nil {
			t.Fatalf("%s: List: %v", step.name, err)
		}
		saved, err := s.Upsert(ctx, connect.NewRequest(dashboardsv1.DashboardsServiceUpsertRequest_builder{Id: &id, DisplayName: &step.name}.Build()))
		if err != nil {
			t.Fatalf("%s: Upsert: %v", step.name, err)
		}
		queried, err := s.QueryDashboard(ctx, connect.NewRequest(dashboardsv1.DashboardsServiceQueryDashboardRequest_builder{DashboardId: &id}.Build()))
		if err != nil {
			t.Fatalf("%s: QueryDashboard: %v", step.name, err)
		}

		for call, dashboard := range map[string]*dashboardsv1.Dashboard{
			"Update": updated.Msg.GetDashboard(), "Get": read.Msg.GetDashboard(), "List": listed.Msg.GetDashboards()[0], "Upsert": saved.Msg.GetDashboard(),
		} {
			if got := dashboard.GetHasSharePassword(); got != step.want {
				t.Errorf("%s: %s has has_share_password %t, want %t", step.name, call, got, step.want)
			}
			if dashboard.GetShareId() != read.Msg.GetDashboard().GetShareId() {
				t.Errorf("%s: %s gives another link than Get", step.name, call)
			}
		}
		var hash *string
		if err := db.PgRO.QueryRow(ctx, `select password_hash from dashboard_shares`).Scan(&hash); err != nil {
			t.Fatal(err)
		}
		for call, answer := range map[string]proto.Message{"Update": updated.Msg, "Get": read.Msg, "List": listed.Msg, "Upsert": saved.Msg, "QueryDashboard": queried.Msg} {
			if hash != nil && strings.Contains(protojson.Format(answer), *hash) {
				t.Errorf("%s: %s gives the password's hash", step.name, call)
			}
		}
	}
}

// TestHandler_Get_ShareReadFailureDegradesToPrivate pins S2: a transient
// dashboard_shares read failure must not fail the whole Get: the dashboard is
// returned without a share_id rather than 500ing (the share is supplementary).
// Simulated by dropping the share table after enabling sharing.
func TestHandler_Get_ShareReadFailureDegradesToPrivate(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	db := testutil.SetupPostgres(t)
	svc := coredashboards.NewService(db.PgRO, db.PgW)
	s := &Server{service: svc}
	ctx := context.Background()

	orgID := xid.New().String()
	projectID := xid.New().String()
	if _, err := db.PgW.Exec(ctx, `INSERT INTO orgs (id, display_name) VALUES ($1, $2)`, orgID, "test-org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := db.PgW.Exec(ctx,
		`INSERT INTO projects (id, org_id, display_name) VALUES ($1, $2, $3)`,
		projectID, orgID, "test-project"); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	dash, err := svc.CreateDashboard(ctx, projectID, "Board", "",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}
	if _, err := svc.UpdateDashboard(ctx, projectID, dash.ID, coredashboards.UpdateDashboardInput{
		DisplayName:        "Board",
		DefaultTimeRange:   commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS,
		DefaultGranularity: insightsv1.Granularity_GRANULARITY_DAY,
		IsPublic:           proto.Bool(true),
	}); err != nil {
		t.Fatalf("enable share: %v", err)
	}

	// Force a non-ErrNoRows failure on the supplementary share read.
	if _, err := db.PgW.Exec(ctx, `DROP TABLE dashboard_shares`); err != nil {
		t.Fatalf("drop dashboard_shares: %v", err)
	}

	resp, err := s.Get(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceGetRequest_builder{
		Id: proto.String(dash.ID),
	}.Build()))
	if err != nil {
		t.Fatalf("Get should degrade on share-read error, not fail: %v", err)
	}
	if got := resp.Msg.GetDashboard().GetShareId(); got != "" {
		t.Errorf("degraded Get should omit share_id, got %q", got)
	}
}

// ----- Helpers -----------------------------------------------------------

func assertCode(t *testing.T, err error, want connect.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		if ae.Code() != want {
			t.Errorf("got code %v, want %v (err: %v)", ae.Code(), want, err)
		}
		return
	}
	if got := connect.CodeOf(err); got != want {
		t.Errorf("got code %v, want %v (err: %v)", got, want, err)
	}
}

func assertReason(t *testing.T, err error, want apperr.Reason) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		t.Errorf("expected *apperr.Error to assert reason %q, got %T", want, err)
		return
	}
	if ae.Reason() != want {
		t.Errorf("got reason %q, want %q (err: %v)", ae.Reason(), want, err)
	}
}

// sizedTile is an insight tile of spec, drawn as view.
func sizedTile(spec *insightsv1.InsightQuerySpec, view dashboardsv1.DashboardTileViewMode) *dashboardsv1.DashboardTileInput {
	return dashboardsv1.DashboardTileInput_builder{
		Insight:  dashboardsv1.InsightTileContent_builder{Spec: spec}.Build(),
		ViewMode: view.Enum(),
	}.Build()
}

const (
	viewLine     = dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_LINE
	viewSunburst = dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_SUNBURST
	// What nest_breakdowns, which every sunburst is saved with, adds to a spec.
	nestBreakdownsBytes = 3
)

// An insight tile over the size limit is refused, naming the tile, and the board
// keeps the tiles it had. What counts is the spec as it is saved.
func TestHandler_Upsert_RefusesATileOverTheSizeLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	s, projectID, svc := newIntegrationServer(t)
	ctx := context.Background()
	dash, err := svc.CreateDashboard(ctx, projectID, "Board", "",
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY)
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}

	save := func(tile *dashboardsv1.DashboardTileInput) error {
		_, err := s.Upsert(authCtx(projectID), connect.NewRequest(dashboardsv1.DashboardsServiceUpsertRequest_builder{
			Id:          proto.String(dash.ID),
			DisplayName: proto.String("Board"),
			Tiles:       []*dashboardsv1.DashboardTileInput{markdownTile("Plans"), tile},
		}.Build()))
		return err
	}
	for name, tile := range map[string]*dashboardsv1.DashboardTileInput{
		"any chart":  sizedTile(insightstest.OverMaxSize(), viewLine),
		"a sunburst": sizedTile(insightstest.OfSize(coreinsights.MaxSpecBytes), viewSunburst),
	} {
		t.Run(name, func(t *testing.T) {
			err := save(tile)
			assertCode(t, err, connect.CodeInvalidArgument)
			assertReason(t, err, apperr.ReasonInvalidInsightQuery)
			if err == nil || !strings.Contains(err.Error(), "tiles[1]: the query is larger than 256 KiB") {
				t.Errorf("err = %v, want it to name tiles[1] and the limit", err)
			}
			got, err := svc.GetDashboard(ctx, projectID, dash.ID)
			if err != nil {
				t.Fatalf("GetDashboard: %v", err)
			}
			if len(got.Tiles) != 0 {
				t.Errorf("a refused Upsert saved %d tiles", len(got.Tiles))
			}
		})
	}

	for name, tile := range map[string]*dashboardsv1.DashboardTileInput{
		"any chart of 256 KiB":  sizedTile(insightstest.OfSize(coreinsights.MaxSpecBytes), viewLine),
		"a sunburst of 256 KiB": sizedTile(insightstest.OfSize(coreinsights.MaxSpecBytes-nestBreakdownsBytes), viewSunburst),
	} {
		t.Run(name, func(t *testing.T) {
			if err := save(tile); err != nil {
				t.Errorf("Upsert: %v", err)
			}
		})
	}
}

// newIntegrationServer sets up a real Postgres + service + handler. Returns
// the handler, a project ID with a backing org row, and the service (for
// callers that need to seed dashboards/tiles).
func newIntegrationServer(t *testing.T) (*Server, string, *coredashboards.Service) {
	t.Helper()
	s, projectID, _ := newIntegrationServerAndDB(t)
	return s, projectID, s.service
}

// newIntegrationServerAndDB is newIntegrationServer for a test that changes rows
// behind the service's back.
func newIntegrationServerAndDB(t *testing.T) (*Server, string, *testutil.TestPostgres) {
	t.Helper()
	db := testutil.SetupPostgres(t)
	svc := coredashboards.NewService(db.PgRO, db.PgW)

	ctx := context.Background()
	orgID := xid.New().String()
	projectID := xid.New().String()

	if _, err := db.PgW.Exec(ctx,
		`INSERT INTO orgs (id, display_name) VALUES ($1, $2)`,
		orgID, "test-org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := db.PgW.Exec(ctx,
		`INSERT INTO projects (id, org_id, display_name) VALUES ($1, $2, $3)`,
		projectID, orgID, "test-project",
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	return &Server{service: svc}, projectID, db
}

func seedDashboardQueryEvents(t *testing.T, ctx context.Context, ch *testutil.TestClickHouse, projectID string) {
	t.Helper()

	type event struct {
		day  int
		user string
	}

	events := []event{
		{1, "alice"},
		{1, "bob"},
		{1, "charlie"},
		{2, "alice"},
		{2, "bob"},
		{3, "alice"},
	}

	for _, e := range events {
		occurTime := time.Date(2024, 1, e.day, 12, 0, 0, 0, time.UTC)
		batch, err := ch.Conn.PrepareBatch(ctx,
			"INSERT INTO events (project_id, event_id, kind, distinct_id, occur_time, auto_properties)")
		if err != nil {
			t.Fatalf("PrepareBatch: %v", err)
		}
		if err := batch.Append(projectID, uuid.New().String(), "page_view", e.user, occurTime, map[string]chcol.Variant{}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := batch.Send(); err != nil {
			t.Fatalf("Send: %v", err)
		}
	}
}
