package trackinghealth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coretrackinghealth "github.com/pug-sh/pug/internal/core/trackinghealth"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	sharedhealthv1 "github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// fakeChecker answers with one check, or with err, and keeps the projects it was asked about.
type fakeChecker struct {
	err   error
	asked []coretrackinghealth.Project
	at    time.Time
}

func (f *fakeChecker) Check(_ context.Context, p coretrackinghealth.Project, now time.Time) (*healthv1.GetTrackingHealthResponse, error) {
	f.asked, f.at = append(f.asked, p), now
	if f.err != nil {
		return nil, f.err
	}
	return healthv1.GetTrackingHealthResponse_builder{Checks: []*healthv1.TrackingCheck{
		healthv1.TrackingCheck_builder{Kind: healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_STOPPED_EVENTS.Enum()}.Build(),
	}}.Build(), nil
}

func get(ctx context.Context, f *fakeChecker) (*sharedhealthv1.GetTrackingHealthResponse, error) {
	resp, err := (&Server{service: f}).GetTrackingHealth(ctx, connect.NewRequest(&sharedhealthv1.GetTrackingHealthRequest{}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func TestGetTrackingHealthNeedsAProject(t *testing.T) {
	f := &fakeChecker{}
	_, err := get(t.Context(), f)
	if appErr, ok := errors.AsType[*apperr.Error](err); !ok || appErr.Code() != connect.CodeUnauthenticated {
		t.Errorf("err = %v, want Unauthenticated", err)
	}
	if len(f.asked) != 0 {
		t.Errorf("checked %v, want nothing", f.asked)
	}
}

func TestGetTrackingHealthChecksTheCallersProject(t *testing.T) {
	created := time.Date(2025, 6, 1, 9, 30, 0, 0, time.UTC)
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{
		ID:                "p_shop",
		CreateTime:        pgtype.Timestamptz{Time: created, Valid: true},
		ReportingTimezone: "Asia/Kolkata",
	}})
	f := &fakeChecker{}
	before := time.Now()
	resp, err := get(ctx, f)
	if err != nil {
		t.Fatalf("GetTrackingHealth: %v", err)
	}
	want := coretrackinghealth.Project{ID: "p_shop", CreateTime: created, Timezone: "Asia/Kolkata"}
	if len(f.asked) != 1 || f.asked[0] != want {
		t.Errorf("checked %v, want %v", f.asked, want)
	}
	if f.at.Before(before) || f.at.After(time.Now()) {
		t.Errorf("checked as of %v, want now", f.at)
	}
	if c := resp.GetChecks(); len(c) != 1 || c[0].GetKind() != sharedhealthv1.TrackingCheckKind_TRACKING_CHECK_KIND_STOPPED_EVENTS {
		t.Errorf("checks = %v, want the service's", c)
	}
}

func TestGetTrackingHealthHidesWhyItFailed(t *testing.T) {
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{ID: "p_shop"}})
	_, err := get(ctx, &fakeChecker{err: errors.New("dial tcp 10.1.2.3:9000: connection refused")})
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Errorf("err = %v, want Internal", err)
	}
	if err != nil && strings.Contains(err.Error(), "10.1.2.3") {
		t.Errorf("err = %v, want no word of the database", err)
	}
}
