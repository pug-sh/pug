package usage_test

import (
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/core/recordings"
	coreusage "github.com/pug-sh/pug/internal/core/usage"
	"github.com/pug-sh/pug/internal/testutil"
)

// insertRecording inserts the row of one chunk of a new recorded session.
func insertRecording(t *testing.T, conn driver.Conn, projectID, platform string, at time.Time, counted bool) {
	t.Helper()
	var c uint8
	if counted {
		c = 1
	}
	if err := recordings.InsertChunks(t.Context(), conn, []recordings.ChunkRow{{
		ProjectID: projectID, OrgID: "org-1", SessionDay: coreusage.FloorDayUTC(at),
		SessionID: uuid.NewString(), StreamID: uuid.NewString(), DistinctID: "user-1",
		SessionStartedAt: at, StreamStartedAt: at, FirstEventAt: at, LastEventAt: at.Add(time.Minute),
		Platform: platform, Trigger: "share", Counted: c, ReceivedAt: at,
	}}); err != nil {
		t.Fatalf("insert recording: %v", err)
	}
}

func sortedCells(usage []coreusage.DailyUsage) []coreusage.DailyUsage {
	out := slices.Clone(usage)
	slices.SortFunc(out, func(a, b coreusage.DailyUsage) int {
		if c := a.Day.Compare(b.Day); c != 0 {
			return c
		}
		if a.ProjectID < b.ProjectID {
			return -1
		}
		if a.ProjectID > b.ProjectID {
			return 1
		}
		return 0
	})
	return out
}

func TestMeterCountsCountedRecordingsByPlatform(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	ch := testutil.SetupClickHouse(t)
	svc := f.svc.WithClickHouse(ch.Conn)

	at := time.Date(2026, 7, 10, 9, 0, 0, 0, time.UTC)
	insertEvent(t, ch.Conn, f.projectID, uuid.NewString(), at)
	insertRecording(t, ch.Conn, f.projectID, "web", at, true)
	insertRecording(t, ch.Conn, f.projectID, "web", at.Add(time.Hour), true)
	// Shorter than the project's minimum: stored, but not a recording.
	insertRecording(t, ch.Conn, f.projectID, "web", at, false)
	insertRecording(t, ch.Conn, f.projectID, "app", at, true)

	usage, err := svc.MeterWindow(t.Context(), at.AddDate(0, 0, -1), at.AddDate(0, 0, 1))
	if err != nil {
		t.Fatalf("MeterWindow: %v", err)
	}
	want := []coreusage.DailyUsage{{ProjectID: f.projectID, Day: coreusage.FloorDayUTC(at), EventCount: 1, WebRecordings: 2, AppRecordings: 1}}
	if !slices.Equal(usage, want) {
		t.Errorf("cells = %+v, want %+v", usage, want)
	}
}

// A day with recordings and no events is still a day of usage: it gets a cell,
// which the reconcile keeps and the period sums.
func TestMeterKeepsADayWithRecordingsAndNoEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	ch := testutil.SetupClickHouse(t)
	svc := f.svc.WithClickHouse(ch.Conn)
	ctx := t.Context()

	at := time.Date(2026, 7, 10, 9, 0, 0, 0, time.UTC)
	next := at.AddDate(0, 0, 1)
	insertEvent(t, ch.Conn, f.projectID, uuid.NewString(), at)
	insertRecording(t, ch.Conn, f.projectID, "web", next, true)

	from, to := at.AddDate(0, 0, -1), at.AddDate(0, 0, 2)
	usage, err := svc.MeterWindow(ctx, from, to)
	if err != nil {
		t.Fatalf("MeterWindow: %v", err)
	}
	want := []coreusage.DailyUsage{
		{ProjectID: f.projectID, Day: coreusage.FloorDayUTC(at), EventCount: 1},
		{ProjectID: f.projectID, Day: coreusage.FloorDayUTC(next), WebRecordings: 1},
	}
	if got := sortedCells(usage); !slices.Equal(got, want) {
		t.Fatalf("cells = %+v, want %+v", got, want)
	}

	if err := svc.RecordDailyUsage(ctx, usage); err != nil {
		t.Fatalf("RecordDailyUsage: %v", err)
	}
	if _, err := svc.DeleteUnmeteredDays(ctx, usage, from, to); err != nil {
		t.Fatalf("DeleteUnmeteredDays: %v", err)
	}
	periodStart := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	if _, err := svc.RefreshPeriodUsage(ctx, f.orgID, periodStart, periodStart.AddDate(0, 1, 0)); err != nil {
		t.Fatalf("RefreshPeriodUsage: %v", err)
	}
	stored, err := svc.ListDailyUsage(ctx, f.orgID, from, to)
	if err != nil {
		t.Fatalf("ListDailyUsage: %v", err)
	}
	if got := sortedCells(stored); !slices.Equal(got, want) {
		t.Errorf("stored cells = %+v, want %+v", got, want)
	}
	period, err := svc.GetPeriodUsage(ctx, f.orgID, periodStart)
	if err != nil {
		t.Fatalf("GetPeriodUsage: %v", err)
	}
	if period.EventCount != 1 || period.WebRecordings != 1 || period.AppRecordings != 0 {
		t.Errorf("period = %+v, want 1 event and 1 web recording", period)
	}
}

// Every recorded session sends events, so a project the events read returned
// nothing for and recordings did is a bad read of events, not a project with no
// events. Its recordings write nothing, and with no events read at all the pass
// reads nothing, which the meter's empty-read guard then judges.
func TestMeterIgnoresRecordingsOfAProjectWithNoEventsRead(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	ch := testutil.SetupClickHouse(t)
	svc := f.svc.WithClickHouse(ch.Conn)

	at := time.Date(2026, 7, 10, 9, 0, 0, 0, time.UTC)
	silent := seedProject(t, f.w, f.orgID)
	insertRecording(t, ch.Conn, silent, "web", at, true)

	usage, err := svc.MeterWindow(t.Context(), at.AddDate(0, 0, -1), at.AddDate(0, 0, 1))
	if err != nil {
		t.Fatalf("MeterWindow: %v", err)
	}
	if len(usage) != 0 {
		t.Fatalf("with no events read: cells = %+v, want none", usage)
	}

	insertEvent(t, ch.Conn, f.projectID, uuid.NewString(), at)
	usage, err = svc.MeterWindow(t.Context(), at.AddDate(0, 0, -1), at.AddDate(0, 0, 1))
	if err != nil {
		t.Fatalf("MeterWindow: %v", err)
	}
	want := []coreusage.DailyUsage{{ProjectID: f.projectID, Day: coreusage.FloorDayUTC(at), EventCount: 1}}
	if !slices.Equal(usage, want) {
		t.Errorf("cells = %+v, want only the project with events: %+v", usage, want)
	}
}

// A day's recordings can grow while its events stay put, and the upsert's
// changed-count gate must still let the new count through.
func TestRecordDailyUsageUpdatesRecordingsAlone(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	ctx := t.Context()
	day := time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC)
	for _, web := range []int64{0, 2} {
		if err := f.svc.RecordDailyUsage(ctx, []coreusage.DailyUsage{{ProjectID: f.projectID, Day: day, EventCount: 5, WebRecordings: web}}); err != nil {
			t.Fatalf("RecordDailyUsage: %v", err)
		}
	}
	stored, err := f.svc.ListDailyUsage(ctx, f.orgID, day, day.AddDate(0, 0, 1))
	if err != nil {
		t.Fatalf("ListDailyUsage: %v", err)
	}
	if len(stored) != 1 || stored[0].WebRecordings != 2 {
		t.Errorf("stored = %+v, want web recordings 2", stored)
	}
}

// Retention deletes recordings after 30 days, so a rescan reaching further back finds
// none where some were counted. Those days keep their stored counts. A day still
// inside it with none left lost them to an erasure, and goes to zero.
func TestMeterKeepsRecordingCountsPastRetention(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	ch := testutil.SetupClickHouse(t)
	svc := f.svc.WithClickHouse(ch.Conn)
	ctx := t.Context()

	now := time.Date(2026, 7, 31, 9, 0, 0, 0, time.UTC)
	kept := coreusage.FloorDayUTC(now.AddDate(0, 0, -entitlement.DefaultRecordingsDays))
	expired := kept.AddDate(0, 0, -1)
	var stored []coreusage.DailyUsage
	for _, day := range []time.Time{expired, kept} {
		stored = append(stored, coreusage.DailyUsage{ProjectID: f.projectID, Day: day, EventCount: 5, WebRecordings: 2, AppRecordings: 1})
		insertEvent(t, ch.Conn, f.projectID, uuid.NewString(), day.Add(time.Hour))
	}
	if err := svc.RecordDailyUsage(ctx, stored); err != nil {
		t.Fatalf("RecordDailyUsage: %v", err)
	}

	usage, err := svc.MeterWindow(ctx, expired, now)
	if err != nil {
		t.Fatalf("MeterWindow: %v", err)
	}
	if err := svc.RecordDailyUsage(ctx, usage); err != nil {
		t.Fatalf("RecordDailyUsage: %v", err)
	}
	got, err := svc.ListDailyUsage(ctx, f.orgID, expired, now)
	if err != nil {
		t.Fatalf("ListDailyUsage: %v", err)
	}
	want := []coreusage.DailyUsage{
		{ProjectID: f.projectID, Day: expired, EventCount: 1, WebRecordings: 2, AppRecordings: 1},
		{ProjectID: f.projectID, Day: kept, EventCount: 1},
	}
	if !slices.Equal(got, want) {
		t.Errorf("stored cells = %+v, want %+v", got, want)
	}
}
