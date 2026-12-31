package repairrollups

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/core/insights/rolluprepair"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// stack is what Run reads, with ClickHouse on a server in Kolkata, whose days aren't UTC's.
type stack struct {
	pg *testutil.TestPostgres
	ch *testutil.TestClickHouse
}

func setupStack(t *testing.T) stack {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	s := stack{pg: testutil.SetupPostgres(t), ch: testutil.SetupClickHouseIST(t)}
	t.Setenv("DATABASE_URL", s.pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", s.ch.URL)
	t.Setenv("PUG_ROLLUP_REPAIR_ENABLED", "true")
	return s
}

func (s stack) exec(t *testing.T, query string) {
	t.Helper()
	if err := s.ch.Conn.Exec(t.Context(), query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

const (
	day  = 24 * time.Hour
	long = 10 * time.Minute // long enough ago for an event to have settled
)

// send sends an event of a day of its own once for each of came, which says how long ago that was.
func (s stack) send(t *testing.T, occurred time.Duration, came ...time.Duration) {
	t.Helper()
	e := testutil.Event{
		EventID: uuid.NewString(), ProjectID: "acme", DistinctID: "user", Kind: "purchase", SessionID: uuid.NewString(),
		OccurTime: time.Now().Add(-occurred),
	}
	for _, ago := range came {
		e.InsertTime = time.Now().Add(-ago)
		testutil.InsertEvents(t.Context(), t, s.ch.Conn, e)
	}
}

func (s stack) run(t *testing.T) {
	t.Helper()
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// failedRun runs a pass that has to fail, and returns how many errors its span has, and its own.
func failedRun(t *testing.T) (int, error) {
	t.Helper()
	if _, err := telemetry.SetupSDK(t.Context()); err != nil { // Its first call sets the provider, so before the test does.
		t.Fatalf("SetupSDK: %v", err)
	}
	spans := tracetest.NewInMemoryExporter()
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans)))
	defer otel.SetTracerProvider(old)

	err := Run(t.Context())
	recorded := 0
	for _, span := range spans.GetSpans() {
		if span.Name == "repair_rollups.pass" {
			recorded += len(span.Events)
			if span.Status.Code != codes.Error {
				t.Errorf("the pass's span is marked %v, want Error", span.Status.Code)
			}
		}
	}
	return recorded, err
}

// counts checks how many events the 30-minute and the daily rollup count.
func (s stack) counts(t *testing.T, when string, halfHours, days int64) {
	t.Helper()
	for table, want := range map[string]int64{"dashboard_event_rollup_30m": halfHours, "dashboard_event_rollup_daily": days} {
		var n int64
		if err := s.ch.Conn.QueryRow(t.Context(), "SELECT sum(toInt64(cnt) + correction) FROM "+table+" WHERE dim_name = '$__total__'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Errorf("%s: %s counts %d events, want %d", when, table, n, want)
		}
	}
}

// marks returns when each rollup was last repaired, as far as the next run knows.
func (s stack) marks(t *testing.T) [2]time.Time {
	t.Helper()
	state := cron.NewState(s.pg.PgRO, s.pg.PgW, cron.JobRepairRollups)
	var marks [2]time.Time
	for i, task := range []cron.Task{taskHalfHours, taskDays} {
		at, err := state.LastRun(t.Context(), task)
		if err != nil {
			t.Fatal(err)
		}
		marks[i] = at
	}
	return marks
}

func TestRun(t *testing.T) {
	s := setupStack(t)
	s.send(t, 3*day, long, long)
	s.send(t, time.Since(firstDay(time.Now()))-day, long, long)
	s.counts(t, "before", 4, 4)
	begun := time.Now()
	s.run(t)
	s.counts(t, "after a run", 2, 2)
	for i, at := range s.marks(t) {
		if at.Before(begun.Add(-time.Minute)) || at.After(time.Now().Add(time.Minute)) {
			t.Errorf("mark %d = %v, want the time of the run", i, at)
		}
	}

	s.send(t, 2*day, 0) // too new, and right
	s.run(t)
	s.counts(t, "after another", 3, 3)
}

// Off, the default, a pass opens no database, so it can't correct anything. On, it fails at this address, which can't be parsed.
func TestOffDoesNothing(t *testing.T) {
	const enabled = "PUG_ROLLUP_REPAIR_ENABLED"
	t.Setenv("DATABASE_URL", "no address")
	t.Setenv(enabled, "true")
	if err := Run(t.Context()); err == nil {
		t.Error("on, the pass did without a database")
	}
	t.Setenv(enabled, "false")
	if err := Run(t.Context()); err != nil {
		t.Errorf("off, the pass failed: %v", err)
	}
	if err := os.Unsetenv(enabled); err != nil { // t.Setenv puts back what was there
		t.Fatal(err)
	}
	if err := Run(t.Context()); err != nil {
		t.Errorf("by default, the pass did something: %v", err)
	}
}

// A copy of an older event takes the command.
func TestRunLooksBack30Days(t *testing.T) {
	s := setupStack(t)
	s.send(t, 32*day, long, long)
	s.run(t)
	s.counts(t, "an event 32 days old", 2, 2)
}

// After the first run, only a half hour or day that got events since the last one is looked at.
func TestRunLooksAtWhatIsNew(t *testing.T) {
	s := setupStack(t)
	s.run(t)
	s.send(t, 3*day, 2*time.Hour, 2*time.Hour)
	s.run(t)
	s.counts(t, "copies from before the last run", 2, 2)
	s.send(t, 5*day, 5*time.Minute, 5*time.Minute) // as from an insert that the last run was too early for
	s.run(t)
	s.counts(t, "copies from just before the last run", 3, 3)
}

func TestRunAfterOneThatWasSkipped(t *testing.T) {
	s := setupStack(t)
	s.run(t)
	marks := s.marks(t)
	s.send(t, 3*day, 5*time.Minute, 5*time.Minute)
	s.exec(t, "SYSTEM STOP MERGES events") // a delete waits while they are stopped
	s.exec(t, "ALTER TABLE events DELETE WHERE project_id = 'nobody' SETTINGS mutations_sync = 0")
	s.run(t)
	s.counts(t, "with a delete under way", 2, 2)
	if got := s.marks(t); got != marks {
		t.Errorf("marks = %v after a skipped run, want %v as before", got, marks)
	}
	s.exec(t, "SYSTEM START MERGES events")
	s.exec(t, "ALTER TABLE events DELETE WHERE project_id = 'nobody' SETTINGS mutations_sync = 2")
	s.run(t)
	s.counts(t, "once the delete is done", 1, 1)
}

// One rollup's failure doesn't keep the job from the other. It fails the run, and is recorded on its span once.
func TestRunAfterOneThatFailed(t *testing.T) {
	s := setupStack(t)
	s.send(t, 3*day, long, long)
	s.exec(t, "ALTER TABLE dashboard_event_rollup_30m RENAME COLUMN correction TO gone")
	if recorded, err := failedRun(t); err == nil || recorded != 1 {
		t.Errorf("without the 30-minute rollup's column, Run = %v with %d errors on its span, want the failure once", err, recorded)
	}
	s.exec(t, "ALTER TABLE dashboard_event_rollup_30m RENAME COLUMN gone TO correction")
	s.counts(t, "after a run that failed for the 30-minute rollup", 2, 1)
	if marks := s.marks(t); !marks[0].IsZero() || marks[1].IsZero() {
		t.Errorf("marks = %v, want one for the daily rollup alone", marks)
	}
	s.run(t)
	s.counts(t, "after the next run", 1, 1)
}

// An earlier run's correction can go on in ClickHouse after its own process has died.
func TestRunBesideACorrection(t *testing.T) {
	s := setupStack(t)
	s.send(t, 3*day, long, long)
	var database string
	if err := s.ch.Conn.QueryRow(t.Context(), "SELECT currentDatabase()").Scan(&database); err != nil {
		t.Fatal(err)
	}
	id := "repair of dashboard_event_rollup_30m in " + database
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() {
		ended <- s.ch.Conn.Exec(clickhouse.Context(ctx, clickhouse.WithQueryID(id)),
			"SELECT count() FROM numbers(600) WHERE NOT ignore(sleepEachRow(0.1)) SETTINGS max_block_size = 1")
	}()
	for running := uint64(0); running == 0; {
		select {
		case err := <-ended:
			t.Fatalf("the stand-in ended: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		if err := s.ch.Conn.QueryRow(t.Context(), "SELECT count() FROM system.processes WHERE query_id = ?", id).Scan(&running); err != nil {
			t.Fatal(err)
		}
	}
	s.run(t)
	cancel()
	if err := <-ended; err == nil {
		t.Error("the stand-in had ended by itself")
	}
	s.counts(t, "beside a correction of the 30-minute rollup", 2, 1)
	if marks := s.marks(t); !marks[0].IsZero() || marks[1].IsZero() {
		t.Errorf("marks = %v, want one for the daily rollup alone", marks)
	}
}

// interrupted runs then after each correction, before the pass goes on.
type interrupted struct {
	driver.Conn
	then func()
}

func (c interrupted) Exec(ctx context.Context, query string, args ...any) error {
	err := c.Conn.Exec(ctx, query, args...)
	c.then()
	return err
}

// A delete that comes and goes meanwhile can take the rows that a correction is about, so the next pass has to look again.
func TestPassNoticesADeleteMeanwhile(t *testing.T) {
	s := setupStack(t)
	s.send(t, 3*day, long, long)
	conn := interrupted{s.ch.Conn, func() {
		s.exec(t, "ALTER TABLE events DELETE WHERE project_id = 'globex' SETTINGS mutations_sync = 2")
	}}
	p := pass{repairer: rolluprepair.New(conn), state: cron.NewState(s.pg.PgRO, s.pg.PgW, cron.JobRepairRollups)}
	if err := p.repair(t.Context(), rolluprepair.HalfHours, taskHalfHours); err != nil {
		t.Fatal(err)
	}
	s.counts(t, "after a pass over the 30-minute rollup", 1, 2)
	if marks := s.marks(t); !marks[0].IsZero() {
		t.Errorf("the pass noted %v, as if nothing had come between", marks[0])
	}
}

// failing is a ClickHouse that takes left more statements, and in place of the one after them runs refused, which fails.
type failing struct {
	driver.Conn
	left    int
	refused string
}

func (c *failing) next(query string, args []any) (string, []any) {
	c.left--
	if c.left == -1 {
		return c.refused, nil
	}
	return query, args
}

func (c *failing) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	query, args = c.next(query, args)
	return c.Conn.Query(ctx, query, args...)
}

func (c *failing) QueryRow(ctx context.Context, query string, args ...any) driver.Row {
	query, args = c.next(query, args)
	return c.Conn.QueryRow(ctx, query, args...)
}

func (c *failing) Exec(ctx context.Context, query string, args ...any) error {
	query, args = c.next(query, args)
	return c.Conn.Exec(ctx, query, args...)
}

// Whichever statement of a pass ClickHouse refuses, the pass fails, has that error on its span once, and notes no time, so the next
// one makes up for it. A query past a limit is a case of its own, since insights, which asks for the cores, only warns of one.
func TestPassFailsWithAnyOfItsStatements(t *testing.T) {
	for name, refused := range map[string]string{
		"an error": "SELECT throwIf(1, 'refused')",
		"a limit":  "SELECT number FROM numbers(2) SETTINGS max_rows_to_read = 1",
	} {
		t.Run(name, func(t *testing.T) {
			s := setupStack(t)
			state := cron.NewState(s.pg.PgRO, s.pg.PgW, cron.JobRepairRollups)
			spans := tracetest.NewInMemoryExporter()
			tracer := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans)).Tracer("")
			for n := 0; ; n++ {
				s.send(t, 3*day, long, long)
				conn := &failing{s.ch.Conn, n, refused}
				ctx, span := tracer.Start(t.Context(), "pass")
				err := pass{repairer: rolluprepair.New(conn), state: state}.repair(ctx, rolluprepair.HalfHours, taskHalfHours)
				span.End()
				if conn.left >= 0 { // it has n statements, and none was refused
					if err != nil {
						t.Errorf("a pass that nothing refused: %v", err)
					}
					s.counts(t, "after it", int64(n+1), int64(2*n+2)) // of the daily rollup's copies, none is taken off here
					return
				}
				if recorded := len(spans.GetSpans()[n].Events); err == nil || recorded != 1 {
					t.Errorf("a pass whose statement %d was refused: %v, with %d errors on its span, want that one", n+1, err, recorded)
				}
				if marks := s.marks(t); !marks[0].IsZero() {
					t.Fatalf("a pass whose statement %d was refused noted %v", n+1, marks[0])
				}
			}
		})
	}
}

// Nobody reads a list before a pass corrects, so its log has to say where more than half of a month's events go.
func TestPassNamesAMonthThatLosesMoreThanHalf(t *testing.T) {
	s := setupStack(t)
	s.send(t, 3*day, long, long, long)
	var logged bytes.Buffer
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	p := pass{repairer: rolluprepair.New(s.ch.Conn), state: cron.NewState(s.pg.PgRO, s.pg.PgW, cron.JobRepairRollups)}
	if err := p.repair(t.Context(), rolluprepair.HalfHours, taskHalfHours); err != nil {
		t.Fatal(err)
	}
	s.counts(t, "after a pass over the 30-minute rollup", 1, 3)
	month := time.Now().Add(-3 * day).UTC().Format("2006-01")
	want := "level=WARN msg=\"a project's month loses more than half of its events\" table=dashboard_event_rollup_30m project_id=acme month=" + month + " counted=3 too_many=2"
	if !strings.Contains(logged.String(), want) {
		t.Errorf("the pass logged\n%swithout\n%s", logged.String(), want)
	}
}

// Contention is not failure, and the pass must not run beside the holder.
func TestRunExitsZeroWhileAnotherPassHoldsTheLock(t *testing.T) {
	s := setupStack(t)
	s.send(t, 3*day, long, long)
	holder, err := s.pg.PgW.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(t.Context()) }()
	if acquired, err := dbwrite.New(holder).TryCronLock(t.Context(), int64(cron.LockRepairRollups)); err != nil || !acquired {
		t.Fatalf("TryCronLock = %t, %v", acquired, err)
	}
	s.run(t)
	s.counts(t, "while another pass holds the lock", 2, 2)
}

// What a pass can't start with fails it, says what it is, and is recorded on its span once: by the pool, if one can't be opened.
func TestRunRecordsAFailedSetupOnce(t *testing.T) {
	for _, tc := range []struct{ name, setting, value, step string }{
		{"a switch that is neither on nor off", "PUG_ROLLUP_REPAIR_ENABLED", "maybe", "rollup repair config"},
		{"no Postgres address", "DATABASE_URL", "", "postgres config"},
		{"a Postgres address that can't be read", "DATABASE_URL", "postgres://127.0.0.1:port/pug", "postgres writer pool"},
		{"no ClickHouse address", "CLICKHOUSE_URL", "", "clickhouse config"},
		{"no ClickHouse", "CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default", "clickhouse writer pool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PUG_ROLLUP_REPAIR_ENABLED", "true")
			t.Setenv("DATABASE_URL", "postgres://127.0.0.1:1/pug")
			t.Setenv("CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default")
			t.Setenv(tc.setting, tc.value)
			if tc.value == "" {
				if err := os.Unsetenv(tc.setting); err != nil { // t.Setenv puts back what was there
					t.Fatal(err)
				}
			}
			recorded, err := failedRun(t)
			if err == nil || !strings.HasPrefix(err.Error(), "rollup repair pass setup: "+tc.step+": ") {
				t.Errorf("Run = %v, want an error about the %s", err, tc.step)
			}
			if recorded != 1 {
				t.Errorf("the pass's span has %d errors, want the failure once", recorded)
			}
		})
	}
}

func TestFirstDay(t *testing.T) {
	for now, want := range map[string]string{
		"2026-12-31T10:00:00Z": "2026-12-01",
		"2026-12-01T10:00:00Z": "2026-11-02", // retention can have cut November's first in Kolkata
		"2027-01-05T23:59:59Z": "2026-12-06",
		"2027-03-01T00:00:00Z": "2027-02-02", // 30 days ago was in January
		"2027-03-04T10:00:00Z": "2027-02-02",
		"2027-03-05T10:00:00Z": "2027-02-03",
	} {
		at, err := time.Parse(time.RFC3339, now)
		if err != nil {
			t.Fatal(err)
		}
		if got := firstDay(at).Format(time.DateOnly); got != want {
			t.Errorf("firstDay(%s) = %s, want %s", now, got, want)
		}
	}
}
