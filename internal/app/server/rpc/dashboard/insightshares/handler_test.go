package insightshares

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/authz"
	coreinsightshares "github.com/pug-sh/pug/internal/core/insightshares"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsharesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/insightshares/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/insightshares/v1/insightsharesv1connect"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// office is the API as the app reaches it, for one project in Kolkata. A viewer and a member work there, and the demo's two
// accounts, whom somebody made admins.
type office struct {
	client  insightsharesv1connect.InsightSharesServiceClient
	pg      *pgxpool.Pool
	project string
	tokens  map[string]string // by person
}

func open(t *testing.T) *office {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	o := &office{pg: testutil.SetupPostgres(t).PgW, project: xid.New().String(), tokens: map[string]string{}}
	org, key := xid.New().String(), []byte("test key")
	o.exec(t, "insert into orgs (id, display_name) values ($1, 'org')", org)
	o.exec(t, "insert into projects (id, org_id, display_name, reporting_timezone) values ($1, $2, 'project', 'Asia/Kolkata')", o.project, org)
	for _, person := range []struct {
		name, email string
		role        coreorgs.Role
	}{
		{"viewer", "viewer@pug.example", coreorgs.RoleViewer},
		{"member", "member@pug.example", coreorgs.RoleMember},
		{"demo's user", coreauth.DemoUserEmail, coreorgs.RoleAdmin},
		{"demo's viewer", coreauth.DemoViewerEmail, coreorgs.RoleAdmin},
	} {
		id := xid.New().String()
		o.exec(t, "insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, '', $2, '', '')", id, person.email)
		o.exec(t, "insert into org_members (org_id, customer_id, role) values ($1, $2, $3)", org, id, person.role.String())
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
			Issuer: coreauth.Issuer, Subject: id, Audience: jwt.ClaimStrings{coreauth.Audience},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		}).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		o.tokens[person.name] = token
	}
	authorizer, err := authz.NewAuthorizer()
	if err != nil {
		t.Fatal(err)
	}
	otel, err := otelconnect.NewInterceptor()
	if err != nil {
		t.Fatal(err)
	}
	path, handler := insightsharesv1connect.NewInsightSharesServiceHandler(
		NewServer(coreinsightshares.NewService(o.pg)), rpc.HandlerOptions(otel, authorizer, coreorgs.NewService(o.pg, o.pg, nil)))
	mux := http.NewServeMux()
	mux.Handle(path, authn.NewMiddleware(rpc.WithJWTAuth(key, dbread.New(o.pg))).Wrap(handler))
	server := httptest.NewServer(rpc.WithCorrelationID(mux))
	t.Cleanup(server.Close)
	o.client = insightsharesv1connect.NewInsightSharesServiceClient(server.Client(), server.URL)
	return o
}

func (o *office) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := o.pg.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// ask makes a call as somebody who works on the project.
func ask[Req, Resp any](
	t *testing.T, o *office, person string, call func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error), msg *Req,
) (*Resp, error) {
	req := connect.NewRequest(msg)
	req.Header().Set("Authorization", "Bearer "+o.tokens[person])
	req.Header().Set(rpc.HeaderProjectID, o.project)
	resp, err := call(t.Context(), req)
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// signups is the request for a link to a small chart.
func signups() *insightsharesv1.CreateRequest {
	return insightsharesv1.CreateRequest_builder{
		DisplayName: proto.String("Signups"),
		Insight: dashboardsv1.InsightTileContent_builder{Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event:       commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build(),
				Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
			}.Build()},
		}.Build()}.Build(),
		Granularity:  insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		RollingRange: commonv1.RollingRange_ROLLING_RANGE_LAST_30_DAYS.Enum(),
	}.Build()
}

// wantRefusal checks what a refused call reaches the client with.
func wantRefusal(t *testing.T, what string, err error, code connect.Code, reason, message string) {
	t.Helper()
	refused, ok := errors.AsType[*connect.Error](err)
	if !ok {
		t.Errorf("%s: %v, want %v %s", what, err, code, reason)
		return
	}
	var got string
	for _, d := range refused.Details() {
		if v, err := d.Value(); err == nil {
			if info, ok := v.(*errdetails.ErrorInfo); ok {
				got = info.GetReason()
			}
		}
	}
	if refused.Code() != code || got != reason || refused.Message() != message {
		t.Errorf("%s: %v %s %q, want %v %s %q", what, refused.Code(), got, refused.Message(), code, reason, message)
	}
}

func TestALinkFromStartToEnd(t *testing.T) {
	o := open(t)
	created, err := ask(t, o, "member", o.client.Create, signups())
	if err != nil {
		t.Fatal(err)
	}
	want := created.GetInsightShare()
	if want.GetId() == "" || want.GetShareId() == "" || want.GetDisplayName() != "Signups" || want.GetCreatorDisplayName() != "member" || want.GetAllowDateChanges() || want.GetHasPassword() {
		t.Errorf("Create = %v, want the member's link with dates of its own and no password", created)
	}
	updated, err := ask(t, o, "member", o.client.Update, insightsharesv1.UpdateRequest_builder{
		Id: proto.String(want.GetId()), AllowDateChanges: proto.Bool(true), Password: proto.String("a password"),
	}.Build())
	want.SetAllowDateChanges(true)
	want.SetHasPassword(true)
	want.SetUpdateTime(updated.GetInsightShare().GetUpdateTime())
	if err != nil || !proto.Equal(updated.GetInsightShare(), want) {
		t.Errorf("Update = %v, %v, want %v", updated, err, want)
	}
	if listed, err := ask(t, o, "viewer", o.client.List, &insightsharesv1.ListRequest{}); err != nil ||
		!proto.Equal(listed, insightsharesv1.ListResponse_builder{InsightShares: []*insightsharesv1.InsightShare{want}}.Build()) {
		t.Errorf("List = %v, %v, want only %v", listed, err, want)
	}
	if _, err := ask(t, o, "member", o.client.Delete, insightsharesv1.DeleteRequest_builder{Id: proto.String(want.GetId())}.Build()); err != nil {
		t.Fatal(err)
	}
	if listed, err := ask(t, o, "viewer", o.client.List, &insightsharesv1.ListRequest{}); err != nil || len(listed.GetInsightShares()) != 0 {
		t.Errorf("List = %v, %v, want nothing", listed, err)
	}
}

// A link shows a chart to anybody who has it, so a viewer can't make one, nor anybody who opened the demo.
func TestOnlyMembersChangeLinks(t *testing.T) {
	o := open(t)
	created, err := ask(t, o, "member", o.client.Create, signups())
	if err != nil {
		t.Fatal(err)
	}
	id := proto.String(created.GetInsightShare().GetId())
	for _, person := range []string{"viewer", "demo's user", "demo's viewer"} {
		if listed, err := ask(t, o, person, o.client.List, &insightsharesv1.ListRequest{}); err != nil || len(listed.GetInsightShares()) != 1 {
			t.Errorf("the %s lists %v, %v, want the link", person, listed, err)
		}
		_, creating := ask(t, o, person, o.client.Create, signups())
		_, updating := ask(t, o, person, o.client.Update, insightsharesv1.UpdateRequest_builder{Id: id, AllowDateChanges: proto.Bool(true)}.Build())
		_, deleting := ask(t, o, person, o.client.Delete, insightsharesv1.DeleteRequest_builder{Id: id}.Build())
		for what, err := range map[string]error{"Create": creating, "Update": updating, "Delete": deleting} {
			wantRefusal(t, what+" by the "+person, err, connect.CodePermissionDenied, "ORG_ROLE_FORBIDDEN", "your role does not permit this action")
		}
	}
}

func TestLinkErrors(t *testing.T) {
	o := open(t)
	const missing = "This project has no such link."
	nowhere := proto.String(xid.New().String())
	_, err := ask(t, o, "member", o.client.Update, insightsharesv1.UpdateRequest_builder{Id: nowhere, DisplayName: proto.String("Gone")}.Build())
	wantRefusal(t, "renaming no link", err, connect.CodeNotFound, "INSIGHT_SHARE_NOT_FOUND", missing)
	_, err = ask(t, o, "member", o.client.Delete, insightsharesv1.DeleteRequest_builder{Id: nowhere}.Build())
	wantRefusal(t, "deleting no link", err, connect.CodeNotFound, "INSIGHT_SHARE_NOT_FOUND", missing)

	hidden := signups()
	event := proto.CloneOf(hidden.GetInsight().GetSpec().GetEvents()[0])
	event.SetHidden(true)
	hidden.GetInsight().GetSpec().SetEvents([]*insightsv1.EventQuery{hidden.GetInsight().GetSpec().GetEvents()[0], event})
	hidden.GetInsight().GetSpec().SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A / B")}.Build()})
	_, err = ask(t, o, "member", o.client.Create, hidden)
	wantRefusal(t, "a formula over a hidden event", err, connect.CodeInvalidArgument, "INVALID_INSIGHT_QUERY",
		`formula "A / B" reads event B, which is hidden, and its numbers would go along; show the event or take out the formula`)

	o.exec(t, `insert into insight_shares (id, project_id, share_token, display_name, insight_query, view_mode, granularity, rolling_range)
		select lpad(i::text, 20, '0'), $1, lpad(i::text, 64, '0'), 'Signups', '{}', '', 'GRANULARITY_DAY', 'ROLLING_RANGE_TODAY' from generate_series(1, 100) i`, o.project)
	_, err = ask(t, o, "member", o.client.Create, signups())
	wantRefusal(t, "a 101st link", err, connect.CodeFailedPrecondition, "INSIGHT_SHARE_LIMIT_REACHED",
		"This project already has 100 links to charts, the most it can have. Delete one to make room.")
}
