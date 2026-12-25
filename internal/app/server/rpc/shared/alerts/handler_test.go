package alerts

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	alertsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/alerts/v1"
	sharedalertsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/alerts/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/alerts/v1/sharedalertsv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

const (
	gap    = sharedalertsv1.AlertKind_ALERT_KIND_TRAFFIC_GAP
	source = sharedalertsv1.AlertKind_ALERT_KIND_TRAFFIC_SOURCE
	week   = sharedalertsv1.AlertKind_ALERT_KIND_WEEK_SUMMARY
)

// harness serves the API over HTTP, on one project, to the person whose id is in a request's caller header. Its server
// sends every kind of email but the one about a source.
type harness struct {
	pg           *pgxpool.Pool
	core         *corealerts.Service
	org, project string
	client       sharedalertsv1connect.AlertsServiceClient
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t).PgW
	h := &harness{pg: pg, core: corealerts.NewService(pg), org: xid.New().String(), project: xid.New().String()}
	h.exec(t, "insert into orgs (id, display_name) values ($1, 'org')", h.org)
	h.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'project')", h.project, h.org)
	path, handler := sharedalertsv1connect.NewAlertsServiceHandler(
		NewServer(h.core, corealerts.Kinds{TrafficGap: true, WeekSummary: true}),
		connect.WithInterceptors(rpc.ErrorInterceptor(), validate.NewInterceptor(validate.WithoutErrorDetails())),
	)
	auth := authn.NewMiddleware(func(ctx context.Context, r *http.Request) (any, error) {
		customer, err := dbread.New(pg).GetCustomerByID(ctx, r.Header.Get("caller"))
		return &rpc.Principal{Customer: &customer, Project: &dbread.Project{ID: h.project}}, err
	})
	mux := http.NewServeMux()
	mux.Handle(path, auth.Wrap(handler))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	h.client = sharedalertsv1connect.NewAlertsServiceClient(server.Client(), server.URL)
	return h
}

func (h *harness) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := h.pg.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// person adds someone to the org with role, or to no org when role is "".
func (h *harness) person(t *testing.T, role string, verified bool) string {
	t.Helper()
	id := xid.New().String()
	h.exec(t, `insert into customers (id, display_name, email, password_hash, picture_uri, email_verified_at)
		values ($1, 'Ada', $2, '', '', case when $3 then now() end)`, id, id+"@example.com", verified)
	if role != "" {
		h.exec(t, "insert into org_members (org_id, customer_id, role) values ($1, $2, $3)", h.org, id, role)
	}
	return id
}

func (h *harness) list(t *testing.T, caller string) ([]*sharedalertsv1.AlertSubscription, error) {
	t.Helper()
	req := connect.NewRequest(&sharedalertsv1.ListSubscriptionsRequest{})
	req.Header().Set("caller", caller)
	res, err := h.client.ListSubscriptions(t.Context(), req)
	if err != nil {
		return nil, err
	}
	return res.Msg.GetSubscriptions(), nil
}

func (h *harness) update(t *testing.T, caller string, msg *sharedalertsv1.UpdateSubscriptionRequest) (*sharedalertsv1.AlertSubscription, error) {
	t.Helper()
	req := connect.NewRequest(msg)
	req.Header().Set("caller", caller)
	res, err := h.client.UpdateSubscription(t.Context(), req)
	if err != nil {
		return nil, err
	}
	return res.Msg.GetSubscription(), nil
}

func choose(kind sharedalertsv1.AlertKind, on bool) *sharedalertsv1.UpdateSubscriptionRequest {
	return sharedalertsv1.UpdateSubscriptionRequest_builder{Kind: kind.Enum(), Subscribed: proto.Bool(on)}.Build()
}

func gets(kind sharedalertsv1.AlertKind, on bool) *sharedalertsv1.AlertSubscription {
	return sharedalertsv1.AlertSubscription_builder{Kind: kind.Enum(), Subscribed: proto.Bool(on)}.Build()
}

// hasReason reports whether err reached the client with reason.
func hasReason(err error, reason apperr.Reason) bool {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return false
	}
	for _, d := range ce.Details() {
		if v, err := d.Value(); err == nil {
			if info, ok := v.(*errdetails.ErrorInfo); ok {
				return info.GetReason() == string(reason)
			}
		}
	}
	return false
}

func TestListSubscriptions(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct {
		name, role    string
		verified      bool
		gapOn, weekOn bool
	}{
		{"a member", "ORG_ROLE_MEMBER", true, true, false},
		{"a viewer", "ORG_ROLE_VIEWER", true, false, false},
		{"a member whose address was never verified", "ORG_ROLE_MEMBER", false, false, false},
	} {
		got, err := h.list(t, h.person(t, c.role, c.verified))
		if err != nil {
			t.Fatalf("%s: ListSubscriptions: %v", c.name, err)
		}
		want := []*sharedalertsv1.AlertSubscription{gets(gap, c.gapOn), gets(week, c.weekOn)}
		if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
			t.Errorf("%s: subscriptions (-want +got):\n%s", c.name, diff)
		}
	}
}

// A choice is stored and read back, or refused and not stored. Without one, a member gets both alerts and a viewer gets
// nothing, so each case starts from what its change would alter.
func TestUpdateSubscription(t *testing.T) {
	h := newHarness(t)
	const member, viewer = "ORG_ROLE_MEMBER", "ORG_ROLE_VIEWER"
	for _, c := range []struct {
		name, role string
		verified   bool
		kind       sharedalertsv1.AlertKind
		on         bool
		refusal    apperr.Reason
		stored     corealerts.Kinds
	}{
		{"on", viewer, true, week, true, "", corealerts.Kinds{WeekSummary: true}},
		{"off", member, true, gap, false, "", corealerts.Kinds{TrafficSource: true}},
		{"on, though the server doesn't send it", viewer, true, source, true, apperr.ReasonAlertKindNotSent, corealerts.Kinds{}},
		{"off, though the server doesn't send it", member, true, source, false, "", corealerts.Kinds{TrafficGap: true}},
		{"on, for an address never verified", viewer, false, gap, true, apperr.ReasonEmailNotVerified, corealerts.Kinds{}},
		{"off, for an address never verified", member, false, gap, false, "", corealerts.Kinds{TrafficSource: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			caller := h.person(t, c.role, c.verified)
			got, err := h.update(t, caller, choose(c.kind, c.on))
			if c.refusal != "" {
				if connect.CodeOf(err) != connect.CodeFailedPrecondition || !hasReason(err, c.refusal) ||
					!strings.Contains(err.Error(), "nothing was changed") {
					t.Errorf("UpdateSubscription = %v, %v, want %s and that nothing was changed", got, err, c.refusal)
				}
			} else if diff := cmp.Diff(gets(c.kind, c.on), got, protocmp.Transform()); err != nil || diff != "" {
				t.Errorf("UpdateSubscription: %v (-want +got):\n%s", err, diff)
			}
			stored, err := h.core.Subscribed(t.Context(), caller, h.project)
			if err != nil || stored != c.stored {
				t.Errorf("stored = %+v, %v, want %+v", stored, err, c.stored)
			}
		})
	}
}

func TestSubscriptionsOfAnOutsider(t *testing.T) {
	h := newHarness(t)
	outsider := h.person(t, "", true)
	_, listErr := h.list(t, outsider)
	_, updateErr := h.update(t, outsider, choose(week, true))
	for call, err := range map[string]error{"ListSubscriptions": listErr, "UpdateSubscription": updateErr} {
		if connect.CodeOf(err) != connect.CodePermissionDenied || !hasReason(err, apperr.ReasonOrgNotAMember) {
			t.Errorf("%s = %v, want %s", call, err, apperr.ReasonOrgNotAMember)
		}
	}
}

func TestUpdateSubscriptionRules(t *testing.T) {
	h := newHarness(t)
	member := h.person(t, "ORG_ROLE_MEMBER", true)
	for name, msg := range map[string]*sharedalertsv1.UpdateSubscriptionRequest{
		"no kind":   sharedalertsv1.UpdateSubscriptionRequest_builder{Subscribed: proto.Bool(false)}.Build(),
		"kind 0":    choose(sharedalertsv1.AlertKind_ALERT_KIND_UNSPECIFIED, false),
		"kind 99":   choose(99, false),
		"no choice": sharedalertsv1.UpdateSubscriptionRequest_builder{Kind: gap.Enum()}.Build(),
	} {
		if _, err := h.update(t, member, msg); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}
}

// Assistants and the app name the same kinds alike, and the handler serves every one, in order.
func TestKindsMatchTheApps(t *testing.T) {
	ours, apps := sharedalertsv1.AlertKind(0).Descriptor().Values(), alertsv1.AlertKind(0).Descriptor().Values()
	if ours.Len() != apps.Len() || len(kinds) != ours.Len()-1 {
		t.Fatalf("assistants have %d kinds and the app %d, and the handler serves %d, want all but the first", ours.Len(), apps.Len(), len(kinds))
	}
	for i := range ours.Len() {
		if our, app := ours.Get(i), apps.Get(i); our.Name() != app.Name() || our.Number() != app.Number() {
			t.Errorf("kind %d is %s = %d for assistants and %s = %d in the app", i, our.Name(), our.Number(), app.Name(), app.Number())
		}
		if i > 0 && kinds[i-1].api.Number() != ours.Get(i).Number() {
			t.Errorf("the handler's kind %d is %s, want %s", i-1, kinds[i-1].api, ours.Get(i).Name())
		}
	}
}
