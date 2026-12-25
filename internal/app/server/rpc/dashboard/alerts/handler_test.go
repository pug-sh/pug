package alerts

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	alertsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/alerts/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/alerts/v1/alertsv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

type harness struct {
	pg           *pgxpool.Pool
	org, project string
	client       alertsv1connect.AlertsServiceClient
}

// newHarness serves the API over HTTP to whoever a request's caller header
// names, signed in to the harness's one project, for a deployment that sends
// only the traffic gap emails.
func newHarness(t *testing.T) *harness {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	h := &harness{pg: testutil.SetupPostgres(t).PgW, org: xid.New().String(), project: xid.New().String()}
	h.exec(t, "insert into orgs (id, display_name) values ($1, 'org')", h.org)
	h.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'project')", h.project, h.org)
	path, handler := alertsv1connect.NewAlertsServiceHandler(
		NewServer(corealerts.NewService(h.pg), corealerts.Kinds{TrafficGap: true}),
		connect.WithInterceptors(rpc.ErrorInterceptor(), validate.NewInterceptor(validate.WithoutErrorDetails())),
	)
	auth := authn.NewMiddleware(func(_ context.Context, r *http.Request) (any, error) {
		return &rpc.Principal{
			Customer: &dbread.Customer{ID: r.Header.Get("caller")},
			Project:  &dbread.Project{ID: h.project},
		}, nil
	})
	mux := http.NewServeMux()
	mux.Handle(path, auth.Wrap(handler))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	h.client = alertsv1connect.NewAlertsServiceClient(server.Client(), server.URL)
	return h
}

func (h *harness) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := h.pg.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// person adds someone to the org with role, or to no org when role is "".
func (h *harness) person(t *testing.T, name, role string) string {
	t.Helper()
	id := xid.New().String()
	h.exec(t, "insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, $2, $3, '', '')", id, name, name+"@example.com")
	if role != "" {
		h.exec(t, "insert into org_members (org_id, customer_id, role) values ($1, $2, $3)", h.org, id, role)
	}
	return id
}

func (h *harness) get(t *testing.T, caller string) (*alertsv1.GetSubscriptionResponse, error) {
	t.Helper()
	req := connect.NewRequest(&alertsv1.GetSubscriptionRequest{})
	req.Header().Set("caller", caller)
	res, err := h.client.GetSubscription(t.Context(), req)
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (h *harness) update(t *testing.T, caller string, msg *alertsv1.UpdateSubscriptionRequest) (*alertsv1.UpdateSubscriptionResponse, error) {
	t.Helper()
	req := connect.NewRequest(msg)
	req.Header().Set("caller", caller)
	res, err := h.client.UpdateSubscription(t.Context(), req)
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func choose(subscribed bool) *alertsv1.UpdateSubscriptionRequest {
	return alertsv1.UpdateSubscriptionRequest_builder{Subscribed: proto.Bool(subscribed)}.Build()
}

func (h *harness) want(t *testing.T, caller string, subscribed bool) {
	t.Helper()
	res, err := h.get(t, caller)
	if err != nil || res.GetSubscribed() != subscribed || !res.GetDeliveryEnabled() {
		t.Fatalf("GetSubscription = %v, %v, want subscribed %t and delivery_enabled", res, err, subscribed)
	}
}

func TestSubscriptionRoundTrip(t *testing.T) {
	h := newHarness(t)
	viewer, member := h.person(t, "vic", "ORG_ROLE_VIEWER"), h.person(t, "mel", "ORG_ROLE_MEMBER")
	h.want(t, viewer, false)
	h.want(t, member, true)

	for _, c := range []struct {
		caller string
		choice bool
	}{{viewer, true}, {member, false}} {
		if res, err := h.update(t, c.caller, choose(c.choice)); err != nil || res.GetSubscribed() != c.choice {
			t.Fatalf("UpdateSubscription(%t) = %v, %v", c.choice, res, err)
		}
	}
	h.want(t, viewer, true)
	h.want(t, member, false)
}

const (
	gap    = alertsv1.AlertKind_ALERT_KIND_TRAFFIC_GAP
	source = alertsv1.AlertKind_ALERT_KIND_TRAFFIC_SOURCE
	week   = alertsv1.AlertKind_ALERT_KIND_WEEK_SUMMARY
)

func chooseKind(kind alertsv1.AlertKind, subscribed bool) *alertsv1.UpdateSubscriptionRequest {
	return alertsv1.UpdateSubscriptionRequest_builder{
		Choice: alertsv1.AlertChoice_builder{Kind: kind.Enum(), Subscribed: proto.Bool(subscribed)}.Build(),
	}.Build()
}

// wantEach checks what GetSubscription says of each kind. Only the traffic gap
// emails are sent.
func (h *harness) wantEach(t *testing.T, caller string, gapOn, sourceOn, weekOn bool) {
	t.Helper()
	res, err := h.get(t, caller)
	if err != nil {
		t.Fatalf("GetSubscription: %v", err)
	}
	want := []*alertsv1.AlertSubscription{
		alertsv1.AlertSubscription_builder{Kind: gap.Enum(), Subscribed: proto.Bool(gapOn), DeliveryEnabled: proto.Bool(true)}.Build(),
		alertsv1.AlertSubscription_builder{Kind: source.Enum(), Subscribed: proto.Bool(sourceOn), DeliveryEnabled: proto.Bool(false)}.Build(),
		alertsv1.AlertSubscription_builder{Kind: week.Enum(), Subscribed: proto.Bool(weekOn), DeliveryEnabled: proto.Bool(false)}.Build(),
	}
	if diff := cmp.Diff(want, res.GetSubscriptions(), protocmp.Transform()); diff != "" {
		t.Fatalf("subscriptions (-want +got):\n%s", diff)
	}
}

func TestSubscriptionsOfEachKind(t *testing.T) {
	h := newHarness(t)
	h.wantEach(t, h.person(t, "mel", "ORG_ROLE_MEMBER"), true, true, false)
	h.wantEach(t, h.person(t, "vic", "ORG_ROLE_VIEWER"), false, false, false)
}

func TestUpdateChoosesOneKind(t *testing.T) {
	h := newHarness(t)
	member := h.person(t, "mel", "ORG_ROLE_MEMBER")
	for _, step := range []struct {
		kind                    alertsv1.AlertKind
		choice                  bool
		gapOn, sourceOn, weekOn bool // afterwards
	}{
		{source, false, true, false, false},
		{week, true, true, false, true},
		{gap, false, false, false, true},
		{source, true, false, true, true},
		{week, false, false, true, false},
	} {
		res, err := h.update(t, member, chooseKind(step.kind, step.choice))
		if err != nil || !res.HasSubscribed() || res.GetSubscribed() != step.choice {
			t.Fatalf("UpdateSubscription(%s, %t) = %v, %v", step.kind, step.choice, res, err)
		}
		h.wantEach(t, member, step.gapOn, step.sourceOn, step.weekOn)
	}
}

// An app from before there were kinds sends subscribed alone.
func TestAnOlderClientChoosesTheGapEmails(t *testing.T) {
	h := newHarness(t)
	member := h.person(t, "mel", "ORG_ROLE_MEMBER")
	if _, err := h.update(t, member, choose(false)); err != nil {
		t.Fatalf("UpdateSubscription: %v", err)
	}
	h.wantEach(t, member, false, true, false)
}

func TestUpdateSubscriptionTakesOneChoice(t *testing.T) {
	h := newHarness(t)
	member := h.person(t, "mel", "ORG_ROLE_MEMBER")
	both := chooseKind(source, false)
	both.SetSubscribed(false)
	noValue := alertsv1.UpdateSubscriptionRequest_builder{
		Choice: alertsv1.AlertChoice_builder{Kind: source.Enum()}.Build(),
	}.Build()
	for name, msg := range map[string]*alertsv1.UpdateSubscriptionRequest{
		"neither":  {},
		"both":     both,
		"kind 0":   chooseKind(alertsv1.AlertKind_ALERT_KIND_UNSPECIFIED, false),
		"kind 99":  chooseKind(99, false),
		"no value": noValue,
	} {
		if _, err := h.update(t, member, msg); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}
	h.wantEach(t, member, true, true, false)
}

func TestSubscriptionOfAnOutsider(t *testing.T) {
	h := newHarness(t)
	outsider := h.person(t, "out", "")
	_, getErr := h.get(t, outsider)
	_, updateErr := h.update(t, outsider, choose(true))
	for _, err := range []error{getErr, updateErr} {
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("an outsider got %v, want PermissionDenied", err)
		}
	}
	if err := subscriptionError(corealerts.ErrNotMember); !hasReason(err, apperr.ReasonOrgNotAMember) {
		t.Errorf("subscriptionError(ErrNotMember) = %v, want %s", err, apperr.ReasonOrgNotAMember)
	}
}

func hasReason(err error, reason apperr.Reason) bool {
	appErr, ok := errors.AsType[*apperr.Error](err)
	return ok && appErr.Reason() == reason
}

func TestSubscriptionNeedsProject(t *testing.T) {
	server := NewServer(nil, corealerts.Kinds{})
	for name, principal := range map[string]*rpc.Principal{
		"signed in, with no project": {Customer: &dbread.Customer{ID: "c"}},
		"an API key":                 {Project: &dbread.Project{ID: "p"}},
	} {
		ctx := authn.SetInfo(t.Context(), principal)
		_, getErr := server.GetSubscription(ctx, connect.NewRequest(&alertsv1.GetSubscriptionRequest{}))
		_, updateErr := server.UpdateSubscription(ctx, connect.NewRequest(choose(true)))
		for _, err := range []error{getErr, updateErr} {
			if !hasReason(err, apperr.ReasonUnauthenticated) {
				t.Errorf("%s: %v, want %s", name, err, apperr.ReasonUnauthenticated)
			}
		}
	}
}
