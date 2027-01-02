package ideas

import (
	"fmt"
	"strings"
	"testing"

	"github.com/rs/xid"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// stack is what Run reads: a project with an idea that was never tested.
type stack struct {
	pg            *testutil.TestPostgres
	ch            *testutil.TestClickHouse
	project, idea string
}

func setupStack(t *testing.T) stack {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	s := stack{pg: testutil.SetupPostgres(t), ch: testutil.SetupClickHouse(t), project: xid.New().String(), idea: xid.New().String()}
	t.Setenv("DATABASE_URL", s.pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", s.ch.URL)
	org := xid.New().String()
	s.exec(t, "insert into orgs (id, display_name) values ($1, 'Org')", org)
	s.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'Project')", s.project, org)
	s.exec(t, `insert into ideas (id, project_id, event, outcome, event_key, outcome_key, tried_count)
		values ($1, $2, '{"kind": "invite_sent"}', '{"sameDayEvent": {"event": {"kind": "signup"}}}', 'event', 'outcome', 1)`, s.idea, s.project)
	return s
}

func (s stack) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.pg.PgW.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// want checks whether the idea was tested, and whether the job is known to have run.
func (s stack) want(t *testing.T, tested, ran bool) {
	t.Helper()
	var got bool
	if err := s.pg.PgW.QueryRow(t.Context(), "select test_time is not null from ideas where id = $1", s.idea).Scan(&got); err != nil {
		t.Fatal(err)
	}
	last, err := cron.NewState(s.pg.PgRO, s.pg.PgW, cron.JobIdeas).LastRun(t.Context(), cron.TaskTestIdeas)
	if err != nil {
		t.Fatal(err)
	}
	if got != tested || last.IsZero() == ran {
		t.Errorf("tested = %t, last run at %v, want tested = %t and a run = %t", got, last, tested, ran)
	}
}

func TestRun(t *testing.T) {
	s := setupStack(t)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.want(t, true, true)
}

// The page says from when it was last done whether anybody tests at night, also in a project whose first idea is new.
func TestRunWithNothingToTest(t *testing.T) {
	s := setupStack(t)
	s.exec(t, "update ideas set delete_time = now(), event = null, outcome = null where id = $1", s.idea)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.want(t, false, true)
}

// A run with nothing left to do doesn't say that the job works when all it tried that day was in vain, or the page would
// promise a test that never comes.
func TestRunAfterOneInVain(t *testing.T) {
	s := setupStack(t)
	// An hour ahead, so that no midnight comes in between.
	s.exec(t, "update ideas set attempt_time = now() + interval '1 hour' where id = $1", s.idea)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.want(t, false, false)
}

// Nobody waits for its answers, so its queries leave most of ClickHouse's cores to those who do, and get 2 minutes each.
func TestRunIsGentle(t *testing.T) {
	s := setupStack(t)
	t.Setenv("PUG_INSIGHTS_MAX_MEMORY_USAGE", "5000000000")
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := s.ch.Conn.Exec(t.Context(), "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatal(err)
	}
	var cores, seconds uint64
	var sent []string
	if err := s.ch.Conn.QueryRow(t.Context(), `SELECT toUInt64(getSetting('max_threads')),
		max(toUInt64OrZero(Settings['max_execution_time'])),
		groupUniqArray(Settings['max_threads'] || ' threads, ' || Settings['max_memory_usage'] || ' bytes') FROM system.query_log
		WHERE type = 'QueryFinish' AND current_database = currentDatabase() AND position(query, ?) > 0
		AND position(query, 'query_log') = 0`, s.project).Scan(&cores, &seconds, &sent); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%d threads, 5000000000 bytes", max(1, cores/4)); len(sent) != 1 || sent[0] != want {
		t.Errorf("its queries ran with %q, want %q", sent, want)
	}
	if seconds < 60 || seconds > 125 { // WithTimeLimit adds 5
		t.Errorf("ClickHouse gave a query %d seconds, want 2 minutes", seconds)
	}
}

// Contention is not failure, and the pass must not run beside the holder.
func TestRunExitsZeroWhileAnotherPassHoldsTheLock(t *testing.T) {
	s := setupStack(t)
	holder, err := s.pg.PgW.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = holder.Rollback(t.Context()) }()
	if acquired, err := dbwrite.New(holder).TryCronLock(t.Context(), int64(cron.LockIdeas)); err != nil || !acquired {
		t.Fatalf("TryCronLock = %t, %v", acquired, err)
	}
	if err := Run(t.Context()); err != nil {
		t.Errorf("Run = %v, want nil while another pass holds the lock", err)
	}
	s.want(t, false, false)
}

// A pass that tested nothing, or a dependency that won't come up, fails the run, the CronJob's only signal.
func TestRunFails(t *testing.T) {
	for name, breaks := range map[string]func(t *testing.T, s stack) error{
		"no events table": func(t *testing.T, s stack) error { return s.ch.Conn.Exec(t.Context(), "drop table events") },
		"no Postgres":     func(t *testing.T, _ stack) error { t.Setenv("DATABASE_URL", "postgres://127.0.0.1:1/pug"); return nil },
		"no ClickHouse": func(t *testing.T, _ stack) error {
			t.Setenv("CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default")
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := setupStack(t)
			if err := breaks(t, s); err != nil {
				t.Fatal(err)
			}
			if err := Run(t.Context()); err == nil {
				t.Error("Run = nil, want an error")
			}
			s.want(t, false, false)
		})
	}
}

// recorded makes a run, which has to fail, and returns the errors on the pass's span.
func recorded(t *testing.T) []string {
	t.Helper()
	if _, err := telemetry.SetupSDK(t.Context()); err != nil { // Its first call sets the provider, so before the test does.
		t.Fatalf("SetupSDK: %v", err)
	}
	spans := tracetest.NewInMemoryExporter()
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans)))
	defer otel.SetTracerProvider(old)

	if err := Run(t.Context()); err == nil {
		t.Fatal("Run = nil, want an error")
	}
	var messages []string
	for _, span := range spans.GetSpans() {
		if span.Name != "ideas.pass" {
			continue
		}
		for _, event := range span.Events {
			for _, a := range event.Attributes {
				if a.Key == "exception.message" {
					messages = append(messages, a.Value.AsString())
				}
			}
		}
	}
	return messages
}

// What fails a run is recorded where it arises, and not again at the run's end.
func TestRunRecordsAFailureOnce(t *testing.T) {
	for name, c := range map[string]struct {
		breaks func(t *testing.T, s stack)
		says   string
		times  int // how often that failed
	}{
		"no idea could be tested": {func(t *testing.T, s stack) {
			if err := s.ch.Conn.Exec(t.Context(), "drop table events"); err != nil {
				t.Fatal(err)
			}
		}, "none of 1 ideas could be tested", 1},
		// Each of the two things that the job does has its own.
		"no place for the times it ran": {func(t *testing.T, s stack) { s.exec(t, "drop table cron_state") }, "cron_state", 2},
		"a limit before the first test": {func(t *testing.T, s stack) {
			t.Setenv("PUG_INSIGHTS_MAX_MEMORY_USAGE", "1")
			t.Setenv("CLICKHOUSE_URL", s.ch.URL+"?max_untracked_memory=0") // or ClickHouse lets the first 4 MiB go
		}, "how many cores it has", 1},
	} {
		t.Run(name, func(t *testing.T) {
			c.breaks(t, setupStack(t))
			got, n := recorded(t), 0
			for _, message := range got {
				if strings.Contains(message, c.says) {
					n++
				}
			}
			if n != c.times {
				t.Errorf("the pass's span has the errors %q, want %q %d times", got, c.says, c.times)
			}
		})
	}
}

// The pools record their own failures on the pass's span.
func TestRunRecordsAPoolFailureOnce(t *testing.T) {
	t.Setenv("CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default")
	for name, url := range map[string]string{
		"a Postgres address that can't be read": "postgres://127.0.0.1:port/pug",
		"no ClickHouse":                         "postgres://127.0.0.1:1/pug",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DATABASE_URL", url)
			if got := recorded(t); len(got) != 1 {
				t.Errorf("the pass's span has the errors %q, want the failure once", got)
			}
		})
	}
}

// searched says whether the project was searched, and whether the job is known to search.
func (s stack) searched(t *testing.T) (searched, known bool) {
	t.Helper()
	if err := s.pg.PgW.QueryRow(t.Context(), "select count(*) > 0 from idea_searches where project_id = $1 and search_time is not null", s.project).Scan(&searched); err != nil {
		t.Fatal(err)
	}
	last, err := cron.NewState(s.pg.PgRO, s.pg.PgW, cron.JobIdeas).LastRun(t.Context(), cron.TaskSearchIdeas)
	if err != nil {
		t.Fatal(err)
	}
	return searched, !last.IsZero()
}

// The same run looks for ideas by itself, unless somebody has turned that off. Then the page has to know it.
func TestRunSearches(t *testing.T) {
	for setting, want := range map[string]bool{"": true, "true": true, "false": false} {
		t.Run(setting, func(t *testing.T) {
			s := setupStack(t)
			t.Setenv("PUG_IDEA_SEARCH_ENABLED", setting)
			s.exec(t, "update projects set create_time = now() - interval '3 days' where id = $1", s.project)
			if err := Run(t.Context()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			s.want(t, true, true)
			if searched, known := s.searched(t); searched != want || known != want {
				t.Errorf("searched = %t, known to search = %t, want %t", searched, known, want)
			}
		})
	}
}

// A goal's filters can name a person, so what pug tried for one that is gone goes in the next run, whether or not the job still
// searches and whatever else of it works.
func TestRunForgetsGoals(t *testing.T) {
	for name, breaks := range map[string]func(t *testing.T, s stack) error{
		"it searches":           func(*testing.T, stack) error { return nil },
		"it no longer searches": func(t *testing.T, _ stack) error { t.Setenv("PUG_IDEA_SEARCH_ENABLED", "false"); return nil },
		"nothing can be tested": func(t *testing.T, s stack) error { return s.ch.Conn.Exec(t.Context(), "drop table events") },
	} {
		t.Run(name, func(t *testing.T) {
			s := setupStack(t)
			s.exec(t, "insert into idea_searches (project_id, outcome_key, result, search_time) values ($1, 'gone', '{}', now())", s.project)
			s.exec(t, `insert into ideas (id, project_id, event, outcome, event_key, outcome_key, tried_count, create_time, delete_time, search_time)
				values ($1, $2, '{"kind": "search"}', '{"sameDayEvent": {"event": {"kind": "purchase"}}}', 'event', 'gone', 1, now(), now(), now())`,
				xid.New().String(), s.project)
			if err := breaks(t, s); err != nil {
				t.Fatal(err)
			}
			_ = Run(t.Context()) // which fails when nothing can be tested
			var left int
			if err := s.pg.PgW.QueryRow(t.Context(), `select (select count(*) from idea_searches where outcome_key = 'gone')
				+ (select count(*) from ideas where outcome_key = 'gone')`).Scan(&left); err != nil {
				t.Fatal(err)
			}
			if left != 0 {
				t.Errorf("%d rows are left of what pug tried for the goal, want none", left)
			}
		})
	}
}

// Without a project's goals nobody knows what to take out. The run tests its ideas all the same and fails, or nobody would hear of it.
func TestRunWhenGoalsCantBeRead(t *testing.T) {
	t.Setenv("PUG_IDEA_SEARCH_ENABLED", "false")
	s := setupStack(t)
	s.exec(t, "insert into idea_searches (project_id, outcome_key, attempt_time) values ($1, 'gone', now())", s.project)
	s.exec(t, `insert into goals (id, project_id, display_name, event) values ($1, $2, 'Buy', '{"kind": 1}')`, xid.New().String(), s.project)
	if err := Run(t.Context()); err == nil {
		t.Error("Run = nil, want the error of the goals")
	}
	s.want(t, true, true)
}

// An idea that can't be tested says nothing about the searches. The run still fails, or nobody would hear of it.
func TestRunSearchesWhenNoIdeaCanBeTested(t *testing.T) {
	s := setupStack(t)
	s.exec(t, "update projects set create_time = now() - interval '3 days' where id = $1", s.project)
	s.exec(t, `update ideas set event = '{"kind": 1}' where id = $1`, s.idea)
	if err := Run(t.Context()); err == nil {
		t.Error("Run = nil, want an error of the idea that can't be read")
	}
	s.want(t, false, false)
	if searched, known := s.searched(t); !searched || !known {
		t.Errorf("searched = %t, known to search = %t, want both", searched, known)
	}
}

// Two searches for one project mustn't run at once, and a run that found the lock taken does nothing at all.
func TestRunSearchesUnderTheLock(t *testing.T) {
	s := setupStack(t)
	s.exec(t, "update projects set create_time = now() - interval '3 days' where id = $1", s.project)
	holder, err := s.pg.PgW.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = holder.Rollback(t.Context()) }()
	if acquired, err := dbwrite.New(holder).TryCronLock(t.Context(), int64(cron.LockIdeas)); err != nil || !acquired {
		t.Fatalf("TryCronLock = %t, %v", acquired, err)
	}
	if err := Run(t.Context()); err != nil {
		t.Errorf("Run = %v, want nil while another pass holds the lock", err)
	}
	if searched, known := s.searched(t); searched || known {
		t.Errorf("searched = %t, known to search = %t, want neither", searched, known)
	}
}

// What a project tries is looked at in the same run, whether pug looks for ideas by itself or not, and also when none of the
// ideas can be tested.
func TestRunLooksAtTries(t *testing.T) {
	for name, c := range map[string]struct {
		searches string
		fails    bool // whether its idea can't be tested
	}{"with the searches": {"true", false}, "without the searches": {"false", false}, "without a test": {"false", true}} {
		t.Run(name, func(t *testing.T) {
			s := setupStack(t)
			t.Setenv("PUG_IDEA_SEARCH_ENABLED", c.searches)
			s.exec(t, `insert into idea_tries (id, project_id, idea_id, outcome_key, state, start_time, look_time)
				values ($1, $2, $3, 'outcome', '{}', now() - interval '3 days', now() - interval '2 days')`, xid.New().String(), s.project, s.idea)
			if c.fails {
				s.exec(t, "create function refuse() returns trigger language plpgsql as 'begin raise exception ''refused''; end'")
				s.exec(t, "create trigger refuse before update of attempt_time on ideas for each row execute function refuse()")
			}
			if err := Run(t.Context()); (err != nil) != c.fails {
				t.Fatalf("Run = %v, want an error = %t", err, c.fails)
			}
			var verdict string
			if err := s.pg.PgW.QueryRow(t.Context(), "select coalesce(state->>'verdict', '') from idea_tries").Scan(&verdict); err != nil {
				t.Fatal(err)
			}
			if verdict != "VERDICT_NEEDS_MORE_PEOPLE" {
				t.Errorf("the try says %q, want that it needs more people", verdict)
			}
		})
	}
}
