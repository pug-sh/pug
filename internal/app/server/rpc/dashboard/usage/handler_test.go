package usage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/apperr"
	coreusage "github.com/pug-sh/pug/internal/core/usage"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	usagev1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/usage/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/rs/xid"
)

// The window the dashboard shows must follow the org's anchor, not the 1st. Every
// other test here backdates its org to 2020-01-01, which pins anchor 1 and would
// pass unchanged against the calendar months this replaced.
func TestGetUsageFollowsTheOrgsAnchorDay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	svc := coreusage.NewService(pg.PgRO, pg.PgW)
	orgID, _ := seedOrgProject(t, pg)
	if _, err := pg.PgW.Exec(t.Context(),
		"insert into billing_entitlements (org_id, plan_slug, anchor_day) values ($1, 'free', 17)",
		orgID); err != nil {
		t.Fatalf("seed entitlement: %v", err)
	}

	resp, err := srvGetUsage(t, NewServer(svc), orgID)
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	start, end := resp.Msg.GetPeriodStart().AsTime(), resp.Msg.GetPeriodEnd().AsTime()
	if start.Day() != 17 || end.Day() != 17 {
		t.Errorf("period = [%s, %s), want both bounds on the 17th", start, end)
	}
	if !start.Before(end) {
		t.Errorf("period [%s, %s) is not half-open", start, end)
	}
}

// Membership is proven before the handler runs, so this is only reachable when a
// cached role outlives the org row — but it must be NotFound, not Internal.
func TestGetUsageOnAMissingOrg(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	svc := coreusage.NewService(pg.PgRO, pg.PgW)

	// The handler is called directly here, so the error is still an *apperr.Error;
	// the error interceptor is what turns it into a connect code in production.
	_, err := srvGetUsage(t, NewServer(svc), xid.New().String())
	var appErr *apperr.Error
	if !errors.As(err, &appErr) {
		t.Fatalf("err = %v, want an *apperr.Error", err)
	}
	if appErr.Code() != connect.CodeNotFound {
		t.Errorf("code = %v, want NotFound", appErr.Code())
	}
}

func srvGetUsage(t *testing.T, srv *Server, orgID string) (*connect.Response[usagev1.GetUsageResponse], error) {
	t.Helper()
	return srv.GetUsage(t.Context(), connect.NewRequest(usagev1.GetUsageRequest_builder{OrgId: &orgID}.Build()))
}

func seedOrgProject(t *testing.T, pg *testutil.TestPostgres) (orgID, projectID string) {
	t.Helper()
	w := dbwrite.New(pg.PgW)

	org, err := w.CreateOrg(t.Context(), dbwrite.CreateOrgParams{
		ID: xid.New().String(), DisplayName: "acme",
	})
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	// Backdated to the 1st so the org's quota window is the calendar month these
	// assertions assume — an anchor derives from create_time, so an org created
	// "now" would shift every expected bound with the suite's run date.
	testutil.SetOrgCreateTime(t, pg.PgW, org.ID, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	id := xid.New().String()
	project, err := w.CreateProject(t.Context(), dbwrite.CreateProjectParams{
		ID: id, OrgID: org.ID, DisplayName: "project-" + id,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return org.ID, project.ID
}

// The wire shape is where "never metered" becomes visible to a client, and it is
// the one thing the subsystem exists to get right: a count and its provenance are
// set together or not at all, so no client can read a zero the server cannot back.
func TestGetUsageOmitsBothFieldsUntilMetered(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	svc := coreusage.NewService(pg.PgRO, pg.PgW)
	orgID, projectID := seedOrgProject(t, pg)
	srv := NewServer(svc)

	resp, err := srv.GetUsage(t.Context(), connect.NewRequest(usagev1.GetUsageRequest_builder{
		OrgId: &orgID,
	}.Build()))
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if resp.Msg.HasUsageComputedAt() {
		t.Errorf("usage_computed_at = %v on an unmetered org, want absent", resp.Msg.GetUsageComputedAt())
	}
	if resp.Msg.HasUsedEvents() {
		t.Errorf("used_events = %d on an unmetered org, want absent — a client would render it as 0",
			resp.Msg.GetUsedEvents())
	}
	if resp.Msg.GetCounted() {
		t.Error("counted is true on an org the meter has never run for")
	}
	if resp.Msg.GetPeriodStart() == nil || resp.Msg.GetPeriodEnd() == nil {
		t.Error("period bounds should be returned regardless of metering")
	}

	// Metered, and it really is zero: both fields present.
	now := time.Now().UTC()
	start, end := coreusage.PeriodFor(now, 1)
	if _, err := svc.RefreshPeriodUsage(t.Context(), orgID, start, end); err != nil {
		t.Fatalf("RefreshPeriodUsage: %v", err)
	}

	resp, err = srv.GetUsage(t.Context(), connect.NewRequest(usagev1.GetUsageRequest_builder{OrgId: &orgID}.Build()))
	if err != nil {
		t.Fatalf("GetUsage (metered): %v", err)
	}
	if !resp.Msg.HasUsageComputedAt() {
		t.Error("usage_computed_at is absent after a metering pass")
	}
	if !resp.Msg.HasUsedEvents() {
		t.Fatal("used_events is absent after a metering pass; a metered zero must be reported as 0")
	}
	if resp.Msg.GetUsedEvents() != 0 {
		t.Errorf("used_events = %d, want 0", resp.Msg.GetUsedEvents())
	}
	// This zero is a measurement; the rollover case below produces one that isn't.
	if !resp.Msg.GetCounted() {
		t.Error("counted is false after a metering pass; a metered zero is a real total")
	}

	// And a real count round-trips with its daily series.
	day := coreusage.FloorDayUTC(now)
	if err := svc.RecordDailyUsage(t.Context(), []coreusage.DailyUsage{
		{Day: day, EventCount: 7, ProjectID: projectID},
	}); err != nil {
		t.Fatalf("RecordDailyUsage: %v", err)
	}
	if _, err := svc.RefreshPeriodUsage(t.Context(), orgID, start, end); err != nil {
		t.Fatalf("RefreshPeriodUsage: %v", err)
	}

	resp, err = getUsage(t, srv, orgID)
	if err != nil {
		t.Fatalf("GetUsage (counted): %v", err)
	}
	if resp.Msg.GetUsedEvents() != 7 {
		t.Errorf("used_events = %d, want 7", resp.Msg.GetUsedEvents())
	}
	if len(resp.Msg.GetDaily()) != 1 || resp.Msg.GetDaily()[0].GetEventCount() != 7 {
		t.Errorf("daily = %+v, want one cell of 7", resp.Msg.GetDaily())
	}
}

// An org whose usage the meter has not reached this period still reports the
// stamp from its last one, so a month rollover does not read as "never metered" —
// but used_events stays ABSENT, because nothing has counted this period yet.
//
// The assertion is on presence, not value: GetUsedEvents() returns 0 for an
// absent field too, so `!= 0` would pass either way and pin nothing.
func TestGetUsageKeepsTheStampAcrossAMonthRollover(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	svc := coreusage.NewService(pg.PgRO, pg.PgW)
	orgID, _ := seedOrgProject(t, pg)

	// Meter only the *previous* month, leaving the current period rowless. Stepped
	// back from the 1st, not from today: AddDate normalizes Feb 31 to March.
	currentStart, _ := coreusage.PeriodFor(time.Now().UTC(), 1)
	prevStart, prevEnd := currentStart.AddDate(0, -1, 0), currentStart
	if _, err := svc.RefreshPeriodUsage(t.Context(), orgID, prevStart, prevEnd); err != nil {
		t.Fatalf("RefreshPeriodUsage: %v", err)
	}

	resp, err := getUsage(t, NewServer(svc), orgID)
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if !resp.Msg.HasUsageComputedAt() {
		t.Error("usage_computed_at is absent, so every dashboard reads 'never metered' on the 1st")
	}
	if resp.Msg.HasUsedEvents() {
		t.Errorf("used_events = %d, want ABSENT — a period the meter has not reached has no total, "+
			"and a present zero is a number the server has no basis for", resp.Msg.GetUsedEvents())
	}
	// The state the flag exists for: used_events' absence does not survive
	// protoc-gen-es, so this is what a TypeScript client reads instead.
	if resp.Msg.GetCounted() {
		t.Error("counted is true for a period the meter has not reached")
	}
}

// The range bounds the daily series only; used_events stays the current period.
func TestGetUsageRangeWindowsOnlyTheDailySeries(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	svc := coreusage.NewService(pg.PgRO, pg.PgW)
	orgID, projectID := seedOrgProject(t, pg)

	periodStart, periodEnd := coreusage.PeriodFor(time.Now().UTC(), 1)
	first, second := periodStart, periodStart.AddDate(0, 0, 1)
	if err := svc.RecordDailyUsage(t.Context(), []coreusage.DailyUsage{
		{Day: first, EventCount: 3, ProjectID: projectID},
		{Day: second, EventCount: 5, ProjectID: projectID},
	}); err != nil {
		t.Fatalf("RecordDailyUsage: %v", err)
	}
	if _, err := svc.RefreshPeriodUsage(t.Context(), orgID, periodStart, periodEnd); err != nil {
		t.Fatalf("RefreshPeriodUsage: %v", err)
	}

	srv := NewServer(svc)
	resp, err := srv.GetUsage(t.Context(), connect.NewRequest(usagev1.GetUsageRequest_builder{
		OrgId: &orgID,
		Range: commonv1.TimeRange_builder{
			From: timestamppb.New(second),
			To:   timestamppb.New(second.AddDate(0, 0, 1)),
		}.Build(),
	}.Build()))
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}

	daily := resp.Msg.GetDaily()
	if len(daily) != 1 || daily[0].GetEventCount() != 5 {
		t.Fatalf("daily = %+v, want only the second day's cell of 5", daily)
	}
	if got := resp.Msg.GetUsedEvents(); got != 8 {
		t.Errorf("used_events = %d, want 8: the range must not narrow the period total", got)
	}
	if !resp.Msg.GetPeriodStart().AsTime().Equal(periodStart) {
		t.Errorf("period_start = %s, want %s: the range must not move the period bounds",
			resp.Msg.GetPeriodStart().AsTime(), periodStart)
	}
	if !resp.Msg.GetPeriodEnd().AsTime().Equal(periodEnd) {
		t.Errorf("period_end = %s, want %s: the range must not move the period bounds",
			resp.Msg.GetPeriodEnd().AsTime(), periodEnd)
	}
}

// Bounds snap outwards, so half a day returns that day's whole cell.
func TestGetUsageRangeSnapsToWholeDays(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	svc := coreusage.NewService(pg.PgRO, pg.PgW)
	orgID, projectID := seedOrgProject(t, pg)

	day, _ := coreusage.PeriodFor(time.Now().UTC(), 1)
	if err := svc.RecordDailyUsage(t.Context(), []coreusage.DailyUsage{
		{Day: day, EventCount: 9, ProjectID: projectID},
	}); err != nil {
		t.Fatalf("RecordDailyUsage: %v", err)
	}

	resp, err := NewServer(svc).GetUsage(t.Context(), connect.NewRequest(usagev1.GetUsageRequest_builder{
		OrgId: &orgID,
		Range: commonv1.TimeRange_builder{
			From: timestamppb.New(day.Add(9 * time.Hour)),
			To:   timestamppb.New(day.Add(15 * time.Hour)),
		}.Build(),
	}.Build()))
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	daily := resp.Msg.GetDaily()
	if len(daily) != 1 || daily[0].GetEventCount() != 9 {
		t.Errorf("daily = %+v, want the whole day's cell of 9", daily)
	}
}

// Wiring the handler without a service must fail at startup, not on the first
// request.
func TestNewServerRejectsANilService(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("NewServer(nil) returned a server that would nil-deref on its first request")
		}
	}()
	NewServer(nil)
}

// A failed read must not surface as a zero-usage period, and the driver error
// must not reach the client.
func TestGetUsageFailsWhenTheReadFails(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	svc := coreusage.NewService(pg.PgRO, pg.PgW)
	orgID, _ := seedOrgProject(t, pg)
	srv := NewServer(svc)

	pg.PgRO.Close()

	resp, err := getUsage(t, srv, orgID)
	if err == nil {
		t.Fatalf("GetUsage = %+v against a closed pool, want an error", resp.Msg)
	}
	if got := connect.CodeOf(err); got != connect.CodeInternal {
		t.Errorf("code = %s, want %s", got, connect.CodeInternal)
	}
	if strings.Contains(err.Error(), "pool") {
		t.Errorf("err = %q, want no internal detail", err)
	}
}

func TestGetUsageOnACancelledRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	orgID, _ := seedOrgProject(t, pg)
	srv := NewServer(coreusage.NewService(pg.PgRO, pg.PgW))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := srv.GetUsage(ctx, connect.NewRequest(usagev1.GetUsageRequest_builder{OrgId: &orgID}.Build()))
	if got := connect.CodeOf(err); got != connect.CodeCanceled {
		t.Errorf("code = %s, want %s", got, connect.CodeCanceled)
	}
}

func getUsage(t *testing.T, srv *Server, orgID string) (*connect.Response[usagev1.GetUsageResponse], error) {
	t.Helper()
	return srv.GetUsage(t.Context(), connect.NewRequest(usagev1.GetUsageRequest_builder{OrgId: &orgID}.Build()))
}
