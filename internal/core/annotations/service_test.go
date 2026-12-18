package annotations

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

type fixture struct {
	pg      *pgxpool.Pool
	svc     *Service
	project string
	other   string
	author  string
}

// newFixture seeds an org with two projects and one customer, Ada.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t).PgW
	f := &fixture{
		pg:      pg,
		svc:     NewService(pg),
		project: xid.New().String(),
		other:   xid.New().String(),
		author:  xid.New().String(),
	}
	org := xid.New().String()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Ada', 'ada@example.com', '', '')", []any{f.author}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{f.project, org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'other')", []any{f.other, org}},
	} {
		if _, err := pg.Exec(t.Context(), s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}
	return f
}

// note creates a person's note by Ada and returns its id.
func (f *fixture) note(t *testing.T, project, text string, at time.Time) string {
	t.Helper()
	a, err := f.svc.Create(t.Context(), project, f.author, text, at)
	if err != nil {
		t.Fatalf("Create %q: %v", text, err)
	}
	return a.GetId()
}

// burst creates a burst note whose setup key is its text, and returns its id.
func (f *fixture) burst(t *testing.T, project, text string, span Span) string {
	t.Helper()
	d := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(60)}.Build()
	id, _, err := f.svc.CreateBurstNote(t.Context(), project, text, text, span, span.Start, Live{}, d)
	if err != nil {
		t.Fatalf("CreateBurstNote %q: %v", text, err)
	}
	return id
}

func ids(notes []*annotationsv1.Annotation) []string {
	out := make([]string, len(notes))
	for i, n := range notes {
		out[i] = n.GetId()
	}
	return out
}

func TestListWindowEdges(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 5, 12, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(24 * time.Hour)
	atStart := f.note(t, f.project, "at start", t0)
	f.note(t, f.project, "before", t0.Add(-time.Second))
	f.note(t, f.project, "at end", t1) // the window is half-open
	straddles := f.burst(t, f.project, "straddles", Span{Start: t0.Add(-time.Hour), End: t0})
	// The longest span a note can have, starting the furthest back List looks.
	dayLong := f.burst(t, f.project, "a day long", Span{Start: t0.Add(-24 * time.Hour), End: t0})
	f.burst(t, f.project, "ends before", Span{Start: t0.Add(-2 * time.Hour), End: t0.Add(-time.Microsecond)})
	dismissed := f.burst(t, f.project, "dismissed", Span{Start: t0.Add(time.Hour), End: t0.Add(2 * time.Hour)})
	if err := f.svc.Delete(t.Context(), f.project, dismissed); err != nil {
		t.Fatal(err)
	}
	f.note(t, f.other, "other project", t0.Add(time.Hour))

	got, next, err := f.svc.List(t.Context(), f.project, t0, t1, 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if next != "" {
		t.Errorf("next page token = %q, want none", next)
	}
	if want := []string{dayLong, straddles, atStart}; !slices.Equal(ids(got), want) {
		t.Errorf("List ids = %v, want %v (a day long, straddles, at start)", ids(got), want)
	}
}

func TestListPages(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	// Notes 1 and 2 share a start time and land on either side of the first
	// page boundary, so the token must carry the id as well as the time.
	var created []string
	for i, at := range []time.Time{t0, t0.Add(time.Hour), t0.Add(time.Hour), t0.Add(2 * time.Hour), t0.Add(3 * time.Hour)} {
		created = append(created, f.note(t, f.project, fmt.Sprintf("note %d", i), at))
	}
	start, end := t0.Add(-time.Hour), t0.Add(24*time.Hour)

	all, next, err := f.svc.List(ctx, f.project, start, end, 100, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if next != "" {
		t.Errorf("one page of 100: next page token = %q, want none", next)
	}
	// xid ids grow in creation order, so creation order is start-then-id order.
	if !slices.Equal(ids(all), created) {
		t.Errorf("one page of 100: ids = %v, want %v", ids(all), created)
	}

	var paged []string
	var sizes []int
	token := ""
	for range 5 {
		page, next, err := f.svc.List(ctx, f.project, start, end, 2, token)
		if err != nil {
			t.Fatalf("List page %d: %v", len(sizes)+1, err)
		}
		sizes = append(sizes, len(page))
		paged = append(paged, ids(page)...)
		if next == "" {
			break
		}
		token = next
	}
	if !slices.Equal(sizes, []int{2, 2, 1}) {
		t.Errorf("page sizes = %v, want [2 2 1]", sizes)
	}
	if !slices.Equal(paged, created) {
		t.Errorf("paged ids = %v, want %v", paged, created)
	}
}

func TestCreateReturnsTheAuthor(t *testing.T) {
	f := newFixture(t)
	at := time.Date(2026, 5, 12, 9, 30, 0, 0, time.UTC)
	a, err := f.svc.Create(t.Context(), f.project, f.author, "Launch", at)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if a.GetId() == "" {
		t.Error("id is empty")
	}
	if a.GetOrigin() != annotationsv1.Origin_ORIGIN_PERSON {
		t.Errorf("origin = %v, want ORIGIN_PERSON", a.GetOrigin())
	}
	if a.GetAuthorDisplayName() != "Ada" {
		t.Errorf("author display name = %q, want Ada", a.GetAuthorDisplayName())
	}
	if a.GetText() != "Launch" {
		t.Errorf("text = %q, want Launch", a.GetText())
	}
	if !a.GetStartTime().AsTime().Equal(at) {
		t.Errorf("start time = %v, want %v", a.GetStartTime().AsTime(), at)
	}
	if a.HasEndTime() {
		t.Errorf("end time = %v, want none on a point", a.GetEndTime().AsTime())
	}
	if a.HasBurst() {
		t.Error("a person's note has burst details")
	}
	if !a.HasCreateTime() || !a.HasUpdateTime() {
		t.Errorf("create time set %v, update time set %v; want both", a.HasCreateTime(), a.HasUpdateTime())
	}
}

func TestUpdate(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	id := f.note(t, f.project, "Draft", t0)

	later := t0.Add(time.Hour)
	a, err := f.svc.Update(ctx, f.project, id, "Final", later)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if a.GetText() != "Final" || !a.GetStartTime().AsTime().Equal(later) {
		t.Errorf("updated note = %q at %v, want Final at %v", a.GetText(), a.GetStartTime().AsTime(), later)
	}
	if a.GetUpdateTime().AsTime().Before(a.GetCreateTime().AsTime()) {
		t.Errorf("update time %v is before create time %v", a.GetUpdateTime().AsTime(), a.GetCreateTime().AsTime())
	}

	if _, err := f.svc.Update(ctx, f.other, id, "Hijacked", t0); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update through another project = %v, want ErrNotFound", err)
	}
	got, _, err := f.svc.List(ctx, f.project, t0, t0.Add(24*time.Hour), 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 || got[0].GetText() != "Final" {
		t.Errorf("after another project's update, notes = %v, want the one note still Final", got)
	}

	if _, err := f.svc.Update(ctx, f.project, xid.New().String(), "Ghost", t0); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update of an unknown id = %v, want ErrNotFound", err)
	}
	burst := f.burst(t, f.project, "k", Span{Start: t0, End: t0.Add(time.Minute)})
	if _, err := f.svc.Update(ctx, f.project, burst, "Edited", t0); !errors.Is(err, ErrNotEditable) {
		t.Errorf("Update of a burst note = %v, want ErrNotEditable", err)
	}
	if err := f.svc.Delete(ctx, f.project, burst); err != nil {
		t.Fatalf("Delete of the burst note: %v", err)
	}
	if _, err := f.svc.Update(ctx, f.project, burst, "Edited", t0); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update of a dismissed burst note = %v, want ErrNotFound, as a second Delete gets", err)
	}
}

func TestDelete(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	person := f.note(t, f.project, "Person", t0)
	burst := f.burst(t, f.project, "k", Span{Start: t0, End: t0.Add(time.Minute)})

	if err := f.svc.Delete(ctx, f.other, person); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete through another project = %v, want ErrNotFound", err)
	}
	if err := f.svc.Delete(ctx, f.project, person); err != nil {
		t.Fatalf("Delete of a person's note: %v", err)
	}
	var rows int
	if err := f.pg.QueryRow(ctx, "select count(*) from annotations where id = $1", person).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("a deleted person's note left %d rows, want 0", rows)
	}

	if err := f.svc.Delete(ctx, f.project, burst); err != nil {
		t.Fatalf("Delete of a burst note: %v", err)
	}
	var deleted bool
	if err := f.pg.QueryRow(ctx, "select delete_time is not null from annotations where id = $1", burst).Scan(&deleted); err != nil {
		t.Fatalf("a deleted burst note's row: %v", err)
	}
	if !deleted {
		t.Error("a deleted burst note has no delete time")
	}
	got, _, err := f.svc.List(ctx, f.project, t0.Add(-time.Hour), t0.Add(time.Hour), 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("List after deleting both = %v, want none", ids(got))
	}
	if err := f.svc.Delete(ctx, f.project, burst); !errors.Is(err, ErrNotFound) {
		t.Errorf("second Delete of a burst note = %v, want ErrNotFound", err)
	}
}

func TestAuthorDeleted(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	id := f.note(t, f.project, "Mine", t0)
	if _, err := f.pg.Exec(ctx, "delete from customers where id = $1", f.author); err != nil {
		t.Fatalf("delete the author: %v", err)
	}
	got, _, err := f.svc.List(ctx, f.project, t0.Add(-time.Hour), t0.Add(time.Hour), 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 || got[0].GetId() != id {
		t.Fatalf("List = %v, want the note %s", ids(got), id)
	}
	if name := got[0].GetAuthorDisplayName(); name != "" {
		t.Errorf("author display name = %q, want empty once the account is deleted", name)
	}
}

// A magic-link sign-up leaves the display name empty, and nothing fills it in
// later, so such an author goes by the part of their email before the @, the
// name the dashboard's member list shows for them. Empty stays reserved for
// burst notes and deleted authors.
func TestAuthorWithoutDisplayName(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	bo := xid.New().String()
	if _, err := f.pg.Exec(ctx,
		"insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, '', 'bo@example.com', '', '')", bo); err != nil {
		t.Fatalf("seed the author: %v", err)
	}
	created, err := f.svc.Create(ctx, f.project, bo, "Launch", t0)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	listed, _, err := f.svc.List(ctx, f.project, t0.Add(-time.Hour), t0.Add(time.Hour), 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("List = %v, want one note", ids(listed))
	}
	for name, got := range map[string]string{"Create": created.GetAuthorDisplayName(), "List": listed[0].GetAuthorDisplayName()} {
		if got != "bo" {
			t.Errorf("%s: author display name = %q, want %q", name, got, "bo")
		}
	}
}

func TestNonLatinTextAtTheLimit(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	text := strings.Repeat(string(rune(0x0939)), 500) // 500 characters, 1500 bytes
	a, err := f.svc.Create(ctx, f.project, f.author, text, t0)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if a.GetText() != text {
		t.Errorf("Create returned %d characters, want the 500 given", len([]rune(a.GetText())))
	}
	got, _, err := f.svc.List(ctx, f.project, t0, t0.Add(time.Hour), 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 || got[0].GetText() != text {
		t.Errorf("List did not return the 500-character note unchanged")
	}
}
