package endpoints

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/rs/xid"

	coreprojects "github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// store is a Service over databases with two projects of one org, and a person who enters proxies.
type store struct {
	*Service
	pg                       *pgxpool.Pool
	redis                    *redis.Client
	repo                     *coreprojects.Repo
	project, other, customer string
	key                      string // project's public key
}

func newStore(t *testing.T) *store {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres and Redis")
	}
	s := &store{
		pg: testutil.SetupPostgres(t).PgW, redis: testutil.SetupRedis(t).Client,
		project: xid.New().String(), other: xid.New().String(), customer: xid.New().String(), key: "pub_" + xid.New().String(),
	}
	s.repo = coreprojects.NewRepo(dbread.New(s.pg), s.redis)
	s.Service = s.server()
	org := xid.New().String()
	s.exec(t, "insert into orgs (id, display_name) values ($1, 'Acme')", org)
	s.exec(t, "insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Sam', 'sam@example.com', '', '')", s.customer)
	s.exec(t, "insert into projects (id, org_id, display_name) values ($1, $3, 'Shop'), ($2, $3, 'Blog')", s.project, s.other, org)
	s.exec(t, "insert into api_keys (id, project_id, kind, masked, token) values ($1, $2, 'public', 'pub_...', $3)", xid.New().String(), s.project, s.key)
	return s
}

// server is a Service as another of pug's servers has it, over the same databases.
func (s *store) server() *Service {
	return NewService(s.pg, s.redis, coreprojects.NewService(s.pg, s.pg, s.repo), Checker{})
}

func (s *store) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.pg.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (s *store) create(t *testing.T, project, address string) Endpoint {
	t.Helper()
	e, err := s.Create(t.Context(), project, s.customer, address)
	if err != nil {
		t.Fatalf("create %s: %v", address, err)
	}
	return e
}

func (s *store) list(t *testing.T, project string) []Endpoint {
	t.Helper()
	list, _, err := s.List(t.Context(), project)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return list
}

func addresses(list []Endpoint) []string {
	out := make([]string, len(list))
	for i, e := range list {
		out[i] = e.Address
	}
	return out
}

// row is the project as an SDK's call finds it, cached or not.
func (s *store) row(t *testing.T) *dbread.Project {
	t.Helper()
	p, err := s.repo.GetProjectByPublicApiKey(t.Context(), s.key)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	return &p
}

func (s *store) proxies(t *testing.T) []string {
	t.Helper()
	return s.row(t).Proxies
}

func TestCreateAndDelete(t *testing.T) {
	s := newStore(t)
	if got := s.proxies(t); len(got) != 0 {
		t.Fatalf("a new project has the proxies %v", got)
	}
	shop := s.create(t, s.project, "https://WWW.example.com/data/")
	if want := (Endpoint{ID: shop.ID, Address: "www.example.com/data", CreateTime: shop.CreateTime}); shop != want || shop.CreateTime.IsZero() {
		t.Errorf("created %+v, want %+v", shop, want)
	}
	// The row was cached a moment ago, and an SDK's call sees the change at once.
	if got, want := s.proxies(t), []string{"www.example.com/data"}; !slices.Equal(got, want) {
		t.Errorf("proxies = %v, want %v", got, want)
	}
	blog := s.create(t, s.project, "blog.example.com/p")
	s.create(t, s.other, "www.example.com/data") // another project's proxies are its own
	want := []string{"blog.example.com/p", "www.example.com/data"}
	if got := addresses(s.list(t, s.project)); !slices.Equal(got, want) {
		t.Errorf("list = %v, want %v", got, want)
	}
	if got := s.proxies(t); !slices.Equal(got, want) {
		t.Errorf("proxies = %v, want %v", got, want)
	}

	if err := s.Delete(t.Context(), s.other, shop.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete another project's: %v, want ErrNotFound", err)
	}
	for _, id := range []string{shop.ID, blog.ID} {
		if err := s.Delete(t.Context(), s.project, id); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	if got := s.proxies(t); len(got) != 0 {
		t.Errorf("after the last delete, proxies = %v", got)
	}
	if err := s.Delete(t.Context(), s.project, shop.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete again: %v, want ErrNotFound", err)
	}
	if got := addresses(s.list(t, s.other)); !slices.Equal(got, []string{"www.example.com/data"}) {
		t.Errorf("the other project has %v", got)
	}
}

func TestCreateRefuses(t *testing.T) {
	s := newStore(t)
	if _, err := s.Create(t.Context(), s.project, s.customer, "example.com"); !errors.Is(err, ErrAddress) {
		t.Errorf("without a path: %v, want ErrAddress", err)
	}
	for i := range MaxPerProject - 1 {
		s.create(t, s.project, fmt.Sprintf("example.com/%d", i))
	}
	// Several at once find room for one.
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = s.Create(t.Context(), s.project, s.customer, fmt.Sprintf("example.com/late-%d", i))
		})
	}
	wg.Wait()
	created := 0
	for _, err := range errs {
		if err == nil {
			created++
		} else if !errors.Is(err, ErrLimit) {
			t.Errorf("create: %v, want ErrLimit", err)
		}
	}
	list := addresses(s.list(t, s.project))
	if created != 1 || len(list) != MaxPerProject {
		t.Errorf("%d of 6 were created, and the project has %d; want 1 and %d", created, len(list), MaxPerProject)
	}
	if got := s.proxies(t); !slices.Equal(got, list) {
		t.Errorf("proxies = %v, want those of the list, %v", got, list)
	}
	// Sent twice, a create says that the first one worked, also when the project is full.
	if _, err := s.Create(t.Context(), s.project, s.customer, "https://example.com/7"); !errors.Is(err, ErrTaken) {
		t.Errorf("create again: %v, want ErrTaken", err)
	}
}

func TestEventsCame(t *testing.T) {
	s := newStore(t)
	s.create(t, s.project, "example.com/data")
	s.create(t, s.project, "shop.example.com/data")
	s.create(t, s.other, "example.com/data")
	event := func(project, address string) Endpoint {
		t.Helper()
		for _, e := range s.list(t, project) {
			if e.Address == address {
				return e
			}
		}
		t.Fatalf("no endpoint at %s", address)
		return Endpoint{}
	}

	gone, cancel := context.WithCancel(t.Context())
	cancel() // the page that sent it has closed
	s.EventsCame(gone, s.row(t), "example.com/data", "cloudflare/1")
	first := event(s.project, "example.com/data")
	if time.Since(first.EventTime).Abs() > time.Minute || first.Proxy != "cloudflare/1" || first.State(time.Now()) != Working {
		t.Fatalf("after an event: %+v", first)
	}
	if e := event(s.project, "shop.example.com/data"); !e.EventTime.IsZero() {
		t.Errorf("another proxy of the project has an event: %+v", e)
	}
	if e := event(s.other, "example.com/data"); !e.EventTime.IsZero() {
		t.Errorf("another project's proxy has an event: %+v", e)
	}

	s.EventsCame(t.Context(), s.row(t), "shop.example.com/data", "") // each proxy has a minute of its own
	if e := event(s.project, "shop.example.com/data"); e.EventTime.IsZero() || e.Proxy != "" {
		t.Errorf("another proxy's first event: %+v, want it noted", e)
	}

	// Within the minute nothing is written, by this server or by another one.
	for _, server := range []*Service{s.Service, s.server()} {
		server.EventsCame(t.Context(), s.row(t), "example.com/data", "cloudflare/2")
	}
	if e := event(s.project, "example.com/data"); e != first {
		t.Errorf("within a minute: %+v, want %+v", e, first)
	}
	// This server doesn't even ask the database: the project's row from the cache is the version that it noted.
	if s.noted.due(s.project+" example.com/data", s.row(t).UpdateTime.Time, time.Now()) {
		t.Error("within a minute, this server would write again")
	}
	s.exec(t, "update endpoints set event_time = now() - interval '61 seconds'")
	s.server().EventsCame(t.Context(), s.row(t), "example.com/data", "") // it doesn't say what it is
	if e := event(s.project, "example.com/data"); time.Since(e.EventTime) > 30*time.Second || e.Proxy != "cloudflare/1" {
		t.Errorf("a minute later: %+v, want a new time and the proxy as it was", e)
	}
}

// Whoever deletes a proxy and enters it again within the minute has a new one, whose first event counts on every server.
func TestEventsCameAfterEnteringAgain(t *testing.T) {
	s := newStore(t)
	const address = "example.com/data"
	first := s.create(t, s.project, address)
	s.EventsCame(t.Context(), s.row(t), address, "cloudflare/1")
	if e := s.list(t, s.project)[0]; e.EventTime.IsZero() {
		t.Fatalf("after an event: %+v", e)
	}
	another := s.server()
	if err := another.Delete(t.Context(), s.project, first.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := another.Create(t.Context(), s.project, s.customer, address); err != nil {
		t.Fatalf("create: %v", err)
	}
	s.EventsCame(t.Context(), s.row(t), address, "cloudflare/1")
	if e := s.list(t, s.project)[0]; e.ID == first.ID || e.EventTime.IsZero() || e.State(time.Now()) != Working {
		t.Errorf("entered again, after an event: %+v, want it noted", e)
	}
}

func TestUnlistedCame(t *testing.T) {
	s := newStore(t)
	unlisted := func(project string) bool {
		t.Helper()
		_, unlisted, err := s.List(t.Context(), project)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		return unlisted
	}
	if unlisted(s.project) {
		t.Error("a new project gets events through a proxy")
	}
	s.UnlistedCame(t.Context(), s.project)
	if !unlisted(s.project) || unlisted(s.other) {
		t.Error("want it said of the project alone")
	}
	if ttl := s.redis.TTL(t.Context(), unlistedKey+s.project).Val(); ttl <= 23*time.Hour || ttl > 24*time.Hour {
		t.Errorf("it is kept for %s, want a day", ttl)
	}
	s.create(t, s.project, "example.com/data")
	if unlisted(s.project) {
		t.Error("the project has a proxy now")
	}
}

func TestThrottle(t *testing.T) {
	var th throttle
	now := time.Now()
	old, changed := now.Add(-time.Hour), now.Add(-time.Second)
	for _, tc := range []struct {
		key     string
		version time.Time
		after   time.Duration
		want    bool
	}{
		{"a", old, 0, true}, {"a", old, 59 * time.Second, false}, {"b", old, 59 * time.Second, true},
		{"a", old, time.Minute, true}, {"a", old, 119 * time.Second, false},
		{"a", changed, 119 * time.Second, true}, {"a", changed, 178 * time.Second, false}, {"b", old, 118 * time.Second, false},
	} {
		if got := th.due(tc.key, tc.version, now.Add(tc.after)); got != tc.want {
			t.Errorf("%s of %s after %s: due = %t, want %t", tc.key, tc.version, tc.after, got, tc.want)
		}
	}
	if len(th.last) != 2 {
		t.Errorf("it holds %d marks, want one for each key", len(th.last))
	}
}
