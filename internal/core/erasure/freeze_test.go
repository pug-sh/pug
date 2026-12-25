package erasure

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

type fixture struct {
	pg        *testutil.TestPostgres
	ch        *testutil.TestClickHouse
	answers   *storedAnswers
	svc       *Service
	orgID     string
	projectID string
}

// storedAnswers stands in for Redis.
type storedAnswers struct {
	erase func(projectID string) error // nil erases
}

func (a *storedAnswers) Erase(_ context.Context, projectID string) error {
	if a.erase == nil {
		return nil
	}
	return a.erase(projectID)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureOn(t, testutil.SetupClickHouse)
}

// newFixtureOn is newFixture on the ClickHouse server setup gives.
func newFixtureOn(t *testing.T, setup func(*testing.T) *testutil.TestClickHouse) *fixture {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	pg := testutil.SetupPostgres(t)
	ch := setup(t)
	answers := &storedAnswers{}
	f := &fixture{pg: pg, ch: ch, answers: answers, svc: NewService(pg.PgW, ch.Conn, answers), orgID: xid.New().String()}
	if _, err := dbwrite.New(pg.PgW).CreateOrg(t.Context(), dbwrite.CreateOrgParams{ID: f.orgID, DisplayName: "Org"}); err != nil {
		t.Fatalf("CreateOrg: %v", err)
	}
	f.projectID = f.project(t)
	return f
}

func (f *fixture) project(t *testing.T) string {
	t.Helper()
	id := xid.New().String()
	f.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, $3)", id, f.orgID, "Project "+id)
	return id
}

func (f *fixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pg.PgW.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// profile creates a Postgres profile with a device, and returns its id.
func (f *fixture) profile(t *testing.T, externalID string) string {
	t.Helper()
	id := xid.New().String()
	f.exec(t, "insert into profiles (id, project_id, external_id) values ($1, $2, $3)", id, f.projectID, externalID)
	f.exec(t, "insert into profile_devices (id, platform, profile_id, project_id, token) values ($1, 'web', $2, $3, 'push')",
		uuid.NewString(), id, f.projectID)
	return id
}

// alias records aliasID as one of the profile's in ClickHouse.
func (f *fixture) alias(t *testing.T, profileID, aliasID string) {
	t.Helper()
	f.aliasIn(t, f.projectID, profileID, aliasID)
}

// aliasIn records aliasID as one of the profile's in projectID.
func (f *fixture) aliasIn(t *testing.T, projectID, profileID, aliasID string) {
	t.Helper()
	if err := f.ch.Conn.Exec(t.Context(),
		"INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, '', ?)",
		aliasID, profileID, projectID); err != nil {
		t.Fatalf("insert alias: %v", err)
	}
}

// events gives distinctID n events in ClickHouse.
func (f *fixture) events(t *testing.T, distinctID string, n int) {
	t.Helper()
	f.eventsIn(t, f.projectID, distinctID, n)
}

// eventsIn gives distinctID n events in projectID.
func (f *fixture) eventsIn(t *testing.T, projectID, distinctID string, n int) {
	t.Helper()
	evs := make([]testutil.Event, n)
	for i := range evs {
		evs[i] = testutil.Event{EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID,
			Kind: "page_view", SessionID: uuid.NewString(), OccurTime: time.Now().Add(-time.Hour)}
	}
	testutil.InsertEvents(t.Context(), t, f.ch.Conn, evs...)
}

// request creates a pending erase request, as the request RPCs do.
func (f *fixture) request(t *testing.T, profileID, externalID pgtype.Text) string {
	t.Helper()
	return f.requestIn(t, f.projectID, profileID, externalID)
}

// requestIn creates a pending erase request in projectID.
func (f *fixture) requestIn(t *testing.T, projectID string, profileID, externalID pgtype.Text) string {
	t.Helper()
	id := xid.New().String()
	if _, err := dbwrite.New(f.pg.PgW).CreateComplianceRequest(t.Context(), dbwrite.CreateComplianceRequestParams{
		ID: id, ProjectID: projectID, Kind: "erase", ProfileID: profileID, ExternalID: externalID,
	}); err != nil {
		t.Fatalf("CreateComplianceRequest: %v", err)
	}
	return id
}

// text is s as a nullable column value, null when s is empty.
func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

type requestRow struct {
	status      string
	error       string
	distinctIDs []string
	events      int64
}

func (f *fixture) row(t *testing.T, id string) requestRow {
	t.Helper()
	var r requestRow
	var errText pgtype.Text
	if err := f.pg.PgW.QueryRow(t.Context(),
		"select status, error, distinct_ids, events_affected from compliance_requests where id = $1", id,
	).Scan(&r.status, &errText, &r.distinctIDs, &r.events); err != nil {
		t.Fatalf("read request %s: %v", id, err)
	}
	r.error = errText.String
	return r
}

// count is how many of table's rows column holds value in.
func (f *fixture) count(t *testing.T, table, column, value string) int {
	t.Helper()
	var n int
	if err := f.pg.PgW.QueryRow(t.Context(), "select count(*) from "+table+" where "+column+" = $1", value).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func (f *fixture) freeze(t *testing.T) {
	t.Helper()
	if err := f.svc.freeze(t.Context()); err != nil {
		t.Fatalf("freeze: %v", err)
	}
}

func TestFreezeMovesPendingToProcessing(t *testing.T) {
	f := newFixture(t)
	profileID := f.profile(t, "user-1")
	f.alias(t, profileID, "anon-1")
	f.events(t, "user-1", 2)
	f.events(t, profileID, 1)
	f.events(t, "anon-1", 3)
	f.events(t, "someone-else", 4)
	id := f.request(t, text(profileID), text("user-1"))

	f.freeze(t)

	r := f.row(t, id)
	if r.status != "processing" {
		t.Errorf("status %q, want processing", r.status)
	}
	if want := []string{"user-1", profileID, "anon-1"}; !slices.Equal(r.distinctIDs, want) {
		t.Errorf("distinct ids %q, want %q", r.distinctIDs, want)
	}
	if r.events != 6 {
		t.Errorf("events affected %d, want 6", r.events)
	}
	if n := f.count(t, "profiles", "id", profileID); n != 0 {
		t.Errorf("%d profile rows left, want none", n)
	}
	if n := f.count(t, "profile_devices", "profile_id", profileID); n != 0 {
		t.Errorf("%d device rows left, want none", n)
	}
}

// note writes a person's note in projectID whose chart query filters on
// value, and returns its id.
func (f *fixture) note(t *testing.T, projectID, value string) string {
	t.Helper()
	id := xid.New().String()
	f.exec(t, insertNote, id, projectID, "Note on "+value, chartQueryNaming(value))
	return id
}

// insertNote adds a person's note at now with a chart query: $1 id, $2 project, $3 text, $4 chart query.
const insertNote = "insert into annotations (id, project_id, start_time, text, origin, chart_query) values ($1, $2, now(), $3, 'ORIGIN_PERSON', $4::jsonb)"

// chartQueryNaming is a chart query filtered on value as a distinct id.
func chartQueryNaming(value string) string {
	return `{"insightType":"INSIGHT_TYPE_TRENDS","filterGroups":[{"filters":[{"property":"$distinct_id",` +
		`"operator":"FILTER_OPERATOR_EQUALS","values":["` + value + `"]}]}]}`
}

// hasChartQuery reports whether the note keeps its chart query.
func (f *fixture) hasChartQuery(t *testing.T, id string) bool {
	t.Helper()
	var has bool
	if err := f.pg.PgW.QueryRow(t.Context(), "select chart_query is not null from annotations where id = $1", id).Scan(&has); err != nil {
		t.Fatalf("read note %s: %v", id, err)
	}
	return has
}

// A chart note's query can filter on a person's identifier. The freeze clears
// the chart query of the project's notes holding one of the request's
// identifiers as a whole value, and keeps the notes themselves.
func TestFreezeClearsChartQueriesNamingThePerson(t *testing.T) {
	f := newFixture(t)
	profileID := f.profile(t, "user-1")
	f.alias(t, profileID, "anon-1")
	other := f.project(t)
	byExternal := f.note(t, f.projectID, "user-1")
	byAlias := f.note(t, f.projectID, "anon-1")
	byProfile := f.note(t, f.projectID, profileID)
	someoneElse := f.note(t, f.projectID, "user-10")
	inOtherProject := f.note(t, other, "user-1")
	f.request(t, text(profileID), text("user-1"))

	f.freeze(t)

	for _, c := range []struct {
		name string
		id   string
		want bool
	}{
		{"a note filtering on the external id", byExternal, false},
		{"a note filtering on an alias", byAlias, false},
		{"a note filtering on the profile id", byProfile, false},
		{"a note filtering on an id the first is a prefix of", someoneElse, true},
		{"a note in another project", inOtherProject, true},
	} {
		if got := f.hasChartQuery(t, c.id); got != c.want {
			t.Errorf("%s keeps its chart query: %v, want %v", c.name, got, c.want)
		}
		if n := f.count(t, "annotations", "id", c.id); n != 1 {
			t.Errorf("%s: %d rows, want the note kept", c.name, n)
		}
	}
}

func TestFreezeDedupsIdentifiers(t *testing.T) {
	f := newFixture(t)
	profileID := f.profile(t, "user-1")
	f.alias(t, profileID, "user-1")
	id := f.request(t, text(profileID), text("user-1"))

	f.freeze(t)

	if r, want := f.row(t, id), []string{"user-1", profileID}; !slices.Equal(r.distinctIDs, want) {
		t.Errorf("distinct ids %q, want %q", r.distinctIDs, want)
	}
}

// A reopened request keeps what it froze, though its aliases are gone by now.
func TestFreezeKeepsFrozenIdentifiers(t *testing.T) {
	f := newFixture(t)
	profileID := f.profile(t, "user-1")
	id := f.request(t, text(profileID), text("user-1"))
	f.exec(t, "update compliance_requests set distinct_ids = '{user-1,anon-1}', events_affected = 7 where id = $1", id)

	f.freeze(t)

	r := f.row(t, id)
	if r.status != "processing" {
		t.Errorf("status %q, want processing", r.status)
	}
	if want := []string{"user-1", "anon-1"}; !slices.Equal(r.distinctIDs, want) {
		t.Errorf("distinct ids %q, want %q", r.distinctIDs, want)
	}
	if r.events != 7 {
		t.Errorf("events affected %d, want 7", r.events)
	}
	if n := f.count(t, "profiles", "id", profileID); n != 0 {
		t.Errorf("%d profile rows left, want none", n)
	}
}

func TestFreezeFailsARequestWithNoIdentifiers(t *testing.T) {
	f := newFixture(t)
	id := f.request(t, pgtype.Text{Valid: true}, pgtype.Text{})

	f.freeze(t)

	r := f.row(t, id)
	if r.status != "failed" || r.error != "erasure request resolved no identifiers" {
		t.Errorf("status %q, error %q; want failed, erasure request resolved no identifiers", r.status, r.error)
	}
}

// An identifier no statement can hold fails its own request, and holds back no other.
func TestFreezeFailsAnIdentifierTooLong(t *testing.T) {
	f := newFixture(t)
	long := f.profile(t, "user-1")
	f.alias(t, long, strings.Repeat("a", 140<<10))
	tooLong := f.request(t, text(long), text("user-1"))
	other := f.request(t, text(f.profile(t, "user-2")), text("user-2"))

	f.freeze(t)

	if r := f.row(t, tooLong); r.status != "failed" || r.error != "an identifier is too long for one delete statement" {
		t.Errorf("status %q, error %q; want failed, an identifier is too long for one delete statement", r.status, r.error)
	}
	if n := f.count(t, "profiles", "id", long); n != 1 {
		t.Errorf("%d profile rows for the failed request, want its 1 kept", n)
	}
	if r := f.row(t, other); r.status != "processing" {
		t.Errorf("the other request's status %q, want processing", r.status)
	}
}

// A count is shorter than a delete, so it can hold an identifier no delete statement can. That
// identifier fails its request at the freeze, before its profile goes: no batch could ever queue
// its deletes.
func TestFreezeFailsAnIdentifierOnlyACountCanHold(t *testing.T) {
	f := newFixture(t)
	long := f.profile(t, "user-1")
	f.alias(t, long, strings.Repeat("g", gapLength(t, f.projectID, f.svc.lim)))
	tooLong := f.request(t, text(long), text("user-1"))

	f.freeze(t)

	if r := f.row(t, tooLong); r.status != "failed" || r.error != "an identifier is too long for one delete statement" {
		t.Errorf("status %q, error %q; want failed, an identifier is too long for one delete statement", r.status, r.error)
	}
	if n := f.count(t, "profiles", "id", long); n != 1 {
		t.Errorf("%d profile rows for the failed request, want its 1 kept", n)
	}
}

// gapLength is the length of an identifier in projectID that a count of its events can hold but a
// delete statement on some table can't, found by rendering both.
func gapLength(t *testing.T, projectID string, lim limits) int {
	t.Helper()
	deletesFit := func(l int) bool {
		ps := []pair{{projectID, strings.Repeat("g", l)}}
		for _, tb := range tables {
			if tb.byProfile {
				continue // profile_aliases holds the profile id only
			}
			q, args := deleteStatement(tb, strings.Repeat("x", batchIDLen), 0, ps)
			if renderedLen(q, args) > lim.bytes {
				return false
			}
		}
		return true
	}
	lo, hi := 1, lim.bytes // every delete holds lo; some delete can't hold hi
	for hi-lo > 1 {
		if mid := (lo + hi) / 2; deletesFit(mid) {
			lo = mid
		} else {
			hi = mid
		}
	}
	if q, args := built(t, countQuery([]pair{{projectID, strings.Repeat("g", hi)}})); renderedLen(q, args) > lim.bytes {
		t.Fatalf("a count can't hold an identifier of %d bytes either; there is no gap to test", hi)
	}
	return hi
}

// A request can name a derived person, whose profile id is one of its identifiers, of any length.
func TestFreezeFailsAProfileIDTooLong(t *testing.T) {
	f := newFixture(t)
	tooLong := f.request(t, text(strings.Repeat("p", 140<<10)), pgtype.Text{})
	other := f.request(t, pgtype.Text{}, text("user-2"))

	f.freeze(t)

	if r := f.row(t, tooLong); r.status != "failed" || r.error != "an identifier is too long for one delete statement" {
		t.Errorf("status %q, error %q; want failed, an identifier is too long for one delete statement", r.status, r.error)
	}
	if r := f.row(t, other); r.status != "processing" {
		t.Errorf("the other request's status %q, want processing", r.status)
	}
}

func TestFreezeTakesTheOldestFirst(t *testing.T) {
	f := newFixture(t)
	f.svc.freezeLimit = 2
	a := f.request(t, pgtype.Text{}, text("user-a"))
	b := f.request(t, pgtype.Text{}, text("user-b"))
	c := f.request(t, pgtype.Text{}, text("user-c"))
	for id, at := range map[string]time.Time{c: time.Now().Add(-3 * time.Hour), a: time.Now().Add(-2 * time.Hour), b: time.Now().Add(-time.Hour)} {
		f.exec(t, "update compliance_requests set requested_at = $1 where id = $2", at, id)
	}

	f.freeze(t)

	for id, want := range map[string]string{c: "processing", a: "processing", b: "pending"} {
		if got := f.row(t, id).status; got != want {
			t.Errorf("request %s: status %q, want %q", id, got, want)
		}
	}
}

// A request deleted after the pass listed it, as a project's deletion does, deletes nothing.
func TestFreezeSkipsAVanishedRequest(t *testing.T) {
	f := newFixture(t)
	profileID := f.profile(t, "user-1")
	id := f.request(t, text(profileID), text("user-1"))
	reqs, err := f.svc.pending(t.Context())
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(reqs) != 1 {
		t.Fatalf("listed %d requests, want 1", len(reqs))
	}
	f.exec(t, "delete from compliance_requests where id = $1", id)

	if err := f.svc.freezeRequest(t.Context(), reqs[0]); err != nil {
		t.Errorf("freezeRequest: %v", err)
	}
	if n := f.count(t, "profiles", "id", profileID); n != 1 {
		t.Errorf("%d profile rows, want 1", n)
	}
	if n := f.count(t, "profile_devices", "profile_id", profileID); n != 1 {
		t.Errorf("%d device rows, want 1", n)
	}
}

// A request another writer finishes after the pass lists it, as the old worker can during the
// cutover, keeps the status that writer gave it.
func TestFreezeLeavesARequestFinishedElsewhere(t *testing.T) {
	f := newFixture(t)
	id := f.request(t, text(strings.Repeat("p", 140<<10)), pgtype.Text{})
	reqs, err := f.svc.pending(t.Context())
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(reqs) != 1 {
		t.Fatalf("listed %d requests, want 1", len(reqs))
	}
	if reqs[0].failure == nil {
		t.Fatal("the request can be erased; want one that can't")
	}
	f.exec(t, "update compliance_requests set status = 'completed', completed_at = now() where id = $1", id)

	if err := f.svc.freezeRequest(t.Context(), reqs[0]); err != nil {
		t.Errorf("freezeRequest: %v", err)
	}
	if r := f.row(t, id); r.status != "completed" || r.error != "" {
		t.Errorf("status %q, error %q; want completed, with no error", r.status, r.error)
	}
}

func TestPassFreezesPendingRequests(t *testing.T) {
	f := newFixture(t)
	id := f.request(t, pgtype.Text{}, text("user-1"))

	if err := f.svc.Pass(t.Context(), time.Now()); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	if r := f.row(t, id); r.status != "processing" {
		t.Errorf("status %q, want processing", r.status)
	}
}
