package selfanalytics

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestPass(t *testing.T) {
	f := newFixture(t)
	ch := testutil.SetupClickHouse(t).Conn
	ada := f.newCustomer("ada@example.com", day(1))
	org := f.newOrg(day(1))
	f.join(org, ada, admin, day(1))
	project, board := f.newProject(org, day(1)), newID()
	testutil.InsertEvents(t.Context(), t, ch, testutil.Event{
		EventID: uuid.NewString(), ProjectID: project, DistinctID: "visitor", Kind: "page_view", SessionID: uuid.NewString(), OccurTime: day(2), InsertTime: day(2),
	})
	f.exec("insert into dashboards (id, project_id, display_name) values ($1, $2, 'Board')", board, project)
	f.exec("insert into dashboard_tiles (id, dashboard_id, kind, insight_query, create_time) values ($1, $2, 1, '{}', $3)", newID(), board, day(3))
	f.newSubscription(org, day(4))

	s := f.service()
	s.ch = &watched{reader: insights.NewExecutor(ch), broken: project, before: func(ctx context.Context, _ string) {
		if end, ok := ctx.Deadline(); !ok || time.Until(end) > 2*time.Minute {
			t.Error("a slow ClickHouse can take up the job's 3 minutes, and nothing is sent")
		}
		if rows, _, _ := f.outbox(); rows != 3 {
			t.Errorf("ClickHouse is asked when %d events are stored, want it to come last, after 3", rows)
		}
	}}
	kinds := func() []string {
		var got []string
		for _, e := range f.queued() {
			if e.GetDistinctId() != ada {
				t.Errorf("%s is told of %s, want Ada", e.GetKind(), e.GetDistinctId())
			}
			got = append(got, e.GetKind())
		}
		slices.Sort(got)
		return got
	}
	if err := s.Pass(t.Context()); !errors.Is(err, errBroken) {
		t.Errorf("a step failed, and the pass says %v", err)
	}
	if got, want := kinds(), []string{"first_insight_created", "signup", "subscription_started"}; !slices.Equal(got, want) {
		t.Errorf("after a pass with a step that failed, the queue has %v, want %v", got, want)
	}
	s.ch = insights.NewExecutor(ch)
	for range 2 {
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := kinds(), []string{"first_event_received", "first_insight_created", "signup", "subscription_started"}; !slices.Equal(got, want) {
		t.Errorf("the queue has %v, want %v", got, want)
	}

	f.newCustomer("bo@example.com", day(5))
	f.exec("update projects set deletion_time = now() where id = $1", f.project)
	if err := s.Pass(t.Context()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("the project that gets the events was deleted, and the pass says %v", err)
	}
	if rows, _, _ := f.outbox(); rows != 4 {
		t.Errorf("%d events are stored, want none for a deleted project", rows-4)
	}
}
