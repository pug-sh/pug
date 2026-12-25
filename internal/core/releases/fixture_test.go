package releases

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

const day = 24 * time.Hour

// passNow is when a test's first pass runs.
var passNow = time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC)

type fixture struct {
	pg  *pgxpool.Pool
	ch  *testutil.TestClickHouse
	web *web
	svc *Service
	org string
}

// newFixture seeds an org with no project, and a Service for which no site answers.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres and ClickHouse")
	}
	f := &fixture{pg: testutil.SetupPostgres(t).PgW, ch: testutil.SetupClickHouse(t), org: xid.New().String()}
	if _, err := f.pg.Exec(t.Context(), "insert into orgs (id, display_name) values ($1, 'org')", f.org); err != nil {
		t.Fatal(err)
	}
	f.svc = NewService(f.ch.Conn, f.pg)
	f.web, f.svc.web = newWeb(t, map[string]reply{})
	return f
}

// project seeds a live project and returns its id and its public key.
func (f *fixture) project(t *testing.T) (id, key string) {
	t.Helper()
	id = f.keylessProject(t)
	return id, f.key(t, id)
}

// key gives a project one more public key.
func (f *fixture) key(t *testing.T, project string) string {
	t.Helper()
	key := "pub_" + xid.New().String()
	if _, err := f.pg.Exec(t.Context(),
		"insert into api_keys (id, project_id, kind, masked, token) values ($1, $2, 'public', 'pub_...', $3)", xid.New().String(), project, key); err != nil {
		t.Fatal(err)
	}
	return key
}

func (f *fixture) deleteKeys(t *testing.T, keys ...string) {
	t.Helper()
	if _, err := f.pg.Exec(t.Context(), "delete from api_keys where token = any($1)", keys); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) keylessProject(t *testing.T) string {
	t.Helper()
	id := xid.New().String()
	if _, err := f.pg.Exec(t.Context(), "insert into projects (id, org_id, display_name) values ($1, $2, $3)", id, f.org, "project "+id); err != nil {
		t.Fatal(err)
	}
	return id
}

// visitors gives project n visitors at at, each of whom views a page on host.
func (f *fixture) visitors(t *testing.T, project, host string, n int, at time.Time, auto ...string) {
	t.Helper()
	events := make([]testutil.Event, n)
	for i := range events {
		events[i] = testutil.Event{
			EventID: uuid.NewString(), ProjectID: project, DistinctID: fmt.Sprintf("%s-%d", host, i), Kind: "page_view", SessionID: uuid.NewString(),
			Auto:      map[string]string{autoprop.PropPlatform: "web", attribution.PropHostname: host},
			OccurTime: at,
		}
		for kv := 0; kv < len(auto); kv += 2 {
			events[i].Auto[auto[kv]] = auto[kv+1]
		}
	}
	f.insert(t, events...)
}

func (f *fixture) insert(t *testing.T, events ...testutil.Event) {
	t.Helper()
	testutil.InsertEvents(t.Context(), t, f.ch.Conn, events...)
}

// pass runs a websites pass at now, which must not fail, and returns what it asked for.
func (f *fixture) pass(t *testing.T, now time.Time) []string {
	t.Helper()
	f.web.asked = nil
	if _, err := f.svc.websites(t.Context(), now); err != nil {
		t.Fatalf("the pass at %s: %v", now, err)
	}
	return f.web.asked
}

// count is how many rows a table has.
func (f *fixture) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := f.pg.QueryRow(t.Context(), "select count(*) from "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
