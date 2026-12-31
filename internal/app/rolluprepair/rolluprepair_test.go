package rolluprepair_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/app/rolluprepair"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

type stores struct {
	*testutil.TestClickHouse
	pgW *pgxpool.Pool
}

func setup(t *testing.T) stores {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	return stores{testutil.SetupClickHouseIST(t), testutil.SetupPostgres(t).PgW}
}

// send sends n purchases of a project, a second apart from occurred on, as often as times says. The last time was ago.
func send(t *testing.T, ch stores, project, occurred string, n, times int, ago time.Duration) {
	t.Helper()
	at, err := time.Parse(time.RFC3339, occurred)
	if err != nil {
		t.Fatal(err)
	}
	var events []testutil.Event
	for i := range n {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: project, DistinctID: "user", Kind: "purchase", SessionID: uuid.NewString(),
			Auto: map[string]string{"$country": "DE"}, OccurTime: at.Add(time.Duration(i) * time.Second),
		})
	}
	for i := range times {
		sent := slices.Clone(events)
		for j := range sent {
			sent[j].InsertTime = time.Now().Add(-ago - time.Duration(times-1-i)*time.Second)
		}
		testutil.InsertEvents(t.Context(), t, ch.Conn, sent...)
	}
}

func repair(t *testing.T, ch stores, opts rolluprepair.Options) (string, error) {
	t.Helper()
	var out strings.Builder
	var pgW *pgxpool.Pool // as from the command, which opens it only to correct
	if opts.Apply {
		pgW = ch.pgW
	}
	err := rolluprepair.Repair(t.Context(), ch.Conn, pgW, &out, opts)
	return out.String(), err
}

// check fails unless the command prints want, less the blanks at the start of each line, and no error.
func check(t *testing.T, ch stores, opts rolluprepair.Options, want string) {
	t.Helper()
	got, err := repair(t, ch, opts)
	if err != nil {
		t.Fatalf("Repair(%+v): %v", opts, err)
	}
	if want = strings.ReplaceAll(strings.TrimPrefix(want, "\n"), "\t", ""); got != want {
		t.Errorf("Repair(%+v) printed\n%s\nwant\n%s", opts, got, want)
	}
}

func day(s string) time.Time {
	at, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return at
}

const long = 10 * time.Minute

const nothing = `
	30-minute rollup
	Nothing is off.

	daily rollup
	Nothing is off.
	`

func TestRepairListsAndThenCorrects(t *testing.T) {
	ch := setup(t)
	check(t, ch, rolluprepair.Options{}, nothing)

	send(t, ch, "acme", "2026-12-09T20:05:00Z", 5, 2, long) // the 10th in Kolkata
	send(t, ch, "acme", "2026-12-09T20:35:00Z", 1, 2, long)
	send(t, ch, "globex", "2026-12-09T10:05:00Z", 2, 2, long)
	const list = `
	30-minute rollup
	PROJECT  EVENT     DAY         STORED  COUNTED
	acme     purchase  2026-12-09  6       12
	globex   purchase  2026-12-09  2       4
	%s

	daily rollup
	PROJECT  EVENT     DAY         STORED  COUNTED
	globex   purchase  2026-12-09  2       4
	acme     purchase  2026-12-10  6       12
	%s
	`
	const unchanged = "Nothing was changed. Run this again with --apply to correct it."
	for range 2 {
		check(t, ch, rolluprepair.Options{}, strings.ReplaceAll(list, "%s", unchanged))
	}
	corrected := strings.Replace(strings.Replace(list, "%s", "Corrected.", 1), "%s", "Corrected.", 1)
	check(t, ch, rolluprepair.Options{Apply: true}, corrected)
	check(t, ch, rolluprepair.Options{Apply: true}, nothing)
}

func TestRepairKeepsToItsOptions(t *testing.T) {
	ch := setup(t)
	for _, occurred := range []string{"2026-12-08T10:05:00Z", "2026-12-09T10:05:00Z", "2026-12-10T10:05:00Z", "2026-12-11T10:05:00Z"} {
		send(t, ch, "acme", occurred, 1, 2, long)
		send(t, ch, "globex", occurred, 1, 2, long)
	}
	const rows = `PROJECT  EVENT     DAY         STORED  COUNTED
	acme     purchase  2026-12-09  1       2
	acme     purchase  2026-12-10  1       2
	Nothing was changed. Run this again with --apply to correct it.
	`
	check(t, ch, rolluprepair.Options{ProjectID: "acme", Kind: "purchase", From: day("2026-12-09"), To: day("2026-12-10")},
		"\n30-minute rollup\n"+rows+"\ndaily rollup\n"+rows)
	check(t, ch, rolluprepair.Options{Kind: "signup"}, nothing)
}

// A value with a new event is left for a later run, and the command says so.
func TestRepairSaysWhatIsStillOff(t *testing.T) {
	ch := setup(t)
	send(t, ch, "acme", "2026-12-09T10:05:00Z", 1, 2, long)
	send(t, ch, "acme", "2026-12-10T10:05:00Z", 1, 2, 0)
	const rows = `PROJECT  EVENT     DAY         STORED  COUNTED
	acme     purchase  2026-12-09  1       2
	acme     purchase  2026-12-10  1       2
	`
	const end = "Corrected, except where an event has just arrived. Run this again in a few minutes.\n"
	check(t, ch, rolluprepair.Options{Apply: true}, "\n30-minute rollup\n"+rows+end+"\ndaily rollup\n"+rows+end)
}

func TestRepairAsksBeforeAMonthLosesMoreThanHalf(t *testing.T) {
	ch := setup(t)
	send(t, ch, "acme", "2026-12-09T10:05:00Z", 2, 5, long)
	send(t, ch, "globex", "2026-12-09T10:05:00Z", 1, 2, long)
	const list = `PROJECT  EVENT     DAY         STORED  COUNTED
	acme     purchase  2026-12-09  2       10
	globex   purchase  2026-12-09  1       2
	Left out: acme's December 2026, which would lose 8 of its 10 events. If that is right, run this again with --project acme.
	Corrected.
	`
	check(t, ch, rolluprepair.Options{Apply: true}, "\n30-minute rollup\n"+list+"\ndaily rollup\n"+list)
	const acme = `PROJECT  EVENT     DAY         STORED  COUNTED
	acme     purchase  2026-12-09  2       10
	`
	const alone = acme + `Left out: acme's December 2026, which would lose 8 of its 10 events. If that is right, run this again with --project acme.
	`
	check(t, ch, rolluprepair.Options{Apply: true}, "\n30-minute rollup\n"+alone+"\ndaily rollup\n"+alone)
	check(t, ch, rolluprepair.Options{Apply: true, ProjectID: "acme"}, "\n30-minute rollup\n"+acme+"Corrected.\n\ndaily rollup\n"+acme+"Corrected.\n")
	check(t, ch, rolluprepair.Options{}, nothing)
}

// The command and the hourly job don't correct at the same time.
func TestRepairTakesTheJobsLock(t *testing.T) {
	ch := setup(t)
	send(t, ch, "acme", "2026-12-09T10:05:00Z", 1, 2, long)
	const rows = `PROJECT  EVENT     DAY         STORED  COUNTED
	acme     purchase  2026-12-09  1       2
	Nothing was changed. Run this again with --apply to correct it.
	`
	const list = "\n30-minute rollup\n" + rows + "\ndaily rollup\n" + rows
	if err := cron.WithLock(t.Context(), ch.pgW, cron.JobRepairRollups, func(context.Context) error {
		out, err := repair(t, ch, rolluprepair.Options{Apply: true})
		if out != "" || err == nil || err.Error() != "another repair is running, so run this again in a few minutes" {
			t.Errorf("Repair beside the job: %q, %v, want only that another repair is running", out, err)
		}
		check(t, ch, rolluprepair.Options{}, list)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A rollup that something else works on is left alone, and the other one isn't.
func TestRepairSkipsABusyRollup(t *testing.T) {
	ch := setup(t)
	send(t, ch, "acme", "2026-12-09T10:05:00Z", 1, 2, long)
	if err := ch.Conn.Exec(t.Context(), "DROP VIEW dashboard_event_rollup_30m_mv SYNC"); err != nil {
		t.Fatal(err)
	}
	out, err := repair(t, ch, rolluprepair.Options{Apply: true})
	if err == nil || err.Error() != "30-minute rollup: it isn't built, or is being rebuilt" {
		t.Errorf("Repair: %v, want that the 30-minute rollup isn't built", err)
	}
	const want = `daily rollup
PROJECT  EVENT     DAY         STORED  COUNTED
acme     purchase  2026-12-09  1       2
Corrected.
`
	if out != want {
		t.Errorf("Repair printed\n%s\nwant\n%s", out, want)
	}
}

// interrupted runs then after each correction, before the command goes on.
type interrupted struct {
	driver.Conn
	then func()
}

func (c interrupted) Exec(ctx context.Context, query string, args ...any) error {
	err := c.Conn.Exec(ctx, query, args...)
	c.then()
	return err
}

// A delete that comes and goes meanwhile can take the rows that a correction is about, so the command doesn't call it corrected.
func TestRepairNoticesADeleteMeanwhile(t *testing.T) {
	ch := setup(t)
	send(t, ch, "acme", "2026-12-09T10:05:00Z", 1, 2, long)
	conn := interrupted{ch.Conn, func() {
		if err := ch.Conn.Exec(t.Context(), "ALTER TABLE dashboard_event_rollup_30m DELETE WHERE project_id = 'globex' SETTINGS mutations_sync = 2"); err != nil {
			t.Error(err)
		}
	}}
	var out strings.Builder
	err := rolluprepair.Repair(t.Context(), conn, ch.pgW, &out, rolluprepair.Options{Apply: true})
	if err == nil || err.Error() != "30-minute rollup: a rebuild or a delete began meanwhile, so run this again" {
		t.Errorf("Repair: %v, want that it has to run again for the 30-minute rollup alone", err)
	}
	const rows = `PROJECT  EVENT     DAY         STORED  COUNTED
acme     purchase  2026-12-09  1       2
`
	if want := "30-minute rollup\n" + rows + "\ndaily rollup\n" + rows + "Corrected.\n"; out.String() != want {
		t.Errorf("Repair printed\n%s\nwant\n%s", out.String(), want)
	}
}
