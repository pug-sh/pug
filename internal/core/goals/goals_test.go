package goals

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// store is a Service over a database with two projects of one org.
type store struct {
	*Service
	pg             *pgxpool.Pool
	project, other string
}

func newStore(t *testing.T) *store {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t).PgW
	s := &store{Service: NewService(pg, nil), pg: pg, project: xid.New().String(), other: xid.New().String()}
	org := xid.New().String()
	s.exec(t, "insert into orgs (id, display_name) values ($1, 'org')", org)
	s.exec(t, "insert into projects (id, org_id, display_name) values ($1, $3, 'project'), ($2, $3, 'other')", s.project, s.other, org)
	return s
}

func (s *store) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.pg.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (s *store) create(t *testing.T, name string, event *commonv1.EventFilter) Goal {
	t.Helper()
	g, err := s.Create(t.Context(), s.project, name, event)
	if err != nil {
		t.Fatalf("create %q: %v", name, err)
	}
	return g
}

// check fails unless the project's goals are want, in order.
func (s *store) check(t *testing.T, project string, want ...Goal) {
	t.Helper()
	got, err := s.List(t.Context(), project)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !slices.EqualFunc(got, want, same) {
		t.Errorf("goals = %v, want %v", got, want)
	}
}

func same(a, b Goal) bool {
	return a.ID == b.ID && a.DisplayName == b.DisplayName && a.Version == b.Version && proto.Equal(a.Event, b.Event)
}

// visited is a goal's event: a page view of one of paths.
func visited(paths ...string) *commonv1.EventFilter {
	return commonv1.EventFilter_builder{
		Kind: proto.String("page_view"),
		Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("$pathname"),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(),
			Values:   paths,
		}.Build()},
	}.Build()
}

func signup() *commonv1.EventFilter {
	return commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()
}

func TestGoals(t *testing.T) {
	s := newStore(t)
	contact := s.create(t, "  Contact ", visited("/contact", "/contact/"))
	pricing := s.create(t, "Pricing", visited("/pricing"))
	if contact.DisplayName != "Contact" || contact.Version != 1 || !proto.Equal(contact.Event, visited("/contact", "/contact/")) {
		t.Errorf("created %v, want Contact at version 1, with its event", contact)
	}
	s.check(t, s.project, contact, pricing)

	s.check(t, s.other)
	if _, err := s.Update(t.Context(), s.other, contact.ID, 1, "Mine", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("another project's update = %v, want ErrNotFound", err)
	}
	if err := s.Delete(t.Context(), s.other, contact.ID, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("another project's delete = %v, want ErrNotFound", err)
	}
	s.check(t, s.project, contact, pricing)

	s.exec(t, "delete from projects where id = $1", s.project)
	s.check(t, s.project)
}

func TestAtMostThree(t *testing.T) {
	s := newStore(t)
	errs := make([]error, 8)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { _, errs[i] = s.Create(t.Context(), s.project, fmt.Sprintf("Goal %d", i), signup()) })
	}
	wg.Wait()
	var saved, refused int
	for _, err := range errs {
		switch {
		case err == nil:
			saved++
		case errors.Is(err, ErrLimit):
			refused++
		default:
			t.Errorf("create: %v", err)
		}
	}
	if saved != 3 || refused != 5 {
		t.Errorf("%d saved and %d refused for the limit, want 3 and 5", saved, refused)
	}
	if got, err := s.List(t.Context(), s.project); err != nil || len(got) != 3 {
		t.Errorf("list = %v, %v, want 3 goals", got, err)
	}
}

// A create sent again must read as a goal that is already there, not as one too many.
func TestNameTaken(t *testing.T) {
	s := newStore(t)
	a, b, c := s.create(t, "Sign up", signup()), s.create(t, "Pricing", visited("/pricing")), s.create(t, "Contact", visited("/contact"))
	if _, err := s.Create(t.Context(), s.project, " Sign up", signup()); !errors.Is(err, ErrNameTaken) {
		t.Errorf("creating Sign up again = %v, want ErrNameTaken", err)
	}
	if _, err := s.Update(t.Context(), s.project, b.ID, 1, "Contact ", nil); !errors.Is(err, ErrNameTaken) {
		t.Errorf("renaming Pricing to Contact = %v, want ErrNameTaken", err)
	}
	s.check(t, s.project, a, b, c)
}

func TestUpdateAndDelete(t *testing.T) {
	s := newStore(t)
	g := s.create(t, "Contact", visited("/contact"))

	renamed, err := s.Update(t.Context(), s.project, g.ID, 1, " Get in touch ", nil)
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if want := (Goal{ID: g.ID, DisplayName: "Get in touch", Event: visited("/contact"), Version: 2}); !same(renamed, want) {
		t.Errorf("renamed = %v, want %v", renamed, want)
	}
	if _, err := s.Update(t.Context(), s.project, g.ID, 1, "Get in touch", nil); !errors.Is(err, ErrChanged) {
		t.Errorf("the same update again = %v, want ErrChanged", err)
	}
	moved, err := s.Update(t.Context(), s.project, g.ID, 2, "", signup())
	if err != nil {
		t.Fatalf("change the event: %v", err)
	}
	if want := (Goal{ID: g.ID, DisplayName: "Get in touch", Event: signup(), Version: 3}); !same(moved, want) {
		t.Errorf("with another event = %v, want %v", moved, want)
	}
	s.check(t, s.project, moved)

	if err := s.Delete(t.Context(), s.project, g.ID, 2); !errors.Is(err, ErrChanged) {
		t.Errorf("delete at an old version = %v, want ErrChanged", err)
	}
	if err := s.Delete(t.Context(), s.project, g.ID, 3); err != nil {
		t.Errorf("delete: %v", err)
	}
	s.check(t, s.project)
	if err := s.Delete(t.Context(), s.project, g.ID, 3); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete again = %v, want ErrNotFound", err)
	}
}

func TestEventsNotStored(t *testing.T) {
	s := newStore(t)
	g := s.create(t, "Contact", visited("/contact"))
	for _, c := range []struct {
		name  string
		event *commonv1.EventFilter
	}{
		{"a NUL", visited("/con\x00tact")},
		{"over 8 KiB", visited(strings.Repeat("a", 8<<10))},
	} {
		var invalid *InvalidEventError
		if _, err := s.Create(t.Context(), s.project, c.name, c.event); !errors.As(err, &invalid) || invalid.Message == "" {
			t.Errorf("create with %s = %v, want an InvalidEventError with a message", c.name, err)
		}
		if _, err := s.Update(t.Context(), s.project, g.ID, 1, "", c.event); !errors.As(err, &invalid) || invalid.Message == "" {
			t.Errorf("update to %s = %v, want an InvalidEventError with a message", c.name, err)
		}
	}
	s.check(t, s.project, g)
}

// A newer server's goal must still list after a rollback, or every goal of the project would be gone with it.
func TestListDropsUnknownFields(t *testing.T) {
	s := newStore(t)
	g := s.create(t, "Sign up", signup())
	s.exec(t, `update goals set event = event || '{"addedLater": 1}' where id = $1`, g.ID)
	s.check(t, s.project, g)
}
