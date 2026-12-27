package usage

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	coreusage "github.com/pug-sh/pug/internal/core/usage"
	"github.com/pug-sh/pug/internal/testutil"
)

// The billing meter stops when this pass stops stamping, and nothing bills on
// recordings: a pass that can't read them still stores the events, keeps the
// recordings already counted, and fails, so that it shows.
func TestMeterStoresEventsWhenRecordingsCannotBeRead(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()

	j := newJob(t, pg)
	j.service = j.service.WithClickHouse(ch.Conn)

	now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	day1 := time.Date(2026, 6, 18, 0, 0, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)
	orgID, projectID := seedOrgProject(t, pg)
	if err := j.service.RecordDailyUsage(ctx, []coreusage.DailyUsage{
		{ProjectID: projectID, Day: day1, EventCount: 1, WebRecordings: 2, AppRecordings: 1},
		{ProjectID: projectID, Day: day2, WebRecordings: 4},
	}); err != nil {
		t.Fatalf("RecordDailyUsage: %v", err)
	}
	for range 3 {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, "user-1", "$pageview",
			uuid.NewString(), nil, nil, day1.Add(time.Hour))
	}
	if err := ch.Conn.Exec(ctx, "DROP TABLE recording_sessions"); err != nil {
		t.Fatalf("drop recording_sessions: %v", err)
	}

	if err := j.meter(ctx, now); !errors.Is(err, coreusage.ErrRecordingsUnread) {
		t.Fatalf("meter = %v, want ErrRecordingsUnread", err)
	}

	got, err := j.service.ListDailyUsage(ctx, orgID, day1, now)
	if err != nil {
		t.Fatalf("ListDailyUsage: %v", err)
	}
	want := []coreusage.DailyUsage{
		{ProjectID: projectID, Day: day1, EventCount: 3, WebRecordings: 2, AppRecordings: 1},
		{ProjectID: projectID, Day: day2, WebRecordings: 4},
	}
	if !slices.Equal(got, want) {
		t.Errorf("stored cells = %+v, want %+v", got, want)
	}
	period, err := j.service.GetPeriodUsage(ctx, orgID, mustPeriodStart(now))
	if err != nil {
		t.Fatalf("GetPeriodUsage: %v", err)
	}
	if !period.Counted || period.EventCount != 3 || period.WebRecordings != 6 || period.AppRecordings != 1 {
		t.Errorf("period = %+v, want 3 events, 6 web and 1 app recordings, counted", period)
	}
	last, err := j.state.LastRun(ctx, taskFullRecompute)
	if err != nil {
		t.Fatalf("LastRun: %v", err)
	}
	if !last.IsZero() {
		t.Errorf("full_recompute stamped %s, want unset: this pass reconciled nothing", last)
	}
}
