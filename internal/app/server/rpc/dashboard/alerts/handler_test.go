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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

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
// names, signed in to the harness's one project.
func newHarness(t *testing.T) *harness {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	h := &harness{pg: testutil.SetupPostgres(t).PgW, org: xid.New().String(), project: xid.New().String()}
	h.exec(t, "insert into orgs (id, display_name) values ($1, 'org')", h.org)
	h.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'project')", h.project, h.org)
	path, handler := alertsv1connect.NewAlertsServiceHandler(
		NewServer(corealerts.NewService(h.pg), true),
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

func TestUpdateSubscriptionNeedsValue(t *testing.T) {
	h := newHarness(t)
	member := h.person(t, "mel", "ORG_ROLE_MEMBER")
	if _, err := h.update(t, member, &alertsv1.UpdateSubscriptionRequest{}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("UpdateSubscription with no choice: %v, want InvalidArgument", err)
	}
	h.want(t, member, true)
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
	server := NewServer(nil, true)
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
