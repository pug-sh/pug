package usage

import (
	"testing"
	"time"

	"connectrpc.com/connect"

	coreusage "github.com/pug-sh/pug/internal/core/usage"
	usagev1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/usage/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestGetUsageReturnsRecordingCounts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	svc := coreusage.NewService(pg.PgRO, pg.PgW)
	orgID, projectID := seedOrgProject(t, pg)

	periodStart, periodEnd := coreusage.PeriodFor(time.Now().UTC(), 1)
	first, second := periodStart, periodStart.AddDate(0, 0, 1)
	if err := svc.RecordDailyUsage(t.Context(), []coreusage.DailyUsage{
		// The period before: in neither the series nor the totals.
		{Day: periodStart.AddDate(0, 0, -1), EventCount: 9, WebRecordings: 9, AppRecordings: 9, ProjectID: projectID},
		{Day: first, EventCount: 3, WebRecordings: 2, AppRecordings: 1, ProjectID: projectID},
		{Day: second, WebRecordings: 4, ProjectID: projectID},
	}); err != nil {
		t.Fatalf("RecordDailyUsage: %v", err)
	}
	if _, err := svc.RefreshPeriodUsage(t.Context(), orgID, periodStart, periodEnd); err != nil {
		t.Fatalf("RefreshPeriodUsage: %v", err)
	}

	resp, err := NewServer(svc).GetUsage(t.Context(), connect.NewRequest(usagev1.GetUsageRequest_builder{OrgId: &orgID}.Build()))
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	daily := resp.Msg.GetDaily()
	if len(daily) != 2 {
		t.Fatalf("daily = %+v, want two cells", daily)
	}
	if daily[0].GetWebRecordingCount() != 2 || daily[0].GetAppRecordingCount() != 1 ||
		daily[1].GetWebRecordingCount() != 4 || daily[1].GetAppRecordingCount() != 0 {
		t.Errorf("daily recordings = %d/%d, %d/%d; want 2/1, 4/0", daily[0].GetWebRecordingCount(), daily[0].GetAppRecordingCount(),
			daily[1].GetWebRecordingCount(), daily[1].GetAppRecordingCount())
	}
	if resp.Msg.GetUsedWebRecordingCount() != 6 || resp.Msg.GetUsedAppRecordingCount() != 1 {
		t.Errorf("used = %d web, %d app; want 6, 1", resp.Msg.GetUsedWebRecordingCount(), resp.Msg.GetUsedAppRecordingCount())
	}
	if resp.Msg.GetUsedEvents() != 3 {
		t.Errorf("used_events = %d, want 3", resp.Msg.GetUsedEvents())
	}
}

// Like used_events, the period's recording counts mean nothing until the meter has
// summed the period, so they stay off the wire.
func TestGetUsageOmitsRecordingCountsUntilMetered(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	svc := coreusage.NewService(pg.PgRO, pg.PgW)
	orgID, _ := seedOrgProject(t, pg)

	resp, err := NewServer(svc).GetUsage(t.Context(), connect.NewRequest(usagev1.GetUsageRequest_builder{OrgId: &orgID}.Build()))
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if resp.Msg.HasUsedWebRecordingCount() || resp.Msg.HasUsedAppRecordingCount() {
		t.Errorf("used recordings present = %v, %v; want both absent before the meter has run",
			resp.Msg.HasUsedWebRecordingCount(), resp.Msg.HasUsedAppRecordingCount())
	}
}
