package tiles

import (
	"testing"
	"time"

	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/core/dashboards"
	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// stack is what Run reads: a saved tile whose question is on the cron's list, and an old answer
// to it.
type stack struct {
	pg       *testutil.TestPostgres
	ch       *testutil.TestClickHouse
	store    *tilecache.Store
	project  string
	question tilecache.Question
	answer   *insightsv1.QueryResponse
}

func setupStack(t *testing.T) *stack {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	s := &stack{pg: testutil.SetupPostgres(t), ch: testutil.SetupClickHouse(t), project: xid.New().String()}
	rd := testutil.SetupRedis(t)
	s.store = tilecache.NewStore(rd.Client)
	t.Setenv("DATABASE_URL", s.pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", s.ch.URL)
	t.Setenv("REDIS_URL", rd.URL)

	w, orgID := dbwrite.New(s.pg.PgW), xid.New().String()
	_, err := w.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: orgID, DisplayName: "Org"})
	must(t, err)
	_, err = w.CreateProject(ctx, dbwrite.CreateProjectParams{ID: s.project, OrgID: orgID, DisplayName: "Project"})
	must(t, err)
	boards := dashboards.NewService(s.pg.PgRO, s.pg.PgW)
	last30, day := commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, insightsv1.Granularity_GRANULARITY_DAY
	board, err := boards.CreateDashboard(ctx, s.project, "Board", "", last30, day)
	must(t, err)
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event:       commonv1.EventFilter_builder{Kind: proto.String("view")}.Build(),
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
		}.Build()},
		Breakdowns: []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("plan")}.Build()}, // no rollup has it
	}.Build()
	_, err = boards.UpsertDashboard(ctx, s.project, board.ID, dashboards.UpsertDashboardInput{
		DisplayName: "Board", DefaultTimeRange: last30, DefaultGranularity: day,
		Tiles: []dashboards.UpsertTileInput{{Payload: dashboards.TilePayload{DisplayName: "Views", Content: dashboards.InsightTile{Spec: spec}}}},
	})
	must(t, err)

	now := time.Now()
	window := dashboards.ResolveDashboardTimeRangePreset(last30, nil, now, time.UTC)
	s.question, _ = tilecache.NewQuestion(s.project, dashboards.TileQuery(spec, window, day, ""), now)
	s.answer = insightsv1.QueryResponse_builder{
		Trends: &insightsv1.TrendsResult{}, ComputedAt: timestamppb.New(now.Add(-90 * time.Minute).Truncate(time.Millisecond)),
	}.Build()
	_, err = s.store.Put(ctx, s.question, "", s.answer, false, now)
	must(t, err)
	must(t, s.store.Add(ctx, s.question, now))
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// look returns the question's stored answer, and whether it is on the cron's list.
func (s *stack) look(t *testing.T) (*insightsv1.QueryResponse, bool) {
	t.Helper()
	st, err := s.store.Look(t.Context(), s.question, time.Time{})
	must(t, err)
	return st.Answer, st.Listed
}

func (s *stack) wantUntouched(t *testing.T) {
	t.Helper()
	if answer, listed := s.look(t); !proto.Equal(answer, s.answer) || !listed {
		t.Errorf("answer = %v, listed = %t; want the old one, still listed", answer, listed)
	}
}

// The query is quick here, so its tile goes back to being live.
func TestRunAsksADueQuestion(t *testing.T) {
	s := setupStack(t)
	must(t, Run(t.Context()))
	if answer, listed := s.look(t); answer != nil || listed {
		t.Errorf("answer = %v, listed = %t; want neither after a quick run", answer, listed)
	}
}

// The cron's queries get the same limit as the servers', whose answers it replaces.
func TestRunReadsTheMemorySetting(t *testing.T) {
	s := setupStack(t)
	t.Setenv("PUG_INSIGHTS_MAX_MEMORY_USAGE", "5000000000")
	must(t, Run(t.Context()))
	must(t, s.ch.Conn.Exec(t.Context(), "SYSTEM FLUSH LOGS"))
	var limits []string
	must(t, s.ch.Conn.QueryRow(t.Context(), `SELECT groupUniqArray(Settings['max_memory_usage']) FROM system.query_log
		WHERE type = 'QueryFinish' AND current_database = currentDatabase() AND position(query, ?) > 0
		AND position(query, 'query_log') = 0`, s.project).Scan(&limits))
	if len(limits) != 1 || limits[0] != "5000000000" {
		t.Errorf("the tile's queries ran with max_memory_usage %q, want 5000000000", limits)
	}
}

// A pass whose only query fails says so, and the old answer stays.
func TestRunFailsWhenEveryQueryDoes(t *testing.T) {
	s := setupStack(t)
	must(t, s.ch.Conn.Exec(t.Context(), "drop table events"))
	if err := Run(t.Context()); err == nil {
		t.Error("Run = nil, want an error")
	}
	s.wantUntouched(t)
	if err := Run(t.Context()); err != nil {
		t.Errorf("second Run = %v, want nil: the question is left to viewers for the day", err)
	}
}

// Contention is not failure, and the pass must not run beside the holder.
func TestRunExitsZeroWhileAnotherPassHoldsTheLock(t *testing.T) {
	s := setupStack(t)
	holder, err := s.pg.PgW.Begin(t.Context())
	must(t, err)
	defer func() { _ = holder.Rollback(t.Context()) }()
	if acquired, err := dbwrite.New(holder).TryCronLock(t.Context(), int64(cron.LockTiles)); err != nil || !acquired {
		t.Fatalf("TryCronLock = %t, %v", acquired, err)
	}
	if err := Run(t.Context()); err != nil {
		t.Errorf("Run = %v, want nil while another pass holds the lock", err)
	}
	s.wantUntouched(t)
}

// A dependency that won't come up fails the run, the CronJob's only signal.
func TestRunFailsWithoutAStore(t *testing.T) {
	for _, tc := range []struct{ name, env, value string }{
		{"no Postgres", "DATABASE_URL", "postgres://127.0.0.1:1/pug"},
		{"no ClickHouse", "CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/default"},
		{"no Redis", "REDIS_URL", "redis://127.0.0.1:1"},
		{"no REDIS_URL", "REDIS_URL", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := setupStack(t)
			t.Setenv(tc.env, tc.value)
			if err := Run(t.Context()); err == nil {
				t.Error("Run = nil, want an error")
			}
			s.wantUntouched(t)
		})
	}
}
