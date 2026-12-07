package profiles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	profilesv1connect "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
)

func TestNewServer_NilNATSPanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic for nil service, got none")
		}
	}()
	NewServer(nil)
}

func TestNewServer_NonNilService(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("unexpected panic: %v", r)
		}
	}()
	NewServer(coreprofiles.NewService(nil, nil, &natsdeps.NATSClient{}))
}

func TestDelete_Unauthenticated(t *testing.T) {
	s := NewServer(coreprofiles.NewService(nil, nil, &natsdeps.NATSClient{}))
	id := proto.String("p1")
	_, err := s.Delete(context.Background(), connect.NewRequest(profilesv1.DeleteRequest_builder{Id: id}.Build()))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

func TestGet_Unauthenticated(t *testing.T) {
	s := NewServer(coreprofiles.NewService(nil, nil, &natsdeps.NATSClient{}))
	id := proto.String("p1")
	_, err := s.Get(context.Background(), connect.NewRequest(profilesv1.GetRequest_builder{Id: id}.Build()))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

func seedProject(t *testing.T, ctx context.Context, pg *testutil.TestPostgres) string {
	t.Helper()
	orgID := xid.New().String()
	projectID := xid.New().String()
	if _, err := pg.PgW.Exec(ctx,
		`INSERT INTO orgs (id, display_name) VALUES ($1, $2)`,
		orgID, "test-org"); err != nil {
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

func authCtx(projectID string) context.Context {
	return authn.SetInfo(context.Background(), &rpc.Principal{
		Project: &dbread.Project{ID: projectID},
	})
}

func TestDelete_SoftDeleteAndDeactivateDevices(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	tn := testutil.SetupNATS(t)
	t.Setenv("NATS_URL", tn.URL)

	natsClient, err := natsdeps.New(ctx)
	if err != nil {
		t.Fatalf("create nats client: %v", err)
	}
	defer natsClient.Close()

	projectID := seedProject(t, ctx, pg)
	write := dbwrite.New(pg.PgW)

	// Create a profile.
	profileID := xid.New().String()
	_, err = write.UpsertProfileByExternalID(ctx, dbwrite.UpsertProfileByExternalIDParams{
		ID:         profileID,
		ProjectID:  projectID,
		ExternalID: postgres.NewText("alice@test.com"),
		Properties: map[string]any{},
	})
	if err != nil {
		t.Fatalf("upsert profile: %v", err)
	}

	// Register two active devices linked to the profile.
	for _, devID := range []string{xid.New().String(), xid.New().String()} {
		if _, err := write.SaveProfileDevice(ctx, dbwrite.SaveProfileDeviceParams{
			ID:         devID,
			Platform:   "ios",
			ProfileID:  postgres.NewText(profileID),
			ProjectID:  projectID,
			Properties: map[string]any{},
			Status:     "active",
			Token:      "tok-" + devID,
		}); err != nil {
			t.Fatalf("save device: %v", err)
		}
	}

	s := NewServer(coreprofiles.NewService(pg.PgW, nil, natsClient))

	// Delete the profile via the handler.
	delID := proto.String(profileID)
	_, err = s.Delete(authCtx(projectID), connect.NewRequest(profilesv1.DeleteRequest_builder{Id: delID}.Build()))
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// Verify profile is soft-deleted (has deletion_time set).
	var deletionTime pgtype.Timestamptz
	err = pg.PgW.QueryRow(ctx,
		`SELECT deletion_time FROM profiles WHERE id = $1 AND project_id = $2`,
		profileID, projectID,
	).Scan(&deletionTime)
	if err != nil {
		t.Fatalf("query profile: %v", err)
	}
	if !deletionTime.Valid {
		t.Error("deletion_time is NULL, want non-NULL after soft-delete")
	}

	// Verify all devices are deactivated.
	var activeCount int
	err = pg.PgW.QueryRow(ctx,
		`SELECT count(*) FROM profile_devices WHERE profile_id = $1 AND project_id = $2 AND status = 'active'`,
		profileID, projectID,
	).Scan(&activeCount)
	if err != nil {
		t.Fatalf("count active devices: %v", err)
	}
	if activeCount != 0 {
		t.Errorf("active devices = %d, want 0 after delete", activeCount)
	}
}

func TestDelete_AlreadyDeleted(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	tn := testutil.SetupNATS(t)
	t.Setenv("NATS_URL", tn.URL)

	natsClient, err := natsdeps.New(ctx)
	if err != nil {
		t.Fatalf("create nats client: %v", err)
	}
	defer natsClient.Close()

	projectID := seedProject(t, ctx, pg)
	write := dbwrite.New(pg.PgW)

	profileID := xid.New().String()
	_, err = write.UpsertProfileByExternalID(ctx, dbwrite.UpsertProfileByExternalIDParams{
		ID:         profileID,
		ProjectID:  projectID,
		ExternalID: postgres.NewText("bob@test.com"),
		Properties: map[string]any{},
	})
	if err != nil {
		t.Fatalf("upsert profile: %v", err)
	}

	s := NewServer(coreprofiles.NewService(pg.PgW, nil, natsClient))

	// First delete soft-deletes the profile and records a pending erasure request.
	first, err := s.Delete(authCtx(projectID), connect.NewRequest(profilesv1.DeleteRequest_builder{Id: proto.String(profileID)}.Build()))
	if err != nil {
		t.Fatalf("first Delete: %v", err)
	}
	if first.Msg.GetRequestId() == "" {
		t.Fatal("first Delete returned an empty request id")
	}

	// Re-deleting the same (now soft-deleted) profile is idempotent: it re-drives
	// the still-pending request via reopenErasure rather than 404-ing on the hidden
	// profile or creating a duplicate ledger row.
	second, err := s.Delete(authCtx(projectID), connect.NewRequest(profilesv1.DeleteRequest_builder{Id: proto.String(profileID)}.Build()))
	if err != nil {
		t.Fatalf("second Delete should reopen the existing request, got error: %v", err)
	}
	if got, want := second.Msg.GetRequestId(), first.Msg.GetRequestId(); got != want {
		t.Errorf("second Delete request id = %q, want first id %q (reopen, not duplicate)", got, want)
	}
}

func TestDelete_NonExistent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	tn := testutil.SetupNATS(t)
	t.Setenv("NATS_URL", tn.URL)

	natsClient, err := natsdeps.New(ctx)
	if err != nil {
		t.Fatalf("create nats client: %v", err)
	}
	defer natsClient.Close()

	projectID := seedProject(t, ctx, pg)

	// A real ClickHouse (no alias / no activity for the id) so Delete exercises
	// the full resolution ladder (Postgres miss, then CH alias miss, then
	// external_id miss, then activity-probe miss, then NotFound) rather than
	// the removed nil-ch shortcut.
	s := NewServer(coreprofiles.NewService(pg.PgW, ch.Conn, natsClient))

	delID := proto.String("nonexistent-id")
	_, err = s.Delete(authCtx(projectID), connect.NewRequest(profilesv1.DeleteRequest_builder{Id: delID}.Build()))
	if err == nil {
		t.Fatal("expected error for non-existent profile, got nil")
	}
	var appErr *apperr.Error
	if !errors.As(err, &appErr) {
		t.Fatalf("want *apperr.Error, got %v (%T)", err, err)
	}
	if appErr.Code() != connect.CodeNotFound {
		t.Errorf("code = %v, want CodeNotFound", appErr.Code())
	}
	if appErr.Reason() != apperr.ReasonProfileNotFound {
		t.Errorf("reason = %q, want %q", appErr.Reason(), apperr.ReasonProfileNotFound)
	}
}

func TestList_ExactPageSizeOmitsNextPageToken(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()

	seedCHProfiles(t, ctx, ch, projectID, pageSize)

	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn, &natsdeps.NATSClient{})), projectID)
	stream, err := client.List(ctx, connect.NewRequest(&profilesv1.ListRequest{}))
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	var responses []*profilesv1.ListResponse
	for stream.Receive() {
		responses = append(responses, stream.Msg())
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}

	if len(responses) != 1 {
		t.Fatalf("responses = %d, want 1", len(responses))
	}
	if got := len(responses[0].GetProfiles()); got != pageSize {
		t.Fatalf("profiles in first response = %d, want %d", got, pageSize)
	}
	if got := responses[0].GetNextPageToken(); got != "" {
		t.Fatalf("next_page_token = %q, want empty", got)
	}
}

func TestList_MoreThanPageSizeStreamsSecondPage(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()

	seedCHProfiles(t, ctx, ch, projectID, pageSize+1)

	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn, &natsdeps.NATSClient{})), projectID)
	stream, err := client.List(ctx, connect.NewRequest(&profilesv1.ListRequest{}))
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	var responses []*profilesv1.ListResponse
	for stream.Receive() {
		responses = append(responses, stream.Msg())
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}

	if len(responses) != 2 {
		t.Fatalf("responses = %d, want 2", len(responses))
	}
	if got := len(responses[0].GetProfiles()); got != pageSize {
		t.Fatalf("profiles in first response = %d, want %d", got, pageSize)
	}
	if got := responses[0].GetNextPageToken(); got == "" {
		t.Fatal("first response next_page_token is empty, want non-empty")
	}
	if got := len(responses[1].GetProfiles()); got != 1 {
		t.Fatalf("profiles in second response = %d, want 1", got)
	}
	if got := responses[1].GetNextPageToken(); got != "" {
		t.Fatalf("second response next_page_token = %q, want empty", got)
	}
}

func TestList_RejectsUnsupportedFilterSources(t *testing.T) {
	s := NewServer(coreprofiles.NewService(nil, nil, &natsdeps.NATSClient{}))
	err := s.List(authCtx("proj_1"), connect.NewRequest(profilesv1.ListRequest_builder{
		FilterGroups: []*profilesv1.FilterGroup{
			profilesv1.FilterGroup_builder{
				Filters: []*commonv1.PropertyFilter{
					commonv1.PropertyFilter_builder{
						Property: proto.String("plan"),
						Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
						Value:    proto.String("pro"),
						Source:   commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM.Enum(),
					}.Build(),
				},
			}.Build(),
		},
	}.Build()), nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeInvalidArgument {
		t.Fatalf("want apperr CodeInvalidArgument, got %v (%T)", err, err)
	}
	if ae.Reason() != apperr.ReasonInvalidProfileFilter {
		t.Fatalf("want INVALID_PROFILE_FILTER reason, got %q", ae.Reason())
	}
}

func TestList_FiltersProfilesByProperties(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()

	seedCHProfileWithProperties(t, ctx, ch, projectID, "alice@example.com", map[string]any{
		"plan":       "pro",
		"age":        34,
		"subscribed": true,
	})
	seedCHProfileWithProperties(t, ctx, ch, projectID, "bob@example.com", map[string]any{
		"plan":       "free",
		"age":        21,
		"subscribed": true,
	})
	seedCHProfileWithProperties(t, ctx, ch, projectID, "carol@example.com", map[string]any{
		"plan":       "pro",
		"age":        18,
		"subscribed": false,
	})

	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn, &natsdeps.NATSClient{})), projectID)
	stream, err := client.List(ctx, connect.NewRequest(profilesv1.ListRequest_builder{
		FilterGroups: []*profilesv1.FilterGroup{
			profilesv1.FilterGroup_builder{
				Filters: []*commonv1.PropertyFilter{
					commonv1.PropertyFilter_builder{
						Property: proto.String("plan"),
						Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
						Value:    proto.String("pro"),
					}.Build(),
					commonv1.PropertyFilter_builder{
						Property: proto.String("age"),
						Operator: commonv1.FilterOperator_FILTER_OPERATOR_GTE.Enum(),
						Value:    proto.String("30"),
					}.Build(),
					commonv1.PropertyFilter_builder{
						Property: proto.String("subscribed"),
						Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
						Value:    proto.String("true"),
					}.Build(),
				},
			}.Build(),
		},
	}.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	var got []string
	for stream.Receive() {
		for _, p := range stream.Msg().GetProfiles() {
			got = append(got, p.GetExternalId())
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}

	if len(got) != 1 || got[0] != "alice@example.com" {
		t.Fatalf("external_ids = %v, want [alice@example.com]", got)
	}
}

func TestList_FilteredPagination(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()

	var profiles []chProfile
	for i := range pageSize + 1 {
		profiles = append(profiles, chProfile{fmt.Sprintf("pro-%03d@example.com", i), map[string]any{"segment": "pro"}})
	}
	for i := range 5 {
		profiles = append(profiles, chProfile{fmt.Sprintf("free-%03d@example.com", i), map[string]any{"segment": "free"}})
	}
	seedCHProfileRows(t, ctx, ch, projectID, profiles)

	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn, &natsdeps.NATSClient{})), projectID)
	stream, err := client.List(ctx, connect.NewRequest(profilesv1.ListRequest_builder{
		FilterGroups: []*profilesv1.FilterGroup{
			profilesv1.FilterGroup_builder{
				Filters: []*commonv1.PropertyFilter{
					commonv1.PropertyFilter_builder{
						Property: proto.String("segment"),
						Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
						Value:    proto.String("pro"),
					}.Build(),
				},
			}.Build(),
		},
	}.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	var responses []*profilesv1.ListResponse
	for stream.Receive() {
		responses = append(responses, stream.Msg())
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}

	if len(responses) != 2 {
		t.Fatalf("responses = %d, want 2", len(responses))
	}
	if got := len(responses[0].GetProfiles()); got != pageSize {
		t.Fatalf("profiles in first response = %d, want %d", got, pageSize)
	}
	if got := responses[0].GetNextPageToken(); got == "" {
		t.Fatal("first response next_page_token is empty, want non-empty")
	}
	if got := len(responses[1].GetProfiles()); got != 1 {
		t.Fatalf("profiles in second response = %d, want 1", got)
	}
	for _, resp := range responses {
		for _, p := range resp.GetProfiles() {
			if p.GetProperties().GetFields()["segment"].GetStringValue() != "pro" {
				t.Fatalf("profile %q has segment %q, want pro", p.GetExternalId(), p.GetProperties().GetFields()["segment"].GetStringValue())
			}
		}
	}
}

func TestConvertActivitySummary(t *testing.T) {
	now := time.Date(2026, 5, 8, 10, 11, 12, 0, time.UTC)
	got := convertActivitySummary(&coreprofiles.ProfileActivitySummary{
		FirstSeen:      now.Add(-time.Hour),
		LastSeen:       now,
		TotalEvents:    42,
		Pageviews:      17,
		Sessions:       5,
		Browser:        "Chrome",
		BrowserVersion: "136",
		OS:             "macOS",
		OSVersion:      "15",
		Device:         "Desktop",
		Country:        "US",
		Region:         "California",
		City:           "San Francisco",
	})
	if got == nil {
		t.Fatal("convertActivitySummary() = nil, want non-nil")
	}
	if got.GetTotalEvents() != 42 {
		t.Fatalf("TotalEvents = %d, want 42", got.GetTotalEvents())
	}
	if got.GetPageviews() != 17 {
		t.Fatalf("Pageviews = %d, want 17", got.GetPageviews())
	}
	if got.GetSessions() != 5 {
		t.Fatalf("Sessions = %d, want 5", got.GetSessions())
	}
	if got.GetBrowser() != "Chrome" {
		t.Fatalf("Browser = %q, want Chrome", got.GetBrowser())
	}
	if got.GetCountry() != "US" {
		t.Fatalf("Country = %q, want US", got.GetCountry())
	}
	if got.GetFirstSeen().AsTime() != now.Add(-time.Hour) {
		t.Fatalf("FirstSeen = %v, want %v", got.GetFirstSeen().AsTime(), now.Add(-time.Hour))
	}
	if got.GetLastSeen().AsTime() != now {
		t.Fatalf("LastSeen = %v, want %v", got.GetLastSeen().AsTime(), now)
	}
}

// TestGet_ReturnsProfile pins the GetByID happy path through the
// scan + unwrap chain against a real CH JSON column. The List integration
// path covers a different SQL shape (the ListSort keyset, create time by
// default); this test independently exercises the getSingle path
// (update_time DESC LIMIT 1).
func TestGet_ReturnsProfile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()
	profileID := xid.New().String()

	seedCHProfileWithID(t, ctx, ch, projectID, profileID, "alice@example.com", map[string]any{
		"plan": "pro",
		"age":  42,
	})

	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn, &natsdeps.NATSClient{})), projectID)
	resp, err := client.Get(ctx, connect.NewRequest(profilesv1.GetRequest_builder{Id: proto.String(profileID)}.Build()))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	got := resp.Msg.GetProfile()
	if got.GetId() != profileID {
		t.Errorf("id = %q, want %q", got.GetId(), profileID)
	}
	if got.GetExternalId() != "alice@example.com" {
		t.Errorf("external_id = %q, want alice@example.com", got.GetExternalId())
	}
	props := got.GetProperties().AsMap()
	if props["plan"] != "pro" {
		t.Errorf("properties.plan = %v, want pro", props["plan"])
	}
	if props["age"] != float64(42) { // structpb converts numerics to float64
		t.Errorf("properties.age = %v, want 42", props["age"])
	}
}

// TestGetByExternalId_ReturnsProfile pins the GetByExternalId happy path.
// Same scan + unwrap chain as Get, different WHERE clause.
func TestGetByExternalId_ReturnsProfile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()

	seedCHProfileWithProperties(t, ctx, ch, projectID, "bob@example.com", map[string]any{
		"verified": true,
		"score":    99.5,
	})

	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn, &natsdeps.NATSClient{})), projectID)
	resp, err := client.GetByExternalId(ctx, connect.NewRequest(profilesv1.GetByExternalIdRequest_builder{
		ExternalId: proto.String("bob@example.com"),
	}.Build()))
	if err != nil {
		t.Fatalf("GetByExternalId: %v", err)
	}

	got := resp.Msg.GetProfile()
	if got.GetExternalId() != "bob@example.com" {
		t.Errorf("external_id = %q, want bob@example.com", got.GetExternalId())
	}
	props := got.GetProperties().AsMap()
	if props["verified"] != true {
		t.Errorf("properties.verified = %v, want true", props["verified"])
	}
	if props["score"] != float64(99.5) {
		t.Errorf("properties.score = %v, want 99.5", props["score"])
	}
}

// TestList_BoolPropertyExcludedFromNumericFilter pins the load-bearing
// invariant on ProfilePropertyNumericExpr: a Bool-stored property must NOT
// match a numeric comparison. CH would otherwise coerce true to 1 with a
// direct CAST(JSON AS Float64), producing surprising filter results. The
// coalesce ladder explicitly omits .:Bool so this returns NULL (no match).
func TestList_BoolPropertyExcludedFromNumericFilter(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()

	// verified = true (Bool), score = 42 (Int64). Numeric filter on the Bool
	// property must not match; the same filter on the Int64 property must.
	seedCHProfileWithProperties(t, ctx, ch, projectID, "alice@example.com", map[string]any{
		"verified": true,
		"score":    42,
	})

	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn, &natsdeps.NATSClient{})), projectID)

	// Numeric filter on Bool-stored property: zero matches.
	verifiedStream, err := client.List(ctx, connect.NewRequest(profilesv1.ListRequest_builder{
		FilterGroups: []*profilesv1.FilterGroup{profilesv1.FilterGroup_builder{
			Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("verified"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_GTE.Enum(),
				Value:    proto.String("0.5"),
			}.Build()},
		}.Build()},
	}.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var verifiedHits []string
	for verifiedStream.Receive() {
		for _, p := range verifiedStream.Msg().GetProfiles() {
			verifiedHits = append(verifiedHits, p.GetExternalId())
		}
	}
	if err := verifiedStream.Err(); err != nil {
		t.Fatalf("verified stream err: %v", err)
	}
	if len(verifiedHits) != 0 {
		t.Errorf("verified >= 0.5 matched %d profiles, want 0 (Bool excluded from numeric projection)", len(verifiedHits))
	}

	// Sanity check: same operator on the Int64 property matches.
	scoreStream, err := client.List(ctx, connect.NewRequest(profilesv1.ListRequest_builder{
		FilterGroups: []*profilesv1.FilterGroup{profilesv1.FilterGroup_builder{
			Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("score"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_GTE.Enum(),
				Value:    proto.String("10"),
			}.Build()},
		}.Build()},
	}.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var scoreHits []string
	for scoreStream.Receive() {
		for _, p := range scoreStream.Msg().GetProfiles() {
			scoreHits = append(scoreHits, p.GetExternalId())
		}
	}
	if err := scoreStream.Err(); err != nil {
		t.Fatalf("score stream err: %v", err)
	}
	if len(scoreHits) != 1 || scoreHits[0] != "alice@example.com" {
		t.Errorf("score >= 10 hits = %v, want [alice@example.com] (sanity check that numeric filters do work on Int64)", scoreHits)
	}
}

// TestList_FilterGroupsORRouting pins the OR branch in
// buildProfileFilterCondition. Every other filter test uses a single group
// (default AND), so the OR routing (selected by filter_groups_operator on
// ListRequest) would otherwise be dead test surface. Asserts the union of
// two single-filter groups matches the OR of the underlying predicates.
func TestList_FilterGroupsORRouting(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()

	seedCHProfileWithProperties(t, ctx, ch, projectID, "alice@example.com", map[string]any{"plan": "pro", "region": "us"})
	seedCHProfileWithProperties(t, ctx, ch, projectID, "bob@example.com", map[string]any{"plan": "free", "region": "eu"})
	seedCHProfileWithProperties(t, ctx, ch, projectID, "carol@example.com", map[string]any{"plan": "free", "region": "us"})
	seedCHProfileWithProperties(t, ctx, ch, projectID, "dave@example.com", map[string]any{"plan": "free", "region": "ap"})

	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn, &natsdeps.NATSClient{})), projectID)
	stream, err := client.List(ctx, connect.NewRequest(profilesv1.ListRequest_builder{
		FilterGroupsOperator: commonv1.LogicalOperator_LOGICAL_OPERATOR_OR.Enum(),
		FilterGroups: []*profilesv1.FilterGroup{
			profilesv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("plan"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
				Value:    proto.String("pro"),
			}.Build()}}.Build(),
			profilesv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("region"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
				Value:    proto.String("eu"),
			}.Build()}}.Build(),
		},
	}.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	hits := map[string]bool{}
	for stream.Receive() {
		for _, p := range stream.Msg().GetProfiles() {
			hits[p.GetExternalId()] = true
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}

	// alice matches plan=pro; bob matches region=eu. carol and dave match neither.
	want := map[string]bool{"alice@example.com": true, "bob@example.com": true}
	if len(hits) != len(want) {
		t.Fatalf("hits = %v, want %v", hits, want)
	}
	for k := range want {
		if !hits[k] {
			t.Errorf("expected %q in hits, got %v", k, hits)
		}
	}
}

func seedCHProfileWithID(t *testing.T, ctx context.Context, ch *testutil.TestClickHouse, projectID, profileID, externalID string, properties map[string]any) {
	t.Helper()

	rawProperties, err := json.Marshal(properties)
	if err != nil {
		t.Fatalf("marshal properties for %q: %v", externalID, err)
	}

	now := time.Now().UTC()
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		profileID,
		projectID,
		externalID,
		string(rawProperties),
		uint8(0),
		now,
		now,
	); err != nil {
		t.Fatalf("insert clickhouse profile %q: %v", externalID, err)
	}
}

func seedCHProfiles(t *testing.T, ctx context.Context, ch *testutil.TestClickHouse, projectID string, count int) {
	t.Helper()
	profiles := make([]chProfile, count)
	for i := range count {
		profiles[i] = chProfile{fmt.Sprintf("user-%03d@example.com", i), map[string]any{"index": i}}
	}
	seedCHProfileRows(t, ctx, ch, projectID, profiles)
}

type chProfile struct {
	externalID string
	properties map[string]any
}

// seedCHProfileRows inserts profiles in one batch, since each insert costs a part
// and a hundred of them take seconds.
func seedCHProfileRows(t *testing.T, ctx context.Context, ch *testutil.TestClickHouse, projectID string, profiles []chProfile) {
	t.Helper()

	batch, err := ch.Conn.PrepareBatch(ctx, chq.ProfilesInsertStmt)
	if err != nil {
		t.Fatalf("prepare clickhouse profile batch: %v", err)
	}
	now := time.Now().UTC()
	for _, p := range profiles {
		rawProperties, err := json.Marshal(p.properties)
		if err != nil {
			t.Fatalf("marshal properties for %q: %v", p.externalID, err)
		}
		if err := batch.Append(xid.New().String(), projectID, p.externalID, string(rawProperties), uint8(0), now, now); err != nil {
			t.Fatalf("append clickhouse profile %q: %v", p.externalID, err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("insert %d clickhouse profiles: %v", len(profiles), err)
	}
}

func seedCHProfileWithProperties(t *testing.T, ctx context.Context, ch *testutil.TestClickHouse, projectID, externalID string, properties map[string]any) {
	t.Helper()

	rawProperties, err := json.Marshal(properties)
	if err != nil {
		t.Fatalf("marshal properties for %q: %v", externalID, err)
	}

	now := time.Now().UTC()
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		xid.New().String(),
		projectID,
		externalID,
		string(rawProperties),
		uint8(0),
		now,
		now,
	); err != nil {
		t.Fatalf("insert clickhouse profile %q: %v", externalID, err)
	}
}

func newProfilesTestClient(t *testing.T, svc *Server, projectID string) profilesv1connect.ProfilesServiceClient {
	t.Helper()

	path, handler := profilesv1connect.NewProfilesServiceHandler(svc)
	authMW := authn.NewMiddleware(func(ctx context.Context, req *http.Request) (any, error) {
		return &rpc.Principal{Project: &dbread.Project{ID: projectID}}, nil
	})

	mux := http.NewServeMux()
	mux.Handle(path, authMW.Wrap(handler))

	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	return profilesv1connect.NewProfilesServiceClient(http.DefaultClient, ts.URL)
}

// TestIncludeBots_ReachesTheReader pins the proto field through the handler for all
// three profiles RPCs. The core-layer toggle is covered by TestProfilesBotExclusion;
// what is untested without this is the plumbing: a handler that drops the field or
// hardcodes it passes every core test.
func TestIncludeBots_ReachesTheReader(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()
	profileID := xid.New().String()
	now := time.Now().UTC().Truncate(time.Second)

	crawler := map[string]string{"$bot": "true", "$bot_reason": "user_agent"}
	human := map[string]string{}

	seedCHProfileWithID(t, ctx, ch, projectID, profileID, "mixed@example.com", map[string]any{})
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, "mixed@example.com", "page_view",
		uuid.NewString(), human, map[string]string{}, now.Add(-time.Hour))
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, "mixed@example.com", "page_view",
		uuid.NewString(), crawler, map[string]string{}, now.Add(-30*time.Minute))
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, "anon-crawler", "page_view",
		uuid.NewString(), crawler, map[string]string{}, now.Add(-time.Hour))

	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn, &natsdeps.NATSClient{})), projectID)

	listIDs := func(includeBots bool) map[string]bool {
		t.Helper()
		stream, err := client.List(ctx, connect.NewRequest(profilesv1.ListRequest_builder{IncludeBots: proto.Bool(includeBots)}.Build()))
		if err != nil {
			t.Fatalf("List(include_bots=%v): %v", includeBots, err)
		}
		out := map[string]bool{}
		for stream.Receive() {
			for _, p := range stream.Msg().GetProfiles() {
				out[p.GetId()] = true
			}
		}
		if err := stream.Err(); err != nil {
			t.Fatalf("List stream(include_bots=%v): %v", includeBots, err)
		}
		return out
	}
	if listIDs(false)["anon-crawler"] {
		t.Error("List: bot-only person present with include_bots=false; the field is not reaching the reader")
	}
	if !listIDs(true)["anon-crawler"] {
		t.Error("List: bot-only person absent with include_bots=true; the field is not reaching the reader")
	}

	// Get and GetByExternalId go straight at the server: the test client carries no apperr
	// interceptor, so a NotFound would arrive as connect's "unknown".
	srv := NewServer(coreprofiles.NewService(nil, ch.Conn, &natsdeps.NATSClient{}))
	srvCtx := authCtx(projectID)

	_, err := srv.Get(srvCtx, connect.NewRequest(profilesv1.GetRequest_builder{Id: proto.String("anon-crawler")}.Build()))
	var appErr *apperr.Error
	if !errors.As(err, &appErr) || appErr.Code() != connect.CodeNotFound {
		t.Errorf("Get(bot-only, include_bots=false) err = %v, want NotFound", err)
	}
	got, err := srv.Get(srvCtx, connect.NewRequest(profilesv1.GetRequest_builder{
		Id: proto.String("anon-crawler"), IncludeBots: proto.Bool(true),
	}.Build()))
	if err != nil {
		t.Fatalf("Get(bot-only, include_bots=true): %v", err)
	}
	if got.Msg.GetProfile().GetId() != "anon-crawler" {
		t.Errorf("Get id = %q, want anon-crawler", got.Msg.GetProfile().GetId())
	}

	byExt := func(includeBots bool) int64 {
		t.Helper()
		resp, err := srv.GetByExternalId(srvCtx, connect.NewRequest(profilesv1.GetByExternalIdRequest_builder{
			ExternalId: proto.String("mixed@example.com"), IncludeBots: proto.Bool(includeBots),
		}.Build()))
		if err != nil {
			t.Fatalf("GetByExternalId(include_bots=%v): %v", includeBots, err)
		}
		return resp.Msg.GetProfile().GetActivity().GetTotalEvents()
	}
	if got := byExt(false); got != 1 {
		t.Errorf("GetByExternalId total_events = %d with bots excluded, want 1", got)
	}
	if got := byExt(true); got != 2 {
		t.Errorf("GetByExternalId total_events = %d with bots included, want 2", got)
	}
}
