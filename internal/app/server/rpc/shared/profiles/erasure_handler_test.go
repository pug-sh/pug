package profiles

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/pug-sh/pug/internal/apperr"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/deps/postgres"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
)

func TestDeleteDataSubject_Unauthenticated(t *testing.T) {
	s := NewServer(coreprofiles.NewService(nil, nil))
	_, err := s.DeleteDataSubject(context.Background(),
		connect.NewRequest(profilesv1.DeleteDataSubjectRequest_builder{ExternalId: proto.String("ext-1")}.Build()))
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

func TestGetDeletionRequest_Unauthenticated(t *testing.T) {
	s := NewServer(coreprofiles.NewService(nil, nil))
	_, err := s.GetDeletionRequest(context.Background(),
		connect.NewRequest(profilesv1.GetDeletionRequestRequest_builder{RequestId: proto.String("req-1")}.Build()))
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

// toDeletionRequestResponse is the controller's proof-of-fulfilment payload, so
// every field (including the FAILED status enum and the error reason) must map.
func TestToDeletionRequestResponse_MapsAllFields(t *testing.T) {
	requestedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	completedAt := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
	dr := dbread.ComplianceRequest{
		ID:             "req-1",
		Status:         string(coreprofiles.ComplianceStatusFailed),
		EventsAffected: 42,
		RequestedAt:    pgtype.Timestamptz{Time: requestedAt, Valid: true},
		CompletedAt:    pgtype.Timestamptz{Time: completedAt, Valid: true},
		ExternalID:     pgtype.Text{String: "ext-1", Valid: true},
		ProfileID:      pgtype.Text{String: "prof-1", Valid: true},
		Error:          pgtype.Text{String: "boom", Valid: true},
	}

	resp := toDeletionRequestResponse(dr)
	if resp.GetRequestId() != "req-1" {
		t.Errorf("request_id = %q, want req-1", resp.GetRequestId())
	}
	if resp.GetStatus() != profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_FAILED {
		t.Errorf("status = %v, want FAILED", resp.GetStatus())
	}
	if resp.GetEventsIdentified() != 42 {
		t.Errorf("events_identified = %d, want 42", resp.GetEventsIdentified())
	}
	if resp.GetExternalId() != "ext-1" {
		t.Errorf("external_id = %q, want ext-1", resp.GetExternalId())
	}
	if resp.GetProfileId() != "prof-1" {
		t.Errorf("profile_id = %q, want prof-1", resp.GetProfileId())
	}
	if resp.GetError() != "boom" {
		t.Errorf("error = %q, want boom", resp.GetError())
	}
	if !resp.GetRequestedAt().AsTime().Equal(requestedAt) {
		t.Errorf("requested_at = %v, want %v", resp.GetRequestedAt().AsTime(), requestedAt)
	}
	if !resp.GetCompletedAt().AsTime().Equal(completedAt) {
		t.Errorf("completed_at = %v, want %v", resp.GetCompletedAt().AsTime(), completedAt)
	}
}

// NULL optional columns must stay unset on the wire (not zero-valued), and a
// pending request carries no completion timestamp or error.
func TestToDeletionRequestResponse_OmitsNullOptionalFields(t *testing.T) {
	dr := dbread.ComplianceRequest{
		ID:          "req-2",
		Status:      string(coreprofiles.ComplianceStatusPending),
		RequestedAt: pgtype.Timestamptz{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true},
		// ExternalID, ProfileID, CompletedAt, Error all NULL.
	}

	resp := toDeletionRequestResponse(dr)
	if resp.GetStatus() != profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_PENDING {
		t.Errorf("status = %v, want PENDING", resp.GetStatus())
	}
	if resp.HasExternalId() {
		t.Errorf("external_id = %v, want unset", resp.GetExternalId())
	}
	if resp.HasProfileId() {
		t.Errorf("profile_id = %v, want unset", resp.GetProfileId())
	}
	if resp.HasCompletedAt() {
		t.Errorf("completed_at = %v, want unset", resp.GetCompletedAt())
	}
	if resp.HasError() {
		t.Errorf("error = %v, want unset", resp.GetError())
	}
	if resp.GetEventsIdentified() != 0 {
		t.Errorf("events_identified = %d, want 0", resp.GetEventsIdentified())
	}
}

func TestDeleteDataSubject_RecordsRequestAndIsReadable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)

	projectID := seedProject(t, ctx, pg)
	s := NewServer(coreprofiles.NewService(pg.PgW, nil))

	// Erase by external_id with no profile row: must still record the request.
	const externalID = "ghost@example.com"
	resp, err := s.DeleteDataSubject(authCtx(projectID),
		connect.NewRequest(profilesv1.DeleteDataSubjectRequest_builder{ExternalId: proto.String(externalID)}.Build()))
	if err != nil {
		t.Fatalf("DeleteDataSubject: %v", err)
	}
	if resp.Msg.GetRequestId() == "" {
		t.Fatal("request_id is empty")
	}
	if resp.Msg.GetStatus() != profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_PENDING {
		t.Errorf("status = %v, want PENDING", resp.Msg.GetStatus())
	}

	// GetDeletionRequest returns the recorded audit row (the DSAR proof).
	got, err := s.GetDeletionRequest(authCtx(projectID),
		connect.NewRequest(profilesv1.GetDeletionRequestRequest_builder{RequestId: proto.String(resp.Msg.GetRequestId())}.Build()))
	if err != nil {
		t.Fatalf("GetDeletionRequest: %v", err)
	}
	if got.Msg.GetExternalId() != externalID {
		t.Errorf("external_id = %q, want %q", got.Msg.GetExternalId(), externalID)
	}
	if got.Msg.GetStatus() != profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_PENDING {
		t.Errorf("status = %v, want PENDING", got.Msg.GetStatus())
	}
}

func TestGetDeletionRequest_NotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)

	projectID := seedProject(t, ctx, pg)
	s := NewServer(coreprofiles.NewService(pg.PgW, nil))

	_, err := s.GetDeletionRequest(authCtx(projectID),
		connect.NewRequest(profilesv1.GetDeletionRequestRequest_builder{RequestId: proto.String("does-not-exist")}.Build()))
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeNotFound {
		t.Fatalf("want not-found apperr, got %v (%T)", err, err)
	}
	if ae.Reason() != apperr.ReasonDeletionRequestNotFound {
		t.Errorf("reason = %v, want DELETION_REQUEST_NOT_FOUND", ae.Reason())
	}
}

// Erasure takes identifiers up to ingest's own limit: no stored id is longer.
func TestErasureRequestsTakeIdentifiersUpToIngestsLimit(t *testing.T) {
	for _, tt := range []struct {
		n    int
		want bool
	}{{255, true}, {256, false}} {
		id := strings.Repeat("x", tt.n)
		for name, msg := range map[string]proto.Message{
			"Delete":            profilesv1.DeleteRequest_builder{Id: proto.String(id)}.Build(),
			"DeleteDataSubject": profilesv1.DeleteDataSubjectRequest_builder{ExternalId: proto.String(id)}.Build(),
		} {
			if err := protovalidate.Validate(msg); (err == nil) != tt.want {
				t.Errorf("%s with a %d-character id: validation error %v, want valid %t", name, tt.n, err, tt.want)
			}
		}
	}
}

func TestErasureRPCsPastTheOpenRequestCap(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	projectID := seedProject(t, ctx, pg)
	if _, err := pg.PgW.Exec(ctx, `insert into compliance_requests (id, project_id, kind, external_id)
		select 'cap' || lpad(g::text, 17, '0'), $1, 'erase', 'subject-' || g
		from generate_series(1, $2::int) g`, projectID, coreprofiles.MaxOpenErasures); err != nil {
		t.Fatalf("seed open requests: %v", err)
	}
	profileID := xid.New().String()
	if _, err := dbwrite.New(pg.PgW).UpsertProfileByExternalID(ctx, dbwrite.UpsertProfileByExternalIDParams{
		ID:         profileID,
		ProjectID:  projectID,
		ExternalID: postgres.NewText("subject-with-profile"),
		Properties: map[string]any{},
	}); err != nil {
		t.Fatalf("upsert profile: %v", err)
	}
	s := NewServer(coreprofiles.NewService(pg.PgW, nil))

	for name, call := range map[string]func() error{
		"Delete": func() error {
			_, err := s.Delete(authCtx(projectID),
				connect.NewRequest(profilesv1.DeleteRequest_builder{Id: proto.String(profileID)}.Build()))
			return err
		},
		"DeleteDataSubject": func() error {
			_, err := s.DeleteDataSubject(authCtx(projectID),
				connect.NewRequest(profilesv1.DeleteDataSubjectRequest_builder{ExternalId: proto.String("subject-new")}.Build()))
			return err
		},
	} {
		err := call()
		var ae *apperr.Error
		if !errors.As(err, &ae) || ae.Code() != connect.CodeResourceExhausted || ae.Reason() != apperr.ReasonResourceExhausted {
			t.Errorf("%s past the cap: %v (%T), want a resource exhausted apperr", name, err, err)
			continue
		}
		if strings.Contains(ae.Message(), "profiles:") {
			t.Errorf("%s: message %q leaks the internal sentinel", name, ae.Message())
		}
	}
}
