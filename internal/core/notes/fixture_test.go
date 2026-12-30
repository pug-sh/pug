package notes

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// passNow is when a test's pass runs.
var passNow = time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC)

type fixture struct {
	pg    *pgxpool.Pool
	ch    *testutil.TestClickHouse
	notes *coreannotations.Service
	svc   *Service
	org   string
	build string // the rollup's, by its id
}

// newFixture seeds an org with no project, and a Service with every switch
// off.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres and ClickHouse")
	}
	pg := testutil.SetupPostgres(t).PgW
	ch := testutil.SetupClickHouse(t)
	org := xid.New().String()
	if _, err := pg.Exec(t.Context(), "insert into orgs (id, display_name) values ($1, 'org')", org); err != nil {
		t.Fatal(err)
	}
	f := &fixture{pg: pg, ch: ch, notes: coreannotations.NewService(pg), org: org}
	query, args, err := rollup30m.BuildIDQuery().Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.Conn.QueryRow(t.Context(), query, args...).Scan(&f.build); err != nil {
		t.Fatal(err)
	}
	f.svc = f.service(Config{})
	return f
}

// service is a Service with cfg. It has the rollup's build, which Pass sets, for
// the tests that judge or write a note without a pass.
func (f *fixture) service(cfg Config) *Service {
	s := NewService(f.ch.Conn, f.pg, f.notes, cfg)
	s.build = f.build
	return s
}

// project seeds a live project that reports in zone, created Jan 1, 2025, long
// before the passes, and returns its id. It is deleted when t ends, so that no
// pass of the test's next case, which can be on the same databases, judges it.
func (f *fixture) project(t *testing.T, zone string) string {
	t.Helper()
	id := xid.New().String()
	if _, err := f.pg.Exec(t.Context(),
		"insert into projects (id, org_id, display_name, reporting_timezone, create_time) values ($1, $2, $3, $4, '2025-01-01Z')",
		id, f.org, "project "+id, zone); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.pg.Exec(context.WithoutCancel(t.Context()), "update projects set deletion_time = now() where id = $1", id); err != nil {
			t.Error(err)
		}
	})
	return id
}

// passOf runs a pass of svc's source of that name alone, switched on or off, and
// returns what it did. The others would make their reads as well, which only costs
// the test time. How the sources get along is what the tests that call Pass
// themselves are for.
func passOf(t *testing.T, svc *Service, name string, now time.Time) Result {
	t.Helper()
	all := svc.sources
	defer func() { svc.sources = all }()
	svc.sources = slices.DeleteFunc(slices.Clone(all), func(src source) bool { return src.name != name })
	if len(svc.sources) != 1 {
		t.Fatalf("%d sources named %q, want 1", len(svc.sources), name)
	}
	res, err := svc.Pass(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	return res[name]
}

// sourceWrite is a traffic source note on project over the hour before
// passNow.
func sourceWrite(project string) coreannotations.PugNoteWrite {
	return coreannotations.PugNoteWrite{
		ProjectID:  project,
		Origin:     annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE,
		GroupKey:   "referrer:news.example.com",
		EndedAfter: passNow.Add(-24 * time.Hour),
		Span:       coreannotations.Span{Start: passNow.Add(-time.Hour), End: passNow},
		Text:       "Visitors from news.example.com",
		Details: annotationsv1.TrafficSourceDetails_builder{
			ReferrerDomain: proto.String("news.example.com"),
			VisitorCount:   proto.Int64(120),
		}.Build(),
		Emoji:    string(rune(0x1F4E3)),
		Category: commonannotationsv1.Category_CATEGORY_TRAFFIC,
	}
}

// countNotes counts the project's notes of every origin.
func (f *fixture) countNotes(t *testing.T, project string) int {
	t.Helper()
	var n int
	if err := f.pg.QueryRow(t.Context(), "select count(*) from annotations where project_id = $1", project).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// burst gives project n visitors evenly over [from, from+over), each new to it,
// and the note the burst pass writes for them, whose id it returns.
func (f *fixture) burst(t *testing.T, project string, n int, from time.Time, over time.Duration) string {
	t.Helper()
	events := visits(project, "burst"+from.Format(time.RFC3339), n, from, over, "")
	f.insert(t, events...)
	return f.burstNote(t, project, n, from, events[n-1].OccurTime)
}

// burstNote writes a burst note of n visitors over [start, end] in project, and
// returns its id.
func (f *fixture) burstNote(t *testing.T, project string, n int, start, end time.Time) string {
	t.Helper()
	d := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(int64(n))}.Build()
	id, _, err := f.notes.CreateBurstNote(t.Context(), project, "setup"+start.Format(time.RFC3339), "a burst",
		coreannotations.Span{Start: start, End: end}, start, coreannotations.Live{EndedAfter: start}, d)
	if err != nil {
		t.Fatalf("CreateBurstNote: %v", err)
	}
	return id
}
