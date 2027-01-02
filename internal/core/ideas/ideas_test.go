package ideas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/goals"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// store is a Service over a database with two projects of one org, and somebody who works on them.
type store struct {
	*Service
	goals                  *goals.Service
	pg                     *pgxpool.Pool
	project, other, person string
}

func newStore(t *testing.T) *store {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t).PgW
	g := goals.NewService(pg, nil)
	s := &store{
		Service: NewService(pg, nil, g), goals: g, pg: pg,
		project: xid.New().String(), other: xid.New().String(), person: xid.New().String(),
	}
	org := xid.New().String()
	s.exec(t, "insert into orgs (id, display_name) values ($1, 'org')", org)
	s.exec(t, "insert into projects (id, org_id, display_name) values ($1, $3, 'project'), ($2, $3, 'other')", s.project, s.other, org)
	s.exec(t, "insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Person', 'person@pug.example', '', '')", s.person)
	return s
}

func (s *store) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.pg.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (s *store) create(t *testing.T, event *commonv1.EventFilter, outcome *ideasv1.Outcome) *ideasv1.Idea {
	t.Helper()
	idea, err := s.Create(t.Context(), s.project, s.person, event, outcome)
	if err != nil {
		t.Fatalf("create %v: %v", event, err)
	}
	return idea
}

func (s *store) delete(t *testing.T, idea *ideasv1.Idea) {
	t.Helper()
	if err := s.Delete(t.Context(), s.project, idea.GetId()); err != nil {
		t.Fatalf("delete %v: %v", idea, err)
	}
}

// check fails unless the project's ideas are want, in order.
func (s *store) check(t *testing.T, project string, want ...*ideasv1.Idea) {
	t.Helper()
	got, err := s.List(t.Context(), project)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !slices.EqualFunc(got, want, func(a, b *ideasv1.Idea) bool { return proto.Equal(a, b) }) {
		t.Errorf("ideas = %v, want %v", got, want)
	}
}

func does(kind string, filters ...*commonv1.PropertyFilter) *commonv1.EventFilter {
	return commonv1.EventFilter_builder{Kind: &kind, Filters: filters}.Build()
}

func is(property, value string) *commonv1.PropertyFilter {
	return commonv1.PropertyFilter_builder{
		Property: &property, Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: &value,
	}.Build()
}

func comesBack() *ideasv1.Outcome {
	return ideasv1.Outcome_builder{SecondWeekReturn: &ideasv1.SecondWeekReturn{}}.Build()
}

func reaches(event *commonv1.EventFilter) *ideasv1.Outcome {
	return ideasv1.Outcome_builder{SameDayEvent: ideasv1.SameDayEvent_builder{Event: event}.Build()}.Build()
}

func filter(property string, operator commonv1.FilterOperator, values ...string) *commonv1.PropertyFilter {
	return commonv1.PropertyFilter_builder{Property: &property, Operator: &operator, Values: values}.Build()
}

func in(property string, values ...string) *commonv1.PropertyFilter {
	return filter(property, commonv1.FilterOperator_FILTER_OPERATOR_IN, values...)
}

func TestIdeas(t *testing.T) {
	s := newStore(t)
	invite := s.create(t, does("invite_sent"), comesBack())
	guide := s.create(t, does("guide_opened", is("length", "short")), reaches(does("signup")))
	if invite.GetId() == "" || invite.GetDisplayName() != "" || invite.HasTest() || time.Since(invite.GetCreateTime().AsTime()).Abs() > time.Minute {
		t.Errorf("created %v, want an idea of now with an id, and with no name or test", invite)
	}
	if !proto.Equal(guide.GetEvent(), does("guide_opened", is("length", "short"))) || !proto.Equal(guide.GetOutcome(), reaches(does("signup"))) {
		t.Errorf("created %v, want it with its event and outcome", guide)
	}
	s.check(t, s.project, guide, invite)
	s.check(t, s.other)

	invite.SetDisplayName("Invites")
	if got, err := s.Update(t.Context(), s.project, invite.GetId(), "  Invites "); err != nil || !proto.Equal(got, invite) {
		t.Errorf("renamed = %v, %v, want %v", got, err, invite)
	}
	s.check(t, s.project, guide, invite)
	invite.SetDisplayName("")
	if got, err := s.Update(t.Context(), s.project, invite.GetId(), ""); err != nil || !proto.Equal(got, invite) {
		t.Errorf("without its name = %v, %v, want %v", got, err, invite)
	}

	s.delete(t, guide)
	s.check(t, s.project, invite)
	for _, c := range []struct {
		name, project string
		idea          *ideasv1.Idea
	}{{"another project's", s.other, invite}, {"a deleted", s.project, guide}} {
		if _, err := s.Get(t.Context(), c.project, c.idea.GetId()); !errors.Is(err, ErrNotFound) {
			t.Errorf("read %s idea = %v, want ErrNotFound", c.name, err)
		}
		if _, err := s.Update(t.Context(), c.project, c.idea.GetId(), "Mine"); !errors.Is(err, ErrNotFound) {
			t.Errorf("rename %s idea = %v, want ErrNotFound", c.name, err)
		}
		if err := s.Delete(t.Context(), c.project, c.idea.GetId()); !errors.Is(err, ErrNotFound) {
			t.Errorf("delete %s idea = %v, want ErrNotFound", c.name, err)
		}
	}
	s.check(t, s.project, invite)

	var by string
	if err := s.pg.QueryRow(t.Context(), "select created_by from ideas where id = $1", invite.GetId()).Scan(&by); err != nil || by != s.person {
		t.Errorf("written by %q, %v, want %q", by, err, s.person)
	}
	s.exec(t, "delete from customers where id = $1", s.person)
	s.check(t, s.project, invite)
	s.exec(t, "delete from projects where id = $1", s.project)
	s.check(t, s.project)
}

// Whoever writes an idea a second time gets the first one, or trying it again would get it a better chance.
func TestTheSameIdea(t *testing.T) {
	s := newStore(t)
	short, tour := is("length", "short"), in("$pathname", "/tour", "/guide")
	withSource := is("length", "short")
	withSource.SetSource(commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM)
	beside := func(value string, list *commonv1.PropertyFilter) *commonv1.PropertyFilter {
		list.SetValue(value)
		return list
	}
	signup := does("signup", in("plan", "small", "large"), is("step", "2"))
	idea := s.create(t, does("page_view", short, tour), reaches(signup))

	for _, c := range []struct {
		name    string
		event   *commonv1.EventFilter
		outcome *commonv1.EventFilter
		same    bool
	}{
		{"filters in another order", does("page_view", tour, short), signup, true},
		{"a filter twice", does("page_view", tour, short, tour), signup, true},
		{"a list in another order", does("page_view", short, in("$pathname", "/guide", "/tour")), signup, true},
		{"a listed value twice", does("page_view", short, in("$pathname", "/guide", "/tour", "/guide")), signup, true},
		{"where a property comes from", does("page_view", withSource, tour), signup, true},
		{"an empty value beside a list", does("page_view", short, beside("", in("$pathname", "/tour", "/guide"))), signup, true},
		{"a value beside a list, which nothing reads", does("page_view", short, beside("/plans", in("$pathname", "/tour", "/guide"))), signup, true},
		{"the outcome in another order", does("page_view", short, tour), does("signup", is("step", "2"), in("plan", "large", "small")), true},
		{"another value", does("page_view", is("length", "long"), tour), signup, false},
		{"one filter less", does("page_view", tour), signup, false},
		{"another kind", does("screen_view", short, tour), signup, false},
		{"another outcome", does("page_view", short, tour), does("signup"), false},
	} {
		got := s.create(t, c.event, reaches(c.outcome))
		if same := got.GetId() == idea.GetId(); same != c.same {
			t.Errorf("%s: the same idea = %t, want %t", c.name, same, c.same)
		}
		if c.same && !proto.Equal(got, idea) {
			t.Errorf("%s: got %v, want it as it was first written: %v", c.name, got, idea)
		}
	}

	// The page puts ideas with equal outcomes under one heading.
	other := s.create(t, does("guide_opened"), reaches(does("signup", is("step", "2"), in("plan", "large", "small"))))
	if !proto.Equal(other.GetOutcome(), idea.GetOutcome()) {
		t.Errorf("outcomes %v and %v, want equal ones", other.GetOutcome(), idea.GetOutcome())
	}

	between := commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN
	from9To10 := s.create(t, does("scrolled", filter("depth", between, "9", "10")), comesBack())
	if want := does("scrolled", filter("depth", between, "9", "10")); !proto.Equal(from9To10.GetEvent(), want) {
		t.Errorf("event %v, want its range from 9 to 10", from9To10.GetEvent())
	}
	if got := s.create(t, does("scrolled", beside("5", filter("depth", between, "9", "10"))), comesBack()); got.GetId() != from9To10.GetId() {
		t.Error("a value beside a range, which nothing reads, makes another idea")
	}
}

// A deleted idea is known only by its keys, so those have to stay what they are from one version to the next.
func TestKeys(t *testing.T) {
	const project, other = "d0000000000000000001", "d0000000000000000002"
	page := words(does("page_view", is("length", "short"), in("$pathname", "/tour", "/guide")))
	const inPage = "9:page_view" + "9:$pathname2:110:1:26:/guide5:/tour" + "6:length1:15:short1:0"
	for _, c := range []struct {
		name, project string
		words         []string
		in            string // the words as they go into the hash
	}{
		{"an event", project, page, inPage},
		{"the same in another project", other, page, inPage},
		{"a range", project, words(does("scrolled", filter("depth", commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN, "9", "10"))), "8:scrolled" + "5:depth2:130:1:21:92:10"},
		{"an outcome", project, outcomeWords(reaches(does("signup", in("plan", "small", "large")))), "1:2" + "6:signup" + "4:plan2:110:1:25:large5:small"},
		{"coming back", project, outcomeWords(comesBack()), "1:1"},
	} {
		want := sha256.Sum256([]byte("20:" + c.project + c.in))
		if got := key(c.project, c.words); !bytes.Equal(got, want[:]) {
			t.Errorf("%s: key = %x, want %x, for %q", c.name, got, want, c.words)
		}
	}
}

// A field that words leaves out would make two different ideas the same. Whoever adds one decides there whether it makes
// another idea, and those without it have to keep their keys.
func TestKeysKnowEveryField(t *testing.T) {
	for _, c := range []struct {
		message proto.Message
		fields  string
	}{
		{&commonv1.EventFilter{}, "kind filters"},
		{&commonv1.PropertyFilter{}, "property operator value values source"},
		{&ideasv1.Outcome{}, "second_week_return same_day_event"},
		{&ideasv1.SecondWeekReturn{}, ""},
		{&ideasv1.SameDayEvent{}, "event"},
	} {
		var names []string
		fields := c.message.ProtoReflect().Descriptor().Fields()
		for i := range fields.Len() {
			names = append(names, string(fields.Get(i).Name()))
		}
		if got := strings.Join(names, " "); got != c.fields {
			t.Errorf("%T has the fields %q, and words knows %q", c.message, got, c.fields)
		}
	}
}

// An answer says which goals an idea is about. They are read first, so that whoever gets an error knows nothing changed.
func TestNothingIsStoredWithoutTheGoals(t *testing.T) {
	s := newStore(t)
	guide := s.create(t, does("guide_opened"), comesBack())
	s.exec(t, "alter table goals rename to no_goals")
	if got, err := s.Create(t.Context(), s.project, s.person, does("tour_taken"), comesBack()); err == nil {
		t.Errorf("Create = %v, want an error", got)
	}
	if got, err := s.Update(t.Context(), s.project, guide.GetId(), "Guide"); err == nil {
		t.Errorf("Update = %v, want an error", got)
	}
	s.exec(t, "alter table no_goals rename to goals")
	s.check(t, s.project, guide)
}

func TestADeletedIdeaComesBack(t *testing.T) {
	s := newStore(t)
	signup := reaches(does("signup"))
	guide := s.create(t, does("guide_opened"), signup)
	// A goal can hang on what held up once, so deleting an idea can't be a way to forget it.
	s.exec(t, "update ideas set display_name = 'Guide', test = '{\"verdict\": \"VERDICT_CANNOT_TELL\", \"heldUp\": true}', test_time = now() where id = $1", guide.GetId())
	guide.SetDisplayName("Guide")
	guide.SetTest(ideasv1.IdeaTest_builder{Verdict: ideasv1.Verdict_VERDICT_CANNOT_TELL.Enum(), HeldUp: proto.Bool(true)}.Build())
	s.check(t, s.project, guide)

	s.delete(t, guide)
	s.check(t, s.project)
	tour := s.create(t, does("tour_taken"), signup)
	guide.SetDisplayName("")
	if got := s.create(t, does("guide_opened"), signup); !proto.Equal(got, guide) {
		t.Errorf("written again = %v, want %v", got, guide)
	}
	s.check(t, s.project, tour, guide)
}

// A filter can name a person. Nobody can change what an idea says, so deleting it has to take the name out.
func TestADeletedIdeaNamesNobody(t *testing.T) {
	s := newStore(t)
	idea := s.create(t, does("invoice_paid", is("paid_by", "Ada Example")), reaches(does("invite_sent", in("sent_to", "Bo Example", "Cy Example"))))
	if _, err := s.Update(t.Context(), s.project, idea.GetId(), "What Ada Example does"); err != nil {
		t.Fatal(err)
	}
	row := func() string {
		var out string
		if err := s.pg.QueryRow(t.Context(), "select to_jsonb(i)::text from ideas i where id = $1", idea.GetId()).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	said := []string{"Ada", "Bo Example", "Cy Example", "invoice_paid", "paid_by", "invite_sent"}
	for _, word := range said {
		if !strings.Contains(row(), word) {
			t.Fatalf("%s doesn't say %q, so this test proves nothing", row(), word)
		}
	}
	s.delete(t, idea)
	for _, word := range said {
		if gone := row(); strings.Contains(gone, word) || strings.Contains(gone, hex.EncodeToString([]byte(word))) {
			t.Errorf("the deleted idea still says %q: %s", word, gone)
		}
	}
}

// After a deletion only whoever writes it again knows how the outcome was put. The page still puts equal ones together.
func TestTheOutcomeOfAnIdeaThatComesBack(t *testing.T) {
	s := newStore(t)
	plans := func(values ...string) *ideasv1.Outcome { return reaches(does("signup", in("plan", values...))) }
	s.delete(t, s.create(t, does("guide_opened"), plans("small", "large")))
	tour := s.create(t, does("tour_taken"), plans("large", "small"))
	guide := s.create(t, does("guide_opened"), plans("small", "large"))
	if !proto.Equal(guide.GetOutcome(), tour.GetOutcome()) {
		t.Errorf("outcomes %v and %v, want equal ones", guide.GetOutcome(), tour.GetOutcome())
	}
}

// The more ideas a project has tried for an outcome, the likelier one holds up by luck, so each one's range is as wide as
// there were tries when it was written down.
func TestTries(t *testing.T) {
	s := newStore(t)
	signup := reaches(does("signup", in("plan", "small", "large")))
	s.create(t, does("first"), signup)
	s.delete(t, s.create(t, does("second"), signup))
	s.create(t, does("third"), reaches(does("signup", in("plan", "large", "small"))))
	s.create(t, does("other_outcome"), reaches(does("signup")))
	s.create(t, does("comes_back"), comesBack())
	s.create(t, does("comes_back_too"), comesBack())
	s.create(t, does("second"), signup)

	saved, err := s.saved(t.Context(), s.project)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, idea := range saved {
		got[idea.GetEvent().GetKind()] = idea.tries
	}
	want := map[string]int{"first": 1, "second": 2, "third": 3, "other_outcome": 1, "comes_back": 1, "comes_back_too": 2}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("tries = %v, want %v", got, want)
	}
}

// rowsRead counts the rows that queries return.
type rowsRead struct{ atomic.Int64 }

func (r *rowsRead) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (r *rowsRead) TraceQueryEnd(_ context.Context, _ *pgx.Conn, end pgx.TraceQueryEndData) {
	r.Add(end.CommandTag.RowsAffected())
}

// Somebody can write ideas down and delete them for as long as they like, and each of them counts as tried. A create makes
// the project's others wait, so it mustn't read them all.
func TestTriesOfManyDeletedIdeas(t *testing.T) {
	s := newStore(t)
	s.exec(t, `insert into ideas (id, project_id, event_key, outcome_key, tried_count, delete_time)
		select lpad(i::text, 20, '0'), $1, sha256(i::text::bytea), $2, i, now() from generate_series(1, 1000) i`,
		s.project, key(s.project, outcomeWords(comesBack())))
	var read rowsRead
	config := s.pg.Config()
	config.ConnConfig.Tracer = &read
	pg, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if _, err := NewService(pg, nil, s.goals).Create(t.Context(), s.project, s.person, does("guide_opened"), comesBack()); err != nil {
		t.Fatal(err)
	}
	if n := read.Load(); n > 10 {
		t.Errorf("the create read %d rows, want a few", n)
	}
	saved, err := s.saved(t.Context(), s.project)
	if err != nil || len(saved) != 1 || saved[0].tries != 1001 {
		t.Errorf("saved = %v, %v, want one idea after 1,000 others", saved, err)
	}
}

func TestAtMostFifty(t *testing.T) {
	s := newStore(t)
	errs := make([]error, 55)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = s.Create(t.Context(), s.project, s.person, does(fmt.Sprint("step_", i)), comesBack())
		})
	}
	wg.Wait()
	var refused int
	for _, err := range errs {
		if errors.Is(err, ErrLimit) {
			refused++
		} else if err != nil {
			t.Errorf("create: %v", err)
		}
	}
	saved, err := s.List(t.Context(), s.project)
	if err != nil || len(saved) != 50 || refused != 5 {
		t.Fatalf("%d saved and %d refused, %v, want 50 and 5", len(saved), refused, err)
	}

	if got := s.create(t, saved[7].GetEvent(), comesBack()); !proto.Equal(got, saved[7]) {
		t.Errorf("written again = %v, want %v", got, saved[7])
	}
	s.delete(t, saved[7])
	s.create(t, does("one_more"), comesBack())
	if _, err := s.Create(t.Context(), s.project, s.person, saved[7].GetEvent(), comesBack()); !errors.Is(err, ErrLimit) {
		t.Errorf("a deleted one beside 50 = %v, want ErrLimit", err)
	}
	if _, err := s.Create(t.Context(), s.other, s.person, does("one_more"), comesBack()); err != nil {
		t.Errorf("another project's first: %v", err)
	}
}

func TestOneIdeaFromTwoAtOnce(t *testing.T) {
	s := newStore(t)
	ideas := make([]*ideasv1.Idea, 8)
	var wg sync.WaitGroup
	for i := range ideas {
		wg.Go(func() { ideas[i], _ = s.Create(t.Context(), s.project, s.person, does("guide_opened"), comesBack()) })
	}
	wg.Wait()
	for _, idea := range ideas {
		s.check(t, s.project, idea)
	}
}

func TestIdeasNotStored(t *testing.T) {
	s := newStore(t)
	long := is("$pathname", strings.Repeat("a", 8<<10))
	for _, c := range []struct {
		name    string
		event   *commonv1.EventFilter
		outcome *ideasv1.Outcome
		says    string
	}{
		{"the outcome's own event", does("signup", is("plan", "small"), is("step", "2")), reaches(does("signup", is("step", "2"), is("plan", "small"))), "outcome"},
		{"a NUL in its event", does("page_view", is("$pathname", "/gui\x00de")), comesBack(), "NUL"},
		{"a NUL in its outcome", does("page_view"), reaches(does("signup", is("plan", "sm\x00all"))), "NUL"},
		{"an event over 8 KiB", does("page_view", long), comesBack(), "The event's filters are too long"},
		{"an outcome over 8 KiB", does("signup"), reaches(does("page_view", long)), "The outcome's filters are too long"},
	} {
		var invalid *InvalidEventError
		if _, err := s.Create(t.Context(), s.project, s.person, c.event, c.outcome); !errors.As(err, &invalid) || !strings.Contains(invalid.Message, c.says) {
			t.Errorf("%s: %v, want an InvalidEventError about %q", c.name, err, c.says)
		}
	}
	s.check(t, s.project)
}

func TestGoalsOfIdeas(t *testing.T) {
	s := newStore(t)
	goal := func(name string, event *commonv1.EventFilter) string {
		g, err := s.goals.Create(t.Context(), s.project, name, event)
		if err != nil {
			t.Fatal(err)
		}
		return g.ID
	}
	signup := goal("Sign up", does("signup", in("plan", "small", "large"), is("step", "2")))
	guide := goal("Guide", does("guide_opened"))

	idea := s.create(t, does("guide_opened"), reaches(does("signup", is("step", "2"), in("plan", "large", "small"))))
	if idea.GetGoalId() != guide || idea.GetOutcomeGoalId() != signup {
		t.Errorf("goals %q and %q, want %q and %q", idea.GetGoalId(), idea.GetOutcomeGoalId(), guide, signup)
	}
	// With other filters it's another event, for a goal and for the outcome.
	other := s.create(t, does("signup", is("step", "1")), reaches(does("signup")))
	if other.HasGoalId() || other.HasOutcomeGoalId() {
		t.Errorf("%v has a goal, want none", other)
	}
	s.check(t, s.project, other, idea)

	if err := s.goals.Delete(t.Context(), s.project, guide, 1); err != nil {
		t.Fatal(err)
	}
	idea.ClearGoalId()
	s.check(t, s.project, other, idea)
}

// A newer server's ideas must still list after a rollback, but one about an outcome that this server doesn't know can't be
// put into words.
func TestIdeasOfANewerServer(t *testing.T) {
	s := newStore(t)
	idea := s.create(t, does("guide_opened"), reaches(does("signup")))
	s.exec(t, `update ideas set event = event || '{"addedLater": 1}', outcome = outcome || '{"addedLater": 1}', test_time = now(),
		test = '{"verdict": "VERDICT_HOLDS_UP", "addedLater": 1}' where id = $1`, idea.GetId())
	unknown := s.create(t, does("guide_opened"), comesBack())
	s.exec(t, `update ideas set outcome = '{"addedLater": {}}' where id = $1`, unknown.GetId())
	idea.SetTest(ideasv1.IdeaTest_builder{Verdict: ideasv1.Verdict_VERDICT_HOLDS_UP.Enum()}.Build())
	s.check(t, s.project, idea)
	if _, err := s.Get(t.Context(), s.project, unknown.GetId()); !errors.Is(err, ErrNotFound) {
		t.Errorf("read the one whose outcome is unknown = %v, want ErrNotFound", err)
	}
}
