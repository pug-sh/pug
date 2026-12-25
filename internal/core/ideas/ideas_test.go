package ideas

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	withValue := in("$pathname", "/tour", "/guide")
	withValue.SetValue("")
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
		{"an empty value beside a list", does("page_view", short, withValue), signup, true},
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

	from9To10 := does("scrolled", filter("depth", commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN, "9", "10"))
	if got := s.create(t, from9To10, comesBack()); !proto.Equal(got.GetEvent(), from9To10) {
		t.Errorf("event %v, want its range from 9 to 10", got.GetEvent())
	}
}

func TestADeletedIdeaComesBack(t *testing.T) {
	s := newStore(t)
	signup := reaches(does("signup"))
	guide := s.create(t, does("guide_opened"), signup)
	s.exec(t, "update ideas set display_name = 'Guide', test = '{\"verdict\": \"VERDICT_NO_DIFFERENCE\"}', test_time = now() where id = $1", guide.GetId())
	guide.SetDisplayName("Guide")
	guide.SetTest(ideasv1.IdeaTest_builder{Verdict: ideasv1.Verdict_VERDICT_NO_DIFFERENCE.Enum()}.Build())
	s.check(t, s.project, guide)

	s.delete(t, guide)
	s.check(t, s.project)
	tour := s.create(t, does("tour_taken"), signup)
	if got := s.create(t, does("guide_opened"), signup); !proto.Equal(got, guide) {
		t.Errorf("written again = %v, want %v", got, guide)
	}
	s.check(t, s.project, tour, guide)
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
	other := s.create(t, does("tour_taken"), comesBack())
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
}
