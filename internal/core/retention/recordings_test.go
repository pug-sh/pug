package retention_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/core/recordings"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

var recordingsNow = time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

// seedRecording saves one counted chunk of a session of project that started daysAgo
// days before recordingsNow, and returns its file's key.
func (f *fixture) seedRecording(t *testing.T, s3 *testutil.TestS3, project string, daysAgo int) string {
	t.Helper()
	at := recordingsNow.AddDate(0, 0, -daysAgo)
	session := uuid.NewString()
	if err := recordings.InsertChunks(t.Context(), f.ch.Conn, []recordings.ChunkRow{{
		ProjectID: project, OrgID: "org-1", SessionDay: time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC),
		SessionID: session, StreamID: uuid.NewString(), DistinctID: "user-1",
		SessionStartedAt: at, StreamStartedAt: at, FirstEventAt: at, LastEventAt: at.Add(time.Minute),
		Platform: "web", Trigger: "share", Counted: 1, ReceivedAt: at,
	}}); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
	return s3.PutRecording(t, project, session, at)
}

// seedRecordingDay is seedRecording for a project pug doesn't know.
func (f *fixture) seedRecordingDay(t *testing.T, s3 *testutil.TestS3, daysAgo int) string {
	t.Helper()
	return f.seedRecording(t, s3, "proj-1", daysAgo)
}

func (f *fixture) setPlan(t *testing.T, orgID string, change entitlement.Change) {
	t.Helper()
	ents, err := entitlement.NewService(f.pg.PgW, f.pg.PgW, billing.Config{})
	if err != nil {
		t.Fatalf("entitlement.NewService: %v", err)
	}
	if _, err := ents.SetPlan(t.Context(), orgID, "ops/test", change); err != nil {
		t.Fatalf("SetPlan: %v", err)
	}
}

// projectKeeping creates a project whose org keeps recordings for days.
func (f *fixture) projectKeeping(t *testing.T, days int64) string {
	t.Helper()
	org := f.org(t, 0)
	f.setPlan(t, org, entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsDays: &days})
	return f.project(t, org)
}

func (f *fixture) execPostgres(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pg.PgW.Exec(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// cleanedAt is when a pass last left no recording past its length, as the servers'
// hourly check reads it.
func (f *fixture) cleanedAt(t *testing.T) time.Time {
	t.Helper()
	state, err := dbread.New(f.pg.PgW).GetCronState(t.Context(), recordings.RetentionTask)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("GetCronState: %v", err)
	}
	return state.LastRunAt.Time
}

// recordingDays lists the session days a recordings table still holds rows for.
func (f *fixture) recordingDays(t *testing.T, table string) []string {
	t.Helper()
	var days []string
	if err := f.ch.Conn.QueryRow(t.Context(),
		"SELECT arraySort(groupUniqArray(toString(session_day))) FROM "+table).Scan(&days); err != nil {
		t.Fatalf("read %s days: %v", table, err)
	}
	return days
}

// Recordings go after 30 days on every deployment: the retention switch guards
// event history, which a customer may count on keeping, and replay promises 30
// days of something far more sensitive.
func TestRecordingsDeletedAt30DaysWhateverTheSwitch(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	gone := f.seedRecordingDay(t, s3, 31)
	edge := f.seedRecordingDay(t, s3, 30)
	kept := f.seedRecordingDay(t, s3, 29)

	pass(t, f.service(t, billing.Config{}, false).WithRecordings(s3.Store), recordingsNow)

	want := []string{"2026-11-08", "2026-11-09"}
	for _, table := range []string{"recording_chunks", "recording_sessions"} {
		if got := f.recordingDays(t, table); !slices.Equal(got, want) {
			t.Errorf("%s days = %v, want %v", table, got, want)
		}
	}
	if s3.Has(t, gone) {
		t.Error("the 31-day-old file is still there")
	}
	for _, key := range []string{edge, kept} {
		if !s3.Has(t, key) {
			t.Errorf("%s went, want kept", key)
		}
	}
}

func TestRecordingsGoAtTheirOrgsLength(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	longer, usual := f.projectKeeping(t, 90), f.project(t, f.org(t, 0))
	type recording struct {
		project string
		daysAgo int
	}
	keys := map[recording]string{}
	for _, project := range []string{longer, usual, "proj-1"} {
		for _, daysAgo := range []int{30, 31, 90, 91} {
			keys[recording{project, daysAgo}] = f.seedRecording(t, s3, project, daysAgo)
		}
	}
	svc := f.service(t, billing.Config{}, false).WithRecordings(s3.Store)

	pass(t, svc, recordingsNow)
	for r, key := range keys {
		want := r.daysAgo <= 30 || r.project == longer && r.daysAgo <= 90
		if got := s3.Has(t, key); got != want {
			t.Errorf("the file of %+v: kept %t, want %t", r, got, want)
		}
		day := recordingsNow.AddDate(0, 0, -r.daysAgo).Format(time.DateOnly)
		for _, table := range recordings.SessionTables {
			n := f.count(t, "SELECT count() FROM "+table+" WHERE project_id = ? AND session_day = ?", r.project, day)
			if got := n > 0; got != want {
				t.Errorf("the rows of %+v in %s: kept %t, want %t", r, table, got, want)
			}
		}
	}
	if got := f.cleanedAt(t); !got.Equal(recordingsNow) {
		t.Errorf("the pass is noted as clean at %s, want %s", got, recordingsNow)
	}

	const rewrites = "SELECT count() FROM system.mutations WHERE database = currentDatabase()"
	before := f.count(t, rewrites)
	pass(t, svc, recordingsNow.Add(time.Hour))
	if after := f.count(t, rewrites); before == 0 || after != before {
		t.Errorf("%d rewrites of a day after the first pass and %d after the next, want the same", before, after)
	}
}

// A deal's end takes its older recordings 30 days later with nobody deciding, while the
// org's events wait for an operator.
func TestRecordingsOfAnEndedDealGoAfterTheWait(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	org := f.org(t, 0)
	f.setPlan(t, org, entitlement.Change{
		PlanSlug: entitlement.SlugCustom, ProviderProductID: new("prod_deal"),
		RecordingsLimit: new(int64(50_000)), RecordingsDays: new(int64(365)),
	})
	f.subscription(t, org, "active")
	f.execPostgres(t, "update billing_subscriptions set plan_slug = 'custom' where org_id = $1", org)
	f.seedState(t, org, 1825)
	key := f.seedRecording(t, s3, f.project(t, org), 45)
	svc := f.service(t, billing.Config{Enabled: true}, false).WithRecordings(s3.Store)

	pass(t, svc, recordingsNow)
	if !s3.Has(t, key) {
		t.Fatal("a deal that keeps a year lost a recording of 45 days")
	}
	f.execPostgres(t, "update billing_subscriptions set status = 'cancelled', provider_status = 'cancelled' where org_id = $1", org)
	ended := recordingsNow.AddDate(0, 0, 1)
	for _, step := range []struct {
		at   time.Time
		kept bool
	}{{ended, true}, {ended.Add(month - time.Second), true}, {ended.Add(month), false}} {
		pass(t, svc, step.at)
		if got := s3.Has(t, key); got != step.kept {
			t.Fatalf("%s after the deal ended: kept %t, want %t", step.at.Sub(ended), got, step.kept)
		}
	}
	if got := f.state(t, org); got.days != 1825 || got.pendingDays != 365 || !got.pendingSince.IsZero() {
		t.Errorf("the org's events = %+v, want 5 years until an expire", got)
	}
}

// A length that can't be stored or read deletes nothing, and says so.
func TestAnOrgThatFailsKeepsItsRecordings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	theirs, others := f.seedRecording(t, s3, f.projectKeeping(t, 90), 91), f.seedRecordingDay(t, s3, 31)
	svc := f.service(t, billing.Config{}, false).WithRecordings(s3.Store)
	f.execPostgres(t, "create function refuse() returns trigger language plpgsql as $$ begin raise exception 'refused'; end $$")
	f.execPostgres(t, "create trigger refuse before insert on retention_state for each row execute function refuse()")

	if err := svc.Pass(t.Context(), recordingsNow); err == nil {
		t.Fatal("an org failed, and the pass did not")
	}
	if !s3.Has(t, theirs) {
		t.Error("the org that failed lost a recording")
	}
	if s3.Has(t, others) {
		t.Error("the org that failed held up another's recordings")
	}
	if at := f.cleanedAt(t); !at.IsZero() {
		t.Errorf("the pass is noted as clean at %s", at)
	}

	f.execPostgres(t, "drop trigger refuse on retention_state")
	pass(t, svc, recordingsNow)
	if s3.Has(t, theirs) {
		t.Error("the next pass left the recording")
	}
}

// A day whose rows stay keeps its rows in both tables and its files, and holds up no other day.
func TestAFailedRowDeleteHoldsUpOnlyItsDay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	left, gone := f.seedRecordingDay(t, s3, 32), f.seedRecordingDay(t, s3, 31)
	conn := &chdb.Conn{Conn: &failFirst{Conn: f.ch.Conn.Conn, prefix: "ALTER TABLE recording_"}}
	broken := &fixture{pg: f.pg, ch: &testutil.TestClickHouse{Conn: conn}}

	if err := broken.service(t, billing.Config{}, false).WithRecordings(s3.Store).Pass(t.Context(), recordingsNow); err == nil {
		t.Fatal("the delete failed, and the pass did not")
	}
	for _, table := range recordings.SessionTables {
		if got, want := f.recordingDays(t, table), []string{"2026-11-06"}; !slices.Equal(got, want) {
			t.Errorf("%s days = %v, want %v", table, got, want)
		}
	}
	if !s3.Has(t, left) {
		t.Error("the day whose rows stayed lost its file")
	}
	if s3.Has(t, gone) {
		t.Error("the day after the failed one kept its file")
	}
	if at := f.cleanedAt(t); !at.IsZero() {
		t.Errorf("the pass is noted as clean at %s", at)
	}

	pass(t, f.service(t, billing.Config{}, false).WithRecordings(s3.Store), recordingsNow)
	if s3.Has(t, left) {
		t.Error("the next pass left the file")
	}
}

// brokenList can't list a day's projects.
type brokenList struct{ recordings.Store }

func (brokenList) ListProjects(context.Context, time.Time) ([]string, error) {
	return nil, errors.New("storage is down")
}

// A pass that can't list the projects deletes no recording that an org keeps longer.
func TestAPassThatCantListProjectsKeepsRecordings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	kept := f.seedRecording(t, s3, f.projectKeeping(t, 90), 31)
	svc := f.service(t, billing.Config{}, false)

	if err := svc.WithRecordings(brokenList{s3.Store}).Pass(t.Context(), recordingsNow); err == nil {
		t.Error("storage listed no projects, and the pass did not fail")
	}
	if !s3.Has(t, kept) {
		t.Fatal("storage listed no projects, and a recording kept for 90 days went")
	}
	f.execPostgres(t, "alter table projects rename to projects_aside")
	if err := svc.WithRecordings(s3.Store).Pass(t.Context(), recordingsNow); err == nil {
		t.Error("Postgres listed no projects, and the pass did not fail")
	}
	if !s3.Has(t, kept) {
		t.Error("Postgres listed no projects, and a recording kept for 90 days went")
	}
	for _, table := range recordings.SessionTables {
		if got, want := f.recordingDays(t, table), []string{"2026-11-07"}; !slices.Equal(got, want) {
			t.Errorf("%s days = %v, want %v", table, got, want)
		}
	}
}

// saveFirst runs save before the first statement.
type saveFirst struct {
	driver.Conn
	save func()
}

func (c *saveFirst) Exec(ctx context.Context, query string, args ...any) error {
	if c.save != nil {
		c.save()
		c.save = nil
	}
	return c.Conn.Exec(ctx, query, args...)
}

// staleList leaves one project out of a day's list.
type staleList struct {
	recordings.Store
	project string
}

func (s staleList) ListProjects(ctx context.Context, day time.Time) ([]string, error) {
	projects, err := s.Store.ListProjects(ctx, day)
	return slices.DeleteFunc(projects, func(p string) bool { return p == s.project }), err
}

// `pug cron recordings` can save a recording after a pass has listed the day's projects.
func TestARecordingSavedMidPassKeepsItsLength(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	longer, gone := f.projectKeeping(t, 90), f.seedRecordingDay(t, s3, 31)
	var late string
	conn := &chdb.Conn{Conn: &saveFirst{Conn: f.ch.Conn.Conn, save: func() { late = f.seedRecording(t, s3, longer, 31) }}}
	racing := &fixture{pg: f.pg, ch: &testutil.TestClickHouse{Conn: conn}}

	pass(t, racing.service(t, billing.Config{}, false).WithRecordings(staleList{s3.Store, longer}), recordingsNow)
	if s3.Has(t, gone) {
		t.Error("the recording past its length is still there")
	}
	if !s3.Has(t, late) {
		t.Error("the recording saved meanwhile lost its file")
	}
	for _, table := range recordings.SessionTables {
		if n := f.count(t, "SELECT count() FROM "+table+" WHERE project_id = ?", longer); n != 1 {
			t.Errorf("the recording saved meanwhile has %d rows in %s, want 1", n, table)
		}
	}
}

// brokenFolder fails the delete of one folder's files.
type brokenFolder struct {
	recordings.Store
	folder s3store.Prefix
}

func (s brokenFolder) DeletePrefix(ctx context.Context, p s3store.Prefix) (int, error) {
	if p == s.folder {
		return 0, errors.New("storage is down")
	}
	return s.Store.DeletePrefix(ctx, p)
}

// The rows are gone by then, so nothing but the failed pass says that files outlived their 30 days.
// The days after the failed one still go.
func TestAFailedFileDeleteFailsThePass(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	left, gone := f.seedRecordingDay(t, s3, 32), f.seedRecordingDay(t, s3, 31)
	day, err := s3store.DayPrefix(recordingsNow.AddDate(0, 0, -32))
	if err != nil {
		t.Fatalf("DayPrefix: %v", err)
	}
	svc := f.service(t, billing.Config{}, false)

	if err := svc.WithRecordings(brokenFolder{s3.Store, day}).Pass(t.Context(), recordingsNow); err == nil {
		t.Fatal("the delete failed, and the pass did not")
	}
	if s3.Has(t, gone) {
		t.Error("the day after the failed one kept its file")
	}
	if at := f.cleanedAt(t); !at.IsZero() {
		t.Errorf("the pass is noted as clean at %s", at)
	}

	pass(t, svc.WithRecordings(s3.Store), recordingsNow)
	if s3.Has(t, left) {
		t.Error("the next pass left the file")
	}
}

// The same for one project's files, on a day that another project keeps.
func TestAFailedProjectDeleteFailsThePass(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	kept := f.seedRecording(t, s3, f.projectKeeping(t, 90), 31)
	left, gone := f.seedRecordingDay(t, s3, 31), f.seedRecording(t, s3, "proj-2", 31)
	folder, err := s3store.ProjectDayPrefix(recordingsNow.AddDate(0, 0, -31), "proj-1")
	if err != nil {
		t.Fatalf("ProjectDayPrefix: %v", err)
	}
	svc := f.service(t, billing.Config{}, false)

	if err := svc.WithRecordings(brokenFolder{s3.Store, folder}).Pass(t.Context(), recordingsNow); err == nil {
		t.Fatal("the delete failed, and the pass did not")
	}
	if s3.Has(t, gone) {
		t.Error("the failed delete held up the day's other project")
	}

	pass(t, svc.WithRecordings(s3.Store), recordingsNow)
	if s3.Has(t, left) {
		t.Error("the next pass left the file")
	}
	if !s3.Has(t, kept) {
		t.Error("the project that keeps the day lost its file")
	}
}

// timedStore notes when a pass's time for file storage ends.
type timedStore struct {
	recordings.Store
	ends time.Time
}

func (s *timedStore) ListDays(ctx context.Context) ([]time.Time, error) {
	s.ends, _ = ctx.Deadline()
	return s.Store.ListDays(ctx)
}

// Storage that hangs takes only part of the pass, so the orgs' deletes still get their time.
func TestFileStorageLeavesTheOrgsTheirTime(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	store := &timedStore{Store: testutil.SetupS3(t).Store}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()

	if err := f.service(t, billing.Config{}, false).WithRecordings(store).Pass(ctx, recordingsNow); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	ends, _ := ctx.Deadline()
	if left := ends.Sub(store.ends); store.ends.IsZero() || left < 15*time.Minute {
		t.Errorf("file storage may take until %s, which leaves the orgs %s of 30 minutes", store.ends, left)
	}
}

// Without file storage a due recording fails the pass and keeps its rows: dropped,
// nothing would say that its file is still there. The orgs' own deletes still run.
func TestRecordingsWithoutAStoreFailThePassOnceDue(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	s3 := testutil.SetupS3(t)
	svc := f.service(t, billing.Config{}, false)

	f.seedRecordingDay(t, s3, 29)
	pass(t, svc, recordingsNow)
	if at := f.cleanedAt(t); !at.IsZero() {
		t.Errorf("a pass that looked at no files is noted as clean at %s", at)
	}

	f.seedRecordingDay(t, s3, 31)
	org := f.org(t, 90)
	if err := svc.Pass(t.Context(), recordingsNow); err == nil || !strings.Contains(err.Error(), "file storage") {
		t.Fatalf("Pass = %v, want an error naming the missing file storage", err)
	}
	if got := f.state(t, org).pendingDays; got != 90 {
		t.Errorf("the org's pending length is %d days, want 90: the pass skipped it", got)
	}
	want := []string{"2026-11-07", "2026-11-09"}
	for _, table := range recordings.SessionTables {
		if got := f.recordingDays(t, table); !slices.Equal(got, want) {
			t.Errorf("%s days = %v, want %v", table, got, want)
		}
	}
}
