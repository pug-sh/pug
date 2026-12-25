package annotations

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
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
	a, err := f.svc.Create(t.Context(), project, f.author, PersonNote{Text: text, Start: at})
	if err != nil {
		t.Fatalf("Create %q: %v", text, err)
	}
	return a.GetId()
}

// edit replaces a note's text and start time, which is all a client built
// before emoji, category and link sends.
func (f *fixture) edit(ctx context.Context, project, id, text string, at time.Time) (*annotationsv1.Annotation, error) {
	return f.svc.Update(ctx, project, id, "", PersonNote{Text: text, Start: at}, Fields{Text: true, Start: true})
}

const (
	rocket      = string(rune(0x1F680))
	releaseLink = "https://example.com/releases/1"
)

// filed creates Ada's note "Launch" at t0, with a rocket, in Release, linked
// to a release page.
func (f *fixture) filed(t *testing.T, t0 time.Time) *annotationsv1.Annotation {
	t.Helper()
	a, err := f.svc.Create(t.Context(), f.project, f.author, PersonNote{
		Text: "Launch", Start: t0, Emoji: rocket, Category: commonannotationsv1.Category_CATEGORY_RELEASE, URI: releaseLink,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return a
}

// fields is what a person sets on a note, in a form tests compare with ==.
type fields struct {
	text, start, emoji string
	category           commonannotationsv1.Category
	uri                string
}

func fieldsOf(a *annotationsv1.Annotation) fields {
	return fields{a.GetText(), a.GetStartTime().AsTime().Format(time.RFC3339Nano), a.GetEmoji(), a.GetCategory(), a.GetUri()}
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
	if err := f.svc.Delete(t.Context(), f.project, dismissed, ""); err != nil {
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
	a, err := f.svc.Create(t.Context(), f.project, f.author, PersonNote{Text: "Launch", Start: at})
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
	if a.HasEmoji() || a.GetCategory() != commonannotationsv1.Category_CATEGORY_UNSPECIFIED || a.HasUri() {
		t.Errorf("emoji %q, category %v, link %q; want none, CATEGORY_UNSPECIFIED, none", a.GetEmoji(), a.GetCategory(), a.GetUri())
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
	a, err := f.edit(ctx, f.project, id, "Final", later)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if a.GetText() != "Final" || !a.GetStartTime().AsTime().Equal(later) {
		t.Errorf("updated note = %q at %v, want Final at %v", a.GetText(), a.GetStartTime().AsTime(), later)
	}
	if a.GetUpdateTime().AsTime().Before(a.GetCreateTime().AsTime()) {
		t.Errorf("update time %v is before create time %v", a.GetUpdateTime().AsTime(), a.GetCreateTime().AsTime())
	}

	if _, err := f.edit(ctx, f.other, id, "Hijacked", t0); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update through another project = %v, want ErrNotFound", err)
	}
	got, _, err := f.svc.List(ctx, f.project, t0, t0.Add(24*time.Hour), 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 || got[0].GetText() != "Final" {
		t.Errorf("after another project's update, notes = %v, want the one note still Final", got)
	}

	if _, err := f.edit(ctx, f.project, xid.New().String(), "Ghost", t0); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update of an unknown id = %v, want ErrNotFound", err)
	}
	burst := f.burst(t, f.project, "k", Span{Start: t0, End: t0.Add(time.Minute)})
	if _, err := f.edit(ctx, f.project, burst, "Edited", t0); !errors.Is(err, ErrNotEditable) {
		t.Errorf("Update of a burst note = %v, want ErrNotEditable", err)
	}
	if err := f.svc.Delete(ctx, f.project, burst, ""); err != nil {
		t.Fatalf("Delete of the burst note: %v", err)
	}
	if _, err := f.edit(ctx, f.project, burst, "Edited", t0); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update of a dismissed burst note = %v, want ErrNotFound, as a second Delete gets", err)
	}
}

func TestDelete(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	person := f.note(t, f.project, "Person", t0)
	burst := f.burst(t, f.project, "k", Span{Start: t0, End: t0.Add(time.Minute)})

	if err := f.svc.Delete(ctx, f.other, person, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete through another project = %v, want ErrNotFound", err)
	}
	if err := f.svc.Delete(ctx, f.project, person, ""); err != nil {
		t.Fatalf("Delete of a person's note: %v", err)
	}
	var rows int
	if err := f.pg.QueryRow(ctx, "select count(*) from annotations where id = $1", person).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("a deleted person's note left %d rows, want 0", rows)
	}

	if err := f.svc.Delete(ctx, f.project, burst, ""); err != nil {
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
	if err := f.svc.Delete(ctx, f.project, burst, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("second Delete of a burst note = %v, want ErrNotFound", err)
	}
}

func TestGet(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	launch := f.filed(t, t0)
	if got, err := f.svc.Get(ctx, f.project, launch.GetId()); err != nil || !proto.Equal(got, launch) {
		t.Errorf("Get = %v, %v; want %v", got, err, launch)
	}
	dismissed := f.burst(t, f.project, "k", Span{Start: t0, End: t0.Add(time.Minute)})
	if err := f.svc.Delete(ctx, f.project, dismissed, ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	for name, at := range map[string]struct{ project, id string }{
		"another project's note": {f.other, launch.GetId()},
		"a dismissed one":        {f.project, dismissed},
		"one that never was":     {f.project, xid.New().String()},
	} {
		if got, err := f.svc.Get(ctx, at.project, at.id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get of %s = %v, %v; want ErrNotFound", name, got, err)
		}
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
	created, err := f.svc.Create(ctx, f.project, bo, PersonNote{Text: "Launch", Start: t0})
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

// A note an app added for a person is still theirs, and keeps the app's host. Only the app that adds a note is on it:
// one that edits a note written by hand isn't.
func TestClientHost(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	// With its port, as the consent page names an app.
	const host = "assistant.example.com:8443"
	t0 := time.Date(2026, 5, 12, 9, 30, 0, 0, time.UTC)

	added, err := f.svc.Create(ctx, f.project, f.author, PersonNote{Text: "Launch", Start: t0, ClientHost: host})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := added.GetClientHost(); got != host {
		t.Errorf("client host = %q, want %q", got, host)
	}
	edited, err := f.svc.Update(ctx, f.project, added.GetId(), "", PersonNote{Text: "Launched"}, Fields{Text: true})
	if err != nil {
		t.Fatalf("Update from the dashboard: %v", err)
	}
	if edited.GetClientHost() != host || edited.GetAuthorDisplayName() != "Ada" {
		t.Errorf("after an edit in the dashboard, client host = %q and author = %q, want %q and Ada",
			edited.GetClientHost(), edited.GetAuthorDisplayName(), host)
	}

	byHand, err := f.svc.Update(ctx, f.project, f.note(t, f.project, "By hand", t0), "",
		PersonNote{Text: "By hand, fixed", ClientHost: host}, Fields{Text: true})
	if err != nil {
		t.Fatalf("Update from an app: %v", err)
	}
	if byHand.HasClientHost() {
		t.Errorf("a note written by hand has client host %q once an app edited it, want none", byHand.GetClientHost())
	}

	if _, err := f.pg.Exec(ctx, "delete from customers where id = $1", f.author); err != nil {
		t.Fatalf("delete the author: %v", err)
	}
	left := f.find(t, added.GetId(), t0, t0.Add(time.Minute))
	if left.GetClientHost() != host || left.HasAuthorDisplayName() {
		t.Errorf("once the author is deleted, client host = %q and author = %q, want %q and none",
			left.GetClientHost(), left.GetAuthorDisplayName(), host)
	}
}

// The dashboard asks for the icon of a note's link by itself, so it has to know when an app chose the link. The mark
// stays while that link does.
func TestLinkSetByClient(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	const host = "assistant.example.com"
	t0 := time.Date(2026, 5, 12, 9, 30, 0, 0, time.UTC)

	note, err := f.svc.Create(ctx, f.project, f.author, PersonNote{Text: "Launch", Start: t0, URI: releaseLink, ClientHost: host})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !note.GetUriSetByClient() {
		t.Error("an app added the note with a link: uri_set_by_client = false, want true")
	}
	second, third := "https://example.com/releases/2", "https://example.com/releases/3"
	for _, step := range []struct {
		name    string
		note    PersonNote
		replace Fields
		want    bool
	}{
		{"the dashboard saves new text and the same link", PersonNote{Text: "Launched", URI: releaseLink}, Fields{Text: true, URI: true}, true},
		{"the dashboard saves another link", PersonNote{URI: second}, Fields{URI: true}, false},
		{"an app saves the person's link again", PersonNote{URI: second, ClientHost: host}, Fields{URI: true}, false},
		{"an app sets a third link", PersonNote{URI: third, ClientHost: host}, Fields{URI: true}, true},
		{"an app clears the link", PersonNote{ClientHost: host}, Fields{URI: true}, false},
	} {
		got, err := f.svc.Update(ctx, f.project, note.GetId(), "", step.note, step.replace)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got.GetUriSetByClient() != step.want {
			t.Errorf("%s: uri_set_by_client = %t, want %t", step.name, got.GetUriSetByClient(), step.want)
		}
	}
}

func TestNonLatinTextAtTheLimit(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	text := strings.Repeat(string(rune(0x0939)), 500) // 500 characters, 1500 bytes
	a, err := f.svc.Create(ctx, f.project, f.author, PersonNote{Text: text, Start: t0})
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

// listOne lists the one note in the project an hour either side of t0.
func (f *fixture) listOne(t *testing.T, t0 time.Time) *annotationsv1.Annotation {
	t.Helper()
	notes, _, err := f.svc.List(t.Context(), f.project, t0.Add(-time.Hour), t0.Add(time.Hour), 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(notes) != 1 {
		t.Fatalf("List = %v, want one note", ids(notes))
	}
	return notes[0]
}

func TestCreateKeepsEmojiCategoryAndURI(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	// A kiss between two people with skin tones: 10 code points, 35 bytes.
	kiss := string([]rune{0x1F9D1, 0x1F3FF, 0x200D, 0x2764, 0xFE0F, 0x200D, 0x1F48B, 0x200D, 0x1F9D1, 0x1F3FE})
	created, err := f.svc.Create(t.Context(), f.project, f.author, PersonNote{
		Text: "Launch", Start: t0, Emoji: kiss, Category: commonannotationsv1.Category_CATEGORY_RELEASE, URI: releaseLink,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	want := fields{"Launch", t0.Format(time.RFC3339Nano), kiss, commonannotationsv1.Category_CATEGORY_RELEASE, releaseLink}
	for name, a := range map[string]*annotationsv1.Annotation{"Create": created, "List": f.listOne(t, t0)} {
		if got := fieldsOf(a); got != want {
			t.Errorf("%s: note = %+v, want %+v", name, got, want)
		}
	}
}

func TestUpdateKeepsFieldsLeftOut(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	id := f.filed(t, t0).GetId()
	later := t0.Add(time.Hour)
	updated, err := f.edit(t.Context(), f.project, id, "Launch day", later)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	want := fields{"Launch day", later.Format(time.RFC3339Nano), rocket, commonannotationsv1.Category_CATEGORY_RELEASE, releaseLink}
	for name, a := range map[string]*annotationsv1.Annotation{"Update": updated, "List": f.listOne(t, later)} {
		if got := fieldsOf(a); got != want {
			t.Errorf("%s: note = %+v, want %+v", name, got, want)
		}
	}
}

func TestUpdateReplacesFieldsSet(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	id := f.filed(t, t0).GetId()
	fire, incident := string(rune(0x1F525)), "https://example.com/incidents/7"
	at := t0.Format(time.RFC3339Nano)

	// The text and start time given aren't replaced, so the note keeps its own.
	updated, err := f.svc.Update(ctx, f.project, id, "", PersonNote{
		Text: "Ignored", Start: t0.Add(time.Hour), Emoji: fire, Category: commonannotationsv1.Category_CATEGORY_INCIDENT, URI: incident,
	}, Fields{Emoji: true, Category: true, URI: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got, want := fieldsOf(updated), (fields{"Launch", at, fire, commonannotationsv1.Category_CATEGORY_INCIDENT, incident}); got != want {
		t.Errorf("after replacing emoji, category and link, note = %+v, want %+v", got, want)
	}

	// An empty value clears what it replaces: the link goes, and the emoji and
	// category go back to their defaults.
	if _, err := f.svc.Update(ctx, f.project, id, "", PersonNote{}, Fields{Emoji: true, Category: true, URI: true}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got, want := fieldsOf(f.listOne(t, t0)), (fields{"Launch", at, "", commonannotationsv1.Category_CATEGORY_UNSPECIFIED, ""}); got != want {
		t.Errorf("after clearing emoji, category and link, note = %+v, want %+v", got, want)
	}
}

func TestCreateRefusesUnsupportedEmoji(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	unsupported := string([]rune{0x1F436, 0x200D, 0x1F680}) // a dog joined to a rocket, which Twemoji doesn't draw

	if _, err := f.svc.Create(ctx, f.project, f.author, PersonNote{Text: "Launch", Start: t0, Emoji: unsupported}); !errors.Is(err, ErrUnsupportedEmoji) {
		t.Errorf("Create with an unsupported emoji = %v, want ErrUnsupportedEmoji", err)
	}
	notes, _, err := f.svc.List(ctx, f.project, t0.Add(-time.Hour), t0.Add(time.Hour), 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(notes) != 0 {
		t.Fatalf("after a refused Create, List = %v, want none", ids(notes))
	}

	id := f.filed(t, t0).GetId()
	if _, err := f.svc.Update(ctx, f.project, id, "", PersonNote{Emoji: unsupported}, Fields{Emoji: true}); !errors.Is(err, ErrUnsupportedEmoji) {
		t.Errorf("Update with an unsupported emoji = %v, want ErrUnsupportedEmoji", err)
	}
	// An emoji the update doesn't replace is never stored, so it isn't checked.
	if _, err := f.svc.Update(ctx, f.project, id, "", PersonNote{Text: "Launch day", Start: t0, Emoji: unsupported}, Fields{Text: true, Start: true}); err != nil {
		t.Errorf("Update that doesn't replace the emoji = %v, want it to succeed", err)
	}
	if got, want := fieldsOf(f.listOne(t, t0)), (fields{"Launch day", t0.Format(time.RFC3339Nano), rocket, commonannotationsv1.Category_CATEGORY_RELEASE, releaseLink}); got != want {
		t.Errorf("note = %+v, want %+v, its rocket kept", got, want)
	}
}

// TestUpdateWithNoFields pins AIP-134's empty update mask: nothing is written,
// so update_time stays, and a burst note still can't be edited.
func TestUpdateWithNoFields(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	filed := f.filed(t, t0)
	got, err := f.svc.Update(ctx, f.project, filed.GetId(), "", PersonNote{Text: "Ignored"}, Fields{})
	if err != nil {
		t.Fatalf("Update with no fields: %v", err)
	}
	if !proto.Equal(got, filed) {
		t.Errorf("Update with no fields = %v, want the note unchanged: %v", got, filed)
	}
	if _, err := f.svc.Update(ctx, f.project, xid.New().String(), "", PersonNote{}, Fields{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update with no fields of an unknown id = %v, want ErrNotFound", err)
	}
	burst := f.burst(t, f.project, "k", Span{Start: t0, End: t0.Add(time.Minute)})
	if _, err := f.svc.Update(ctx, f.project, burst, "", PersonNote{}, Fields{}); !errors.Is(err, ErrNotEditable) {
		t.Errorf("Update with no fields of a burst note = %v, want ErrNotEditable", err)
	}
}

// extent is a note's start, end ("" for none) and ongoing flag, in a form tests
// compare with ==.
type extent struct {
	start, end string
	ongoing    bool
}

func stamp(t time.Time) string { return t.Format(time.RFC3339Nano) }

func extentOf(a *annotationsv1.Annotation) extent {
	e := extent{start: stamp(a.GetStartTime().AsTime()), ongoing: a.GetOngoing()}
	if a.HasEndTime() {
		e.end = stamp(a.GetEndTime().AsTime())
	}
	return e
}

// find lists [start, end) in the project and returns the note with id.
func (f *fixture) find(t *testing.T, id string, start, end time.Time) *annotationsv1.Annotation {
	t.Helper()
	notes, _, err := f.svc.List(t.Context(), f.project, start, end, 500, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, n := range notes {
		if n.GetId() == id {
			return n
		}
	}
	t.Fatalf("List [%s, %s) = %v, want %s among them", stamp(start), stamp(end), ids(notes), id)
	return nil
}

// ranged creates Ada's note "Campaign week", from t0 for a week, and returns its id.
func (f *fixture) ranged(t *testing.T, t0 time.Time) string {
	t.Helper()
	a, err := f.svc.Create(t.Context(), f.project, f.author, PersonNote{Text: "Campaign week", Start: t0, End: t0.Add(7 * 24 * time.Hour)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return a.GetId()
}

func TestRangesRoundTrip(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	for _, c := range []struct {
		name string
		note PersonNote
		want extent
	}{
		{"a range", PersonNote{Text: "Campaign week", Start: t0, End: t0.Add(week)}, extent{stamp(t0), stamp(t0.Add(week)), false}},
		{"an ongoing note", PersonNote{Text: "Outage", Start: t0, Ongoing: true}, extent{stamp(t0), "", true}},
	} {
		created, err := f.svc.Create(t.Context(), f.project, f.author, c.note)
		if err != nil {
			t.Fatalf("%s: Create: %v", c.name, err)
		}
		// A window after the start: List finds a note that began before it.
		listed := f.find(t, created.GetId(), t0.Add(time.Hour), t0.Add(2*time.Hour))
		for name, a := range map[string]*annotationsv1.Annotation{"Create": created, "List": listed} {
			if got := extentOf(a); got != c.want {
				t.Errorf("%s, %s: extent = %+v, want %+v", c.name, name, got, c.want)
			}
		}
	}
}

// TestUpdateEndsAnOngoingNote ends an ongoing note as the dashboard does:
// end_time and ongoing = false in one Update.
func TestUpdateEndsAnOngoingNote(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	created, err := f.svc.Create(ctx, f.project, f.author, PersonNote{Text: "Outage", Start: t0, Ongoing: true})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	end := t0.Add(3 * time.Hour)
	updated, err := f.svc.Update(ctx, f.project, created.GetId(), "", PersonNote{End: end}, Fields{End: true, Ongoing: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	want := extent{stamp(t0), stamp(end), false}
	for name, a := range map[string]*annotationsv1.Annotation{"Update": updated, "List": f.find(t, created.GetId(), t0, end)} {
		if got := extentOf(a); got != want {
			t.Errorf("%s: extent = %+v, want %+v", name, got, want)
		}
	}
}

func TestUpdateTurnsARangeIntoAPoint(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	id := f.ranged(t, t0)
	updated, err := f.svc.Update(t.Context(), f.project, id, "", PersonNote{}, Fields{End: true})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	want := extent{stamp(t0), "", false}
	for name, a := range map[string]*annotationsv1.Annotation{"Update": updated, "List": f.find(t, id, t0, t0.Add(time.Hour))} {
		if got := extentOf(a); got != want {
			t.Errorf("%s: extent = %+v, want %+v", name, got, want)
		}
	}
}

// TestUpdateTextKeepsTheRange is a client built before ranges: it sends text
// and start time only, and the note keeps its end or stays ongoing.
func TestUpdateTextKeepsTheRange(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	later := t0.Add(time.Hour)
	ranged := f.ranged(t, t0)
	if a, err := f.edit(ctx, f.project, ranged, "Campaign", later); err != nil {
		t.Errorf("Update of the range: %v", err)
	} else if got, want := extentOf(a), (extent{stamp(later), stamp(t0.Add(7 * 24 * time.Hour)), false}); got != want {
		t.Errorf("range after Update: extent = %+v, want %+v", got, want)
	}
	ongoing, err := f.svc.Create(ctx, f.project, f.author, PersonNote{Text: "Outage", Start: t0, Ongoing: true})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if a, err := f.edit(ctx, f.project, ongoing.GetId(), "Outage, day 2", t0); err != nil {
		t.Errorf("Update of the ongoing note: %v", err)
	} else if got, want := extentOf(a), (extent{stamp(t0), "", true}); got != want {
		t.Errorf("ongoing note after Update: extent = %+v, want %+v", got, want)
	}
}

// TestUpdateClashWithStoredNote changes one field of a range so that, with
// the fields it keeps, the note is invalid: the database's checks refuse it.
func TestUpdateClashWithStoredNote(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	id := f.ranged(t, t0)
	before := f.find(t, id, t0, t0.Add(time.Hour))
	for _, c := range []struct {
		name    string
		note    PersonNote
		replace Fields
	}{
		{"ongoing on a note that keeps its end", PersonNote{Ongoing: true}, Fields{Ongoing: true}},
		{"a start 401 days before the stored end", PersonNote{Start: t0.Add(7*24*time.Hour - 401*24*time.Hour)}, Fields{Start: true}},
		{"a start after the stored end", PersonNote{Start: t0.Add(8 * 24 * time.Hour)}, Fields{Start: true}},
		{"an end before the stored start", PersonNote{End: t0.Add(-time.Hour)}, Fields{End: true}},
	} {
		if _, err := f.svc.Update(ctx, f.project, id, "", c.note, c.replace); !errors.Is(err, ErrInvalidRange) {
			t.Errorf("%s: Update = %v, want ErrInvalidRange", c.name, err)
		}
		if after := f.find(t, id, t0, t0.Add(time.Hour)); !proto.Equal(after, before) {
			t.Errorf("%s: note after a refused Update = %v, want it unchanged: %v", c.name, after, before)
		}
	}
}

// TestTypedRangesAreCapped: a range someone types, as a pair or by moving
// either end, runs at most 400 days, while ending an ongoing note works however
// long it ran, and so does an edit that leaves the ends alone.
func TestTypedRangesAreCapped(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	day := 24 * time.Hour
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)

	if _, err := f.svc.Create(ctx, f.project, f.author, PersonNote{Text: "A long year", Start: t0, End: t0.Add(401 * day)}); !errors.Is(err, ErrInvalidRange) {
		t.Errorf("Create of 401 days = %v, want ErrInvalidRange", err)
	}
	ranged := f.ranged(t, t0)
	both := PersonNote{Start: t0, End: t0.Add(401 * day)}
	if _, err := f.svc.Update(ctx, f.project, ranged, "", both, Fields{Start: true, End: true}); !errors.Is(err, ErrInvalidRange) {
		t.Errorf("Update of start and end 401 days apart = %v, want ErrInvalidRange", err)
	}

	started := t0.Add(-401 * day)
	created, err := f.svc.Create(ctx, f.project, f.author, PersonNote{Text: "Winter sale", Start: started, Ongoing: true})
	if err != nil {
		t.Fatalf("Create ongoing: %v", err)
	}
	id := created.GetId()
	ended, err := f.svc.Update(ctx, f.project, id, "", PersonNote{End: t0}, Fields{End: true, Ongoing: true})
	if err != nil {
		t.Fatalf("Update ending a note ongoing for 401 days = %v, want it ended", err)
	}
	if got := ended.GetEndTime().AsTime(); !got.Equal(t0) || ended.GetOngoing() {
		t.Errorf("ended note: end %v, ongoing %v, want end %v and not ongoing", got, ended.GetOngoing(), t0)
	}
	if _, err := f.svc.Update(ctx, f.project, id, "", PersonNote{Text: "Winter sale, over"}, Fields{Text: true}); err != nil {
		t.Errorf("Update of the text of a 401-day range = %v, want it saved", err)
	}
	if _, err := f.svc.Update(ctx, f.project, id, "", PersonNote{End: t0.Add(time.Hour)}, Fields{End: true}); !errors.Is(err, ErrInvalidRange) {
		t.Errorf("Update moving the end of a 401-day range = %v, want ErrInvalidRange", err)
	}
	if _, err := f.svc.Update(ctx, f.project, id, "", PersonNote{Start: started.Add(time.Hour)}, Fields{Start: true}); !errors.Is(err, ErrInvalidRange) {
		t.Errorf("Update moving the start of a 401-day range, still over 400 days = %v, want ErrInvalidRange", err)
	}
}

// TestListSeesRanges lists [10:00, 12:00) over notes at its edges. A person's
// range ends exclusive and a burst note inclusive, so a range ending at 10:00
// is left out and a burst ending there is kept.
func TestListSeesRanges(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	day := time.Date(2026, 5, 12, 0, 0, 0, 0, time.UTC)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	create := func(text string, n PersonNote) string {
		t.Helper()
		n.Text = text
		a, err := f.svc.Create(ctx, f.project, f.author, n)
		if err != nil {
			t.Fatalf("Create %q: %v", text, err)
		}
		return a.GetId()
	}
	ongoing := create("ongoing for a year", PersonNote{Start: at(10, 0).AddDate(-1, 0, 0), Ongoing: true})
	straddles := create("09:00 to 10:30", PersonNote{Start: at(9, 0), End: at(10, 30)})
	burst := f.burst(t, f.project, "09:00 to 10:00", Span{Start: at(9, 0), End: at(10, 0)})
	create("08:00 to 10:00", PersonNote{Start: at(8, 0), End: at(10, 0)})
	point := create("at 10:00", PersonNote{Start: at(10, 0)})
	late := create("11:59 to 12:30", PersonNote{Start: at(11, 59), End: at(12, 30)})
	create("at 12:00", PersonNote{Start: at(12, 0)})

	// By start, then id. xid ids grow in creation order, so the range at 09:00
	// comes before the burst at 09:00.
	want := []string{ongoing, straddles, burst, point, late}
	var paged []string
	var sizes []int
	token := ""
	for range 5 {
		page, next, err := f.svc.List(ctx, f.project, at(10, 0), at(12, 0), 2, token)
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
	if !slices.Equal(paged, want) {
		t.Errorf("paged ids = %v, want %v (ongoing, 09:00 to 10:30, the burst, at 10:00, 11:59 to 12:30)", paged, want)
	}
	if !slices.Equal(sizes, []int{2, 2, 1}) {
		t.Errorf("page sizes = %v, want [2 2 1]", sizes)
	}
}

// pricingViews is a chart of page views of /pricing: one event and one filter.
func pricingViews() *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
		}.Build()},
		FilterGroups: []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{
			Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("$pathname"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
				Value:    proto.String("/pricing"),
			}.Build()},
		}.Build()},
	}.Build()
}

// A chart query can hold a NUL, copied from event data, which Postgres's jsonb
// can't store. Create and Update refuse it as invalid, and write nothing.
func TestChartQueryWithNULIsRefused(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	withNUL := pricingViews()
	withNUL.GetFilterGroups()[0].GetFilters()[0].SetValue("/pricing\x00")
	if _, err := f.svc.Create(ctx, f.project, f.author, PersonNote{Text: "Pricing page", Start: t0, ChartQuery: withNUL}); !errors.Is(err, ErrInvalidChartQuery) {
		t.Errorf("Create with a NUL in its chart query = %v, want ErrInvalidChartQuery", err)
	}
	if got, _, err := f.svc.List(ctx, f.project, t0, t0.Add(time.Hour), 10, ""); err != nil || len(got) != 0 {
		t.Errorf("notes after a refused Create = %v (%v), want none", got, err)
	}
	read := f.filed(t, t0)
	if _, err := f.svc.Update(ctx, f.project, read.GetId(), "", PersonNote{ChartQuery: withNUL}, Fields{ChartQuery: true}); !errors.Is(err, ErrInvalidChartQuery) {
		t.Errorf("Update with a NUL in its chart query = %v, want ErrInvalidChartQuery", err)
	}
	if after := f.listOne(t, t0); !proto.Equal(after, read) {
		t.Errorf("note after a refused Update = %v, want it unchanged: %v", after, read)
	}
}

// charted creates Ada's note "Pricing page" at t0, written on pricingViews.
func (f *fixture) charted(t *testing.T, t0 time.Time) *annotationsv1.Annotation {
	t.Helper()
	a, err := f.svc.Create(t.Context(), f.project, f.author, PersonNote{Text: "Pricing page", Start: t0, ChartQuery: pricingViews()})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return a
}

func TestChartQueryRoundTrip(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	created := f.charted(t, t0)
	for name, a := range map[string]*annotationsv1.Annotation{"Create": created, "List": f.listOne(t, t0)} {
		if !proto.Equal(a.GetChartQuery(), pricingViews()) {
			t.Errorf("%s: chart_query = %v, want %v", name, a.GetChartQuery(), pricingViews())
		}
	}
}

func TestUpdateChartQuery(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	docsViews := pricingViews()
	docsViews.GetFilterGroups()[0].GetFilters()[0].SetValue("/docs")
	// What an edit leaves out isn't read, so a NUL there refuses nothing.
	withNUL := pricingViews()
	withNUL.GetFilterGroups()[0].GetFilters()[0].SetValue("/pricing\x00")
	for _, c := range []struct {
		name    string
		note    PersonNote
		replace Fields
		want    *insightsv1.InsightQuerySpec // nil for none
	}{
		{"left out", PersonNote{Text: "Pricing", Start: t0}, Fields{Text: true, Start: true}, pricingViews()},
		{"left out, holding a NUL", PersonNote{Text: "Pricing", ChartQuery: withNUL}, Fields{Text: true}, pricingViews()},
		{"replaced", PersonNote{ChartQuery: docsViews}, Fields{ChartQuery: true}, docsViews},
		{"replaced with none", PersonNote{}, Fields{ChartQuery: true}, nil},
	} {
		id := f.charted(t, t0).GetId()
		updated, err := f.svc.Update(t.Context(), f.project, id, "", c.note, c.replace)
		if err != nil {
			t.Fatalf("%s: Update: %v", c.name, err)
		}
		listed := f.find(t, id, t0.Add(-time.Hour), t0.Add(time.Hour))
		for name, a := range map[string]*annotationsv1.Annotation{"Update": updated, "List": listed} {
			if a.HasChartQuery() != (c.want != nil) || !proto.Equal(a.GetChartQuery(), c.want) {
				t.Errorf("%s: %s: chart_query = %v, want %v", c.name, name, a.GetChartQuery(), c.want)
			}
		}
	}
}

// A server rolled back past a newer one still lists the notes the newer one
// wrote, without the fields and enum values it doesn't know.
func TestChartQueryFromANewerServer(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	id := f.note(t, f.project, "Pricing page", t0)
	if _, err := f.pg.Exec(t.Context(), "update annotations set chart_query = $1 where id = $2",
		`{"insightType": "INSIGHT_TYPE_TRENDS", "newerField": 1, "events": [{"aggregation": "AGGREGATION_TYPE_NEWER"}]}`, id); err != nil {
		t.Fatalf("store a newer chart_query: %v", err)
	}
	want := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events:      []*insightsv1.EventQuery{{}},
	}.Build()
	if got := f.listOne(t, t0).GetChartQuery(); !proto.Equal(got, want) {
		t.Errorf("chart_query = %v, want %v", got, want)
	}
}

func TestUpdateWithStaleEtag(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	read := f.filed(t, t0)
	if _, err := f.svc.Update(ctx, f.project, read.GetId(), read.GetEtag(), PersonNote{Text: "A"}, Fields{Text: true}); err != nil {
		t.Fatalf("Update A with the etag read: %v", err)
	}
	if _, err := f.svc.Update(ctx, f.project, read.GetId(), read.GetEtag(), PersonNote{Text: "B"}, Fields{Text: true}); !errors.Is(err, ErrChanged) {
		t.Errorf("Update B with the same etag = %v, want ErrChanged", err)
	}
	if got := f.listOne(t, t0).GetText(); got != "A" {
		t.Errorf("text = %q, want A's", got)
	}
}

// A writer that doesn't know about version, such as a server from before it
// existed during a rolling upgrade, still moves the etag, so a write at the
// etag read before it is refused.
func TestEveryWriteMovesTheEtag(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	read := f.filed(t, t0)
	if _, err := f.pg.Exec(ctx, `update annotations set text = 'Changed by an older server' where id = $1`, read.GetId()); err != nil {
		t.Fatalf("update without version: %v", err)
	}
	if _, err := f.svc.Update(ctx, f.project, read.GetId(), read.GetEtag(), PersonNote{Text: "B"}, Fields{Text: true}); !errors.Is(err, ErrChanged) {
		t.Errorf("Update at the etag read before the older server's write = %v, want ErrChanged", err)
	}
	after := f.listOne(t, t0)
	if after.GetText() != "Changed by an older server" {
		t.Errorf("text = %q, want the older server's", after.GetText())
	}
	// One write still moves the etag by exactly one step: the trigger counts it,
	// not the query too.
	edited, err := f.svc.Update(ctx, f.project, read.GetId(), after.GetEtag(), PersonNote{Text: "C"}, Fields{Text: true})
	if err != nil {
		t.Fatalf("Update at the current etag: %v", err)
	}
	var version int64
	if err := f.pg.QueryRow(ctx, `select version from annotations where id = $1`, read.GetId()).Scan(&version); err != nil {
		t.Fatalf("read version: %v", err)
	}
	if version != 2 {
		t.Errorf("version after two writes = %d, want 2 (etag %q)", version, edited.GetEtag())
	}
}

// An Update that names no field writes nothing, and still holds to its etag.
func TestUpdateWithNoFieldsChecksTheEtag(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	read := f.filed(t, t0)
	edited, err := f.svc.Update(ctx, f.project, read.GetId(), "", PersonNote{Text: "A"}, Fields{Text: true})
	if err != nil {
		t.Fatalf("Update A: %v", err)
	}
	if _, err := f.svc.Update(ctx, f.project, read.GetId(), read.GetEtag(), PersonNote{}, Fields{}); !errors.Is(err, ErrChanged) {
		t.Errorf("Update with no fields and a stale etag = %v, want ErrChanged", err)
	}
	got, err := f.svc.Update(ctx, f.project, read.GetId(), edited.GetEtag(), PersonNote{}, Fields{})
	if err != nil || got.GetText() != "A" {
		t.Errorf("Update with no fields and the current etag = %v, %v; want the note", got, err)
	}
}

func TestUpdateWithoutEtagLastWriteWins(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	id := f.filed(t, t0).GetId()
	for _, text := range []string{"A", "B"} {
		if _, err := f.svc.Update(ctx, f.project, id, "", PersonNote{Text: text}, Fields{Text: true}); err != nil {
			t.Fatalf("Update %s with no etag: %v", text, err)
		}
	}
	if got := f.listOne(t, t0).GetText(); got != "B" {
		t.Errorf("text = %q, want B's, the last write", got)
	}
}

func TestDeleteWithStaleEtag(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	read := f.filed(t, t0)
	if _, err := f.svc.Update(ctx, f.project, read.GetId(), "", PersonNote{Text: "A"}, Fields{Text: true}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := f.svc.Delete(ctx, f.project, read.GetId(), read.GetEtag()); !errors.Is(err, ErrChanged) {
		t.Errorf("Delete with a stale etag = %v, want ErrChanged", err)
	}
	current := f.listOne(t, t0)
	if current.GetText() != "A" {
		t.Errorf("text after the refused Delete = %q, want the note kept", current.GetText())
	}
	if err := f.svc.Delete(ctx, f.project, read.GetId(), current.GetEtag()); err != nil {
		t.Errorf("Delete with the current etag = %v, want it deleted", err)
	}
}

// moddatetime stamps a transaction's start time, so two writes in one
// transaction share an update_time. The etag still changes on each.
func TestEtagChangesInOneTransaction(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	id := f.filed(t, t0).GetId()
	tx, err := f.pg.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	in := &Service{read: dbread.New(tx), write: dbwrite.New(tx)}
	var notes []*annotationsv1.Annotation
	for _, text := range []string{"A", "B"} {
		a, err := in.Update(ctx, f.project, id, "", PersonNote{Text: text}, Fields{Text: true})
		if err != nil {
			t.Fatalf("Update %s: %v", text, err)
		}
		notes = append(notes, a)
	}
	if first, second := notes[0].GetUpdateTime().AsTime(), notes[1].GetUpdateTime().AsTime(); !first.Equal(second) {
		t.Fatalf("update_time %v, then %v; want one, the transaction's start", first, second)
	}
	if notes[0].GetEtag() == notes[1].GetEtag() {
		t.Errorf("both writes left etag %q; want a new one on each", notes[0].GetEtag())
	}
}

// insertPugNote writes a note of an origin pug writes straight to the table, with details as protojson, and returns
// its id.
func insertPugNote(t *testing.T, pg *pgxpool.Pool, projectID, origin, groupKey string, span Span, details string) string {
	t.Helper()
	id := xid.New().String()
	if _, err := pg.Exec(t.Context(), `insert into annotations (id, project_id, start_time, end_time, text, origin, details, group_key)
		values ($1, $2, $3, $4, 'Pug saw something', $5, $6::text::jsonb, $7)`,
		id, projectID, span.Start, span.End, origin, details, groupKey); err != nil {
		t.Fatalf("insert a %s note: %v", origin, err)
	}
	return id
}

// pugOrigins are the origins pug writes through WritePugNote: every one but a person's and a burst's.
var pugOrigins = slices.DeleteFunc(slices.Sorted(maps.Keys(annotationsv1.Origin_value)), func(name string) bool {
	return name == "ORIGIN_UNSPECIFIED" || name == "ORIGIN_PERSON" || name == "ORIGIN_BURST"
})

func TestPugNotesCannotBeEdited(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	for _, origin := range pugOrigins {
		id := insertPugNote(t, f.pg, f.project, origin, "key", Span{Start: t0, End: t0.Add(time.Hour)}, "{}")
		if _, err := f.edit(t.Context(), f.project, id, "Edited", t0); !errors.Is(err, ErrNotEditable) {
			t.Errorf("Update of a %s note = %v, want ErrNotEditable", origin, err)
		}
		var text string
		if err := f.pg.QueryRow(t.Context(), "select text from annotations where id = $1", id).Scan(&text); err != nil ||
			text != "Pug saw something" {
			t.Errorf("a %s note's text after Update = %q, %v; want it unchanged", origin, text, err)
		}
	}
}

func TestDeleteDismissesPugNotes(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	for _, origin := range pugOrigins {
		id := insertPugNote(t, f.pg, f.project, origin, "key", Span{Start: t0, End: t0.Add(time.Hour)}, "{}")
		if err := f.svc.Delete(ctx, f.project, id, ""); err != nil {
			t.Fatalf("Delete of a %s note: %v", origin, err)
		}
		var deleted bool
		if err := f.pg.QueryRow(ctx, "select delete_time is not null from annotations where id = $1", id).Scan(&deleted); err != nil ||
			!deleted {
			t.Errorf("a dismissed %s note's row has a delete time: %v, %v; want the row kept with one", origin, deleted, err)
		}
		got, _, err := f.svc.List(ctx, f.project, t0.Add(-time.Hour), t0.Add(2*time.Hour), 0, "")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if slices.Contains(ids(got), id) {
			t.Errorf("List after dismissing a %s note = %v, want it left out", origin, ids(got))
		}
		if err := f.svc.Delete(ctx, f.project, id, ""); !errors.Is(err, ErrNotFound) {
			t.Errorf("second Delete of a %s note = %v, want ErrNotFound", origin, err)
		}
	}
}

func TestListDecodesPugNoteDetails(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	span := Span{Start: t0, End: t0.Add(time.Hour)}
	// A field a newer pass writes is dropped, as decodeBurst drops one.
	source := insertPugNote(t, f.pg, f.project, "ORIGIN_TRAFFIC_SOURCE", "referrer:news.example.com", span,
		`{"referrerDomain":"news.example.com","visitorCount":"64","laterField":1}`)
	gap := insertPugNote(t, f.pg, f.project, "ORIGIN_TRAFFIC_GAP", "project", span, `{"usualDailyVisitorCount":"170"}`)
	best := insertPugNote(t, f.pg, f.project, "ORIGIN_MILESTONE", "best-day", span, `{"bestDay":{"peakDayVisitorCount":"240"}}`)
	launch := insertPugNote(t, f.pg, f.project, "ORIGIN_PAGE_LAUNCH", "page:0", span, `{"path":"/blog/launch","visitorCount":"24"}`)
	app := insertPugNote(t, f.pg, f.project, "ORIGIN_RELEASE", "app:2.4.0", span,
		`{"app":{"version":"2.4.0","platforms":[{"platform":"android","visitorCount":"214"}]}}`)
	content := insertPugNote(t, f.pg, f.project, "ORIGIN_CONTENT_LAUNCH", "content:0", span,
		`{"idProperty":"productId","contentId":"rain-jacket","peakDayVisitorCount":"240"}`)
	got, _, err := f.svc.List(t.Context(), f.project, t0, t0.Add(time.Hour), 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	byID := map[string]*annotationsv1.Annotation{}
	for _, n := range got {
		byID[n.GetId()] = n
	}
	if d := byID[source].GetTrafficSource(); d.GetReferrerDomain() != "news.example.com" || d.GetVisitorCount() != 64 {
		t.Errorf("the traffic source note's details = %v, want news.example.com and 64 visitors", d)
	}
	if o := byID[source].GetOrigin(); o != annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE {
		t.Errorf("the traffic source note's origin = %v", o)
	}
	if d := byID[gap].GetTrafficGap(); d.GetUsualDailyVisitorCount() != 170 {
		t.Errorf("the gap note's details = %v, want a usual day of 170", d)
	}
	if o := byID[gap].GetOrigin(); o != annotationsv1.Origin_ORIGIN_TRAFFIC_GAP {
		t.Errorf("the gap note's origin = %v", o)
	}
	if d := byID[best].GetMilestone().GetBestDay(); d.GetPeakDayVisitorCount() != 240 {
		t.Errorf("the milestone note's details = %v, want a best day of 240", byID[best].GetMilestone())
	}
	if o := byID[best].GetOrigin(); o != annotationsv1.Origin_ORIGIN_MILESTONE {
		t.Errorf("the milestone note's origin = %v", o)
	}
	if d := byID[launch].GetPageLaunch(); d.GetPath() != "/blog/launch" || d.GetVisitorCount() != 24 {
		t.Errorf("the page launch note's details = %v, want /blog/launch and 24 visitors", d)
	}
	if o := byID[launch].GetOrigin(); o != annotationsv1.Origin_ORIGIN_PAGE_LAUNCH {
		t.Errorf("the page launch note's origin = %v", o)
	}
	if d := byID[app].GetRelease().GetApp(); d.GetVersion() != "2.4.0" || len(d.GetPlatforms()) != 1 || d.GetPlatforms()[0].GetVisitorCount() != 214 {
		t.Errorf("the new version's details = %v, want 2.4.0 on one platform with 214 visitors", byID[app].GetRelease())
	}
	if o := byID[app].GetOrigin(); o != annotationsv1.Origin_ORIGIN_RELEASE {
		t.Errorf("the new version's origin = %v", o)
	}
	if d := byID[content].GetContentLaunch(); d.GetIdProperty() != "productId" || d.GetContentId() != "rain-jacket" || d.GetPeakDayVisitorCount() != 240 {
		t.Errorf("the new content's details = %v, want the productId rain-jacket and 240 visitors", d)
	}
	if o := byID[content].GetOrigin(); o != annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH {
		t.Errorf("the new content's origin = %v", o)
	}
}

// List gives each origin's details back in the field of the oneof that is theirs.
func TestListReturnsEveryOriginsDetails(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	want := map[string]string{}
	for _, origin := range pugOrigins {
		d := detailsMessage(annotationsv1.Origin(annotationsv1.Origin_value[origin]))
		if d == nil {
			t.Errorf("a %s note keeps no details", origin)
			continue
		}
		id := insertPugNote(t, f.pg, f.project, origin, "key", Span{Start: t0, End: t0.Add(time.Hour)}, "{}")
		want[id] = string(d.ProtoReflect().Descriptor().FullName())
	}
	got, _, err := f.svc.List(t.Context(), f.project, t0, t0.Add(time.Hour), 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != len(want) {
		t.Errorf("List gave %d notes, want %d", len(got), len(want))
	}
	for _, n := range got {
		m := n.ProtoReflect()
		field := m.WhichOneof(m.Descriptor().Oneofs().ByName("details"))
		if field == nil || string(field.Message().FullName()) != want[n.GetId()] {
			t.Errorf("a %s note's details are in field %v, want one of %s", n.GetOrigin(), field, want[n.GetId()])
		}
	}
}

// A server rolled back past a newer one skips that one's notes of new origins, and still pages past them.
func TestListSkipsUnknownOrigin(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	if _, err := f.pg.Exec(ctx, "alter table annotations drop constraint annotations_origin_check"); err != nil {
		t.Fatalf("drop the origin check: %v", err)
	}
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	a := f.note(t, f.project, "A", t0)
	u := xid.New().String()
	if _, err := f.pg.Exec(ctx, `insert into annotations (id, project_id, start_time, end_time, text, origin)
		values ($1, $2, $3, $4, 'From a newer server', 'ORIGIN_FUTURE')`,
		u, f.project, t0.Add(time.Minute), t0.Add(time.Hour)); err != nil {
		t.Fatalf("insert a note of a newer origin: %v", err)
	}
	b := f.note(t, f.project, "B", t0.Add(2*time.Minute))
	from, to := t0.Add(-time.Hour), t0.Add(2*time.Hour)

	var pages [][]string
	token := ""
	for range 4 {
		got, next, err := f.svc.List(ctx, f.project, from, to, 1, token)
		if err != nil {
			t.Fatalf("List page %d: %v", len(pages)+1, err)
		}
		pages = append(pages, ids(got))
		if next == "" {
			break
		}
		token = next
	}
	want := [][]string{{a}, {}, {b}}
	if !slices.EqualFunc(pages, want, slices.Equal) {
		t.Errorf("pages of 1 = %v, want %v", pages, want)
	}

	got, next, err := f.svc.List(ctx, f.project, from, to, 100, "")
	if err != nil || next != "" || !slices.Equal(ids(got), []string{a, b}) {
		t.Errorf("a page of 100 = %v, %q, %v; want [%s %s] and no next page", ids(got), next, err, a, b)
	}
	if _, err := f.edit(ctx, f.project, u, "Edited", t0); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update of a note of a newer origin = %v, want ErrNotFound", err)
	}
	if err := f.svc.Delete(ctx, f.project, u, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete of a note of a newer origin = %v, want ErrNotFound", err)
	}
	var live bool
	if err := f.pg.QueryRow(ctx, "select delete_time is null from annotations where id = $1", u).Scan(&live); err != nil {
		t.Fatalf("read the note of a newer origin: %v", err)
	}
	if !live {
		t.Error("Delete dismissed a note of a newer origin")
	}
}
