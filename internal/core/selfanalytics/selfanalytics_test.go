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
	sub := f.newSubscription(org, day(4))
	second, others, period := f.newOrg(day(5)), f.newOrg(day(2)), time.Now().UTC()
	f.join(second, ada, admin, day(5))
	f.join(others, ada, member, day(6))
	f.exec("insert into self_analytics_members (project_id, org_id, customer_id, role) values ($1, $2, $3, $4)", f.project, others, ada, viewer)
	f.exec(`insert into org_invitations (id, org_id, email, inviter_id, status, token, expires_at, create_time)
		values ($1, $2, 'ada@example.com', $3, 'INVITATION_STATUS_ACCEPTED', 'token', $4, $4)`, newID(), others, ada, day(5))
	f.exec("insert into org_domains (id, org_id, domain, verification_token) values ($1, $2, 'corp.example', '')", newID(), org)
	f.newProject(org, day(6))
	f.exec("insert into annotations (id, project_id, origin, start_time, end_time, text, details, group_key) values ($1, $2, 'ORIGIN_TRAFFIC_GAP', $3, $4, 'Hi', '{}', 'project')",
		newID(), project, day(7), day(9))
	f.exec(`insert into mcp_grants (client_id, client_name, code_challenge, code_expires_at, code_hash, customer_id, id, redirect_uri, code_used_at, revoke_time)
		values ('', '', '', $1, '', $2, $3, '', $1, $1)`, day(8), ada, newID())
	f.exec("insert into billing_webhook_deliveries (provider, webhook_id, event_type, payload) values ('dodo', 'w', 'payment.succeeded', $1)",
		`{"data":{"payment_id":"pay","subscription_id":"`+sub+`","created_at":"2026-12-04T00:00:00Z","total_amount":100}}`)
	f.exec("insert into usage_periods (org_id, period_start, period_end, event_count) values ($1, $2, $3, 1000000)", org,
		time.Date(period.Year(), period.Month(), 1, 0, 0, 0, 0, time.UTC), time.Date(period.Year(), period.Month()+1, 1, 0, 0, 0, 0, time.UTC))

	s := f.service()
	s.ents = f.entitlements(true)
	s.ch = &watched{reader: insights.NewExecutor(ch), broken: project, before: func(ctx context.Context, _ string) {
		if end, ok := ctx.Deadline(); !ok || time.Until(end) > 2*time.Minute {
			t.Error("a slow ClickHouse can take up the job's 3 minutes, and nothing is sent")
		}
		if rows, _, _ := f.outbox(); rows != 15 {
			t.Errorf("ClickHouse is asked when %d events are stored, want it to come last, after 15", rows)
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
	want := []string{
		"first_insight_created", "free_events_used_up", "integration_connected", "integration_disconnected", "invite_accepted", "invite_sent", "payment_succeeded",
		"project_created", "project_went_quiet", "signup", "subscription_started", "workspace_created", "workspace_joined", "workspace_role_changed",
		"workspace_settings_updated",
	}
	if got := kinds(); !slices.Equal(got, want) {
		t.Errorf("after a pass with a step that failed, the queue has %v, want %v", got, want)
	}
	s.ch = insights.NewExecutor(ch)
	for range 2 {
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := kinds(), append([]string{"first_event_received"}, want...); !slices.Equal(got, want) {
		t.Errorf("the queue has %v, want %v", got, want)
	}

	f.newCustomer("bo@example.com", day(5))
	f.exec("update projects set deletion_time = now() where id = $1", f.project)
	if err := s.Pass(t.Context()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("the project that gets the events was deleted, and the pass says %v", err)
	}
	if rows, _, _ := f.outbox(); rows != 16 {
		t.Errorf("%d events are stored, want none for a deleted project", rows-16)
	}
}
