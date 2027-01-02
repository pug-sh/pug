package endpoints

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/authz"
	corebilling "github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	coreendpoints "github.com/pug-sh/pug/internal/core/endpoints"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	coreprojects "github.com/pug-sh/pug/internal/core/projects"
	endpointsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/endpoints/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/endpoints/v1/endpointsv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// office is the API as the app reaches it, for one shop. A viewer, a member and an admin work there, and the demo's two
// accounts, whom somebody made admins.
type office struct {
	client         endpointsv1connect.EndpointsServiceClient
	service        *coreendpoints.Service
	pg             *pgxpool.Pool
	org            string
	project, other string            // the shop, and another project of its org
	tokens         map[string]string // by person
	lastPass       func() (time.Time, error)
	names          bool // whether names can be entered
	needsPlan      bool // whether that takes a plan that the org doesn't have
}

// runsNames are the settings of a server that runs names.
var runsNames = coreendpoints.Config{NamesDomain: "names.example.net", NamesZoneID: "zone", NamesToken: "token"}

func open(t *testing.T) *office { return openWith(t, coreendpoints.Config{}, corebilling.Config{}) }

func openWith(t *testing.T, cfg coreendpoints.Config, billing corebilling.Config) *office {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres and Redis")
	}
	o := &office{
		pg: testutil.SetupPostgres(t).PgW, org: xid.New().String(), project: xid.New().String(), other: xid.New().String(), tokens: map[string]string{},
		lastPass: func() (time.Time, error) { return time.Time{}, nil }, names: cfg.NamesDomain != "",
	}
	key := []byte("test key")
	o.exec(t, "insert into orgs (id, display_name) values ($1, 'Acme')", o.org)
	o.exec(t, "insert into projects (id, org_id, display_name) values ($1, $3, 'Shop'), ($2, $3, 'Blog')", o.project, o.other, o.org)
	for _, person := range []struct {
		name, email string
		role        coreorgs.Role
	}{
		{"viewer", "viewer@example.com", coreorgs.RoleViewer},
		{"member", "member@example.com", coreorgs.RoleMember},
		{"admin", "admin@example.com", coreorgs.RoleAdmin},
		{"demo's user", coreauth.DemoUserEmail, coreorgs.RoleAdmin},
		{"demo's viewer", coreauth.DemoViewerEmail, coreorgs.RoleAdmin},
	} {
		id := xid.New().String()
		o.exec(t, "insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, '', $2, '', '')", id, person.email)
		o.exec(t, "insert into org_members (org_id, customer_id, role) values ($1, $2, $3)", o.org, id, person.role.String())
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
	redis := testutil.SetupRedis(t).Client
	repo := coreprojects.NewRepo(dbread.New(o.pg), redis)
	prover, err := coreendpoints.NewProver(key)
	if err != nil {
		t.Fatal(err)
	}
	checker, err := coreendpoints.NewChecker(prover, cfg)
	if err != nil {
		t.Fatal(err)
	}
	o.service = coreendpoints.NewService(o.pg, redis, coreprojects.NewService(o.pg, o.pg, repo), checker)
	entitlements, err := entitlement.NewService(o.pg, o.pg, billing)
	if err != nil {
		t.Fatal(err)
	}
	path, handler := endpointsv1connect.NewEndpointsServiceHandler(
		NewServer(o.service, entitlements, func(context.Context) (time.Time, error) { return o.lastPass() }), rpc.HandlerOptions(otel, authorizer, coreorgs.NewService(o.pg, o.pg, nil)))
	mux := http.NewServeMux()
	mux.Handle(path, authn.NewMiddleware(rpc.WithJWTAuth(key, dbread.New(o.pg))).Wrap(handler))
	server := httptest.NewServer(rpc.WithCorrelationID(mux))
	t.Cleanup(server.Close)
	o.client = endpointsv1connect.NewEndpointsServiceClient(server.Client(), server.URL)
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
	t *testing.T, o *office, person, project string, call func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error), msg *Req,
) (*Resp, error) {
	req := connect.NewRequest(msg)
	req.Header().Set("Authorization", "Bearer "+o.tokens[person])
	req.Header().Set(rpc.HeaderProjectID, project)
	resp, err := call(t.Context(), req)
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func (o *office) create(t *testing.T, person, address string) (*endpointsv1.Endpoint, error) {
	resp, err := ask(t, o, person, o.project, o.client.Create, endpointsv1.CreateRequest_builder{Address: proto.String(address)}.Build())
	return resp.GetEndpoint(), err
}

func (o *office) createName(t *testing.T, person, name string) (*endpointsv1.Endpoint, error) {
	resp, err := ask(t, o, person, o.project, o.client.Create, endpointsv1.CreateRequest_builder{
		Address: proto.String(name), Kind: endpointsv1.EndpointKind_ENDPOINT_KIND_NAME.Enum(),
	}.Build())
	return resp.GetEndpoint(), err
}

func (o *office) delete(t *testing.T, person, project, id string) error {
	_, err := ask(t, o, person, project, o.client.Delete, endpointsv1.DeleteRequest_builder{Id: proto.String(id)}.Build())
	return err
}

func (o *office) check(t *testing.T, person, project, id string) (*endpointsv1.Endpoint, error) {
	resp, err := ask(t, o, person, project, o.client.Check, endpointsv1.CheckRequest_builder{Id: proto.String(id)}.Build())
	return resp.GetEndpoint(), err
}

// wantList checks what somebody sees of the shop.
func (o *office) wantList(t *testing.T, person string, unlisted bool, want ...*endpointsv1.Endpoint) {
	t.Helper()
	got, err := ask(t, o, person, o.project, o.client.List, &endpointsv1.ListRequest{})
	wanted := endpointsv1.ListResponse_builder{
		Endpoints: want, UnlistedProxy: proto.Bool(unlisted), RegularChecks: proto.Bool(false), NamesEnabled: proto.Bool(o.names),
		NamesNeedPlan: proto.Bool(o.needsPlan),
	}.Build()
	if err != nil || !proto.Equal(got, wanted) {
		t.Errorf("the %s lists %v, %v; want %v", person, got, err, wanted)
	}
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

// Settings promises an email only where somebody runs the job that sends it.
func TestListSaysWhetherPugCallsByItself(t *testing.T) {
	o := open(t)
	for name, tc := range map[string]struct {
		last time.Time
		want bool
	}{
		"never":                 {time.Time{}, false},
		"a moment ago":          {time.Now(), true},
		"most of an hour ago":   {time.Now().Add(-55 * time.Minute), true},
		"more than an hour ago": {time.Now().Add(-65 * time.Minute), false},
	} {
		o.lastPass = func() (time.Time, error) { return tc.last, nil }
		if got, err := ask(t, o, "viewer", o.project, o.client.List, &endpointsv1.ListRequest{}); err != nil || got.GetRegularChecks() != tc.want {
			t.Errorf("the job ran %s: List = %v, %v, want regular_checks = %t", name, got, err, tc.want)
		}
	}
	o.lastPass = func() (time.Time, error) { return time.Time{}, errors.New("no Postgres here") }
	_, err := ask(t, o, "viewer", o.project, o.client.List, &endpointsv1.ListRequest{})
	wantRefusal(t, "List without the job's state", err, connect.CodeInternal, "INTERNAL", "internal error")
}

func TestAProxyFromStartToEnd(t *testing.T) {
	o := open(t)
	o.wantList(t, "viewer", false)
	created, err := o.create(t, "admin", " https://WWW.Example.com/data/ ")
	if err != nil {
		t.Fatal(err)
	}
	want := endpointsv1.Endpoint_builder{
		Id: proto.String(created.GetId()), Address: proto.String("www.example.com/data"), Kind: endpointsv1.EndpointKind_ENDPOINT_KIND_PROXY.Enum(),
		State: endpointsv1.EndpointState_ENDPOINT_STATE_WAITING.Enum(), CreateTime: created.GetCreateTime(),
	}.Build()
	if created.GetId() == "" || time.Since(created.GetCreateTime().AsTime()).Abs() > time.Minute || !proto.Equal(created, want) {
		t.Errorf("Create = %v, want %v, made just now", created, want)
	}
	o.wantList(t, "viewer", false, want)

	o.service.EventsCame(t.Context(), &dbread.Project{ID: o.project}, "www.example.com/data", "cloudflare/1")
	listed, err := ask(t, o, "viewer", o.project, o.client.List, &endpointsv1.ListRequest{})
	if err != nil || len(listed.GetEndpoints()) != 1 || time.Since(listed.GetEndpoints()[0].GetEventTime().AsTime()).Abs() > 2*time.Minute {
		t.Fatalf("List = %v, %v; want the proxy with an event just now", listed, err)
	}
	want.SetState(endpointsv1.EndpointState_ENDPOINT_STATE_WORKING)
	want.SetProxy("cloudflare/1")
	want.SetEventTime(listed.GetEndpoints()[0].GetEventTime())
	o.wantList(t, "viewer", false, want)

	if err := o.delete(t, "admin", o.project, created.GetId()); err != nil {
		t.Fatal(err)
	}
	o.wantList(t, "viewer", false)
}

// None of this asks Cloudflare, which would be the real one: it hears of a name only from a check.
func TestANameFromStartToEnd(t *testing.T) {
	o := openWith(t, runsNames, corebilling.Config{})
	o.wantList(t, "viewer", false)
	created, err := o.createName(t, "admin", " https://Data.Example.com/ ")
	if err != nil {
		t.Fatal(err)
	}
	want := endpointsv1.Endpoint_builder{
		Id: proto.String(created.GetId()), Address: proto.String("data.example.com"), Kind: endpointsv1.EndpointKind_ENDPOINT_KIND_NAME.Enum(),
		Target: proto.String(created.GetTarget()), State: endpointsv1.EndpointState_ENDPOINT_STATE_WAITING.Enum(), CreateTime: created.GetCreateTime(),
	}.Build()
	if !strings.HasSuffix(created.GetTarget(), ".names.example.net") || !proto.Equal(created, want) {
		t.Errorf("Create = %v, want %v with a target below names.example.net", created, want)
	}
	o.wantList(t, "viewer", false, want)

	failed := time.Now().Add(-time.Minute).Truncate(time.Second)
	found := func(problem, target string) {
		o.exec(t, "update endpoints set problem = $2, found_target = $3, problem_time = $4, problem_count = 1 where id = $1", created.GetId(), problem, target, failed)
	}
	found("other_target", "shops.example.net")
	want.SetProblem(endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_OTHER_TARGET)
	want.SetFoundTarget("shops.example.net")
	want.SetProblemTime(timestamppb.New(failed))
	o.wantList(t, "viewer", false, want)

	found("certificate", "")
	want.SetState(endpointsv1.EndpointState_ENDPOINT_STATE_SECURING)
	want.SetProblem(endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_CERTIFICATE)
	want.ClearFoundTarget()
	o.wantList(t, "viewer", false, want)

	if err := o.delete(t, "admin", o.project, created.GetId()); err != nil {
		t.Fatal(err)
	}
	o.wantList(t, "viewer", false)
}

func TestNameErrors(t *testing.T) {
	_, err := open(t).createName(t, "admin", "data.example.com")
	wantRefusal(t, "a name on a server without them", err, connect.CodeInvalidArgument, "ENDPOINT_ADDRESS_INVALID",
		"This server runs no names on your domain. Enter the address of a proxy instead, such as www.example.com/data.")

	o := openWith(t, runsNames, corebilling.Config{})
	_, err = o.createName(t, "admin", "example.com")
	wantRefusal(t, "the domain itself", err, connect.CodeInvalidArgument, "ENDPOINT_ADDRESS_INVALID",
		"Enter a name below your domain, without a path, such as data.example.com. It can't be one where your site is, such as www.example.com.")
	o.exec(t, `insert into endpoints (id, project_id, kind, address, target)
		select lpad(i::text, 20, '0'), $1, 'name', 'n' || i || '.example.com', i || '.names.example.net' from generate_series(1, 10) i`, o.other)
	_, err = o.createName(t, "admin", "data.example.com")
	wantRefusal(t, "an 11th", err, connect.CodeFailedPrecondition, "ENDPOINT_LIMIT_REACHED",
		"Your organization already has 10 names, the most it can have. Delete one to make room.")
	if _, err = o.createName(t, "admin", "n1.example.com"); err != nil {
		t.Errorf("a name that another project has: %v", err)
	}
	_, err = o.createName(t, "admin", "n1.example.com")
	wantRefusal(t, "the same again", err, connect.CodeAlreadyExists, "ENDPOINT_TAKEN", "This project already has an endpoint at this address.")
}

const needsPlan = "Names on your own domain come with a paid plan. You can get one in Settings, under Usage & billing."

// Only adding a name takes a plan. What is there goes on when the plan ends, or the customer's site would lose its events.
func TestAddingANameTakesAPlan(t *testing.T) {
	o := openWith(t, runsNames, corebilling.Config{Enabled: true})
	o.needsPlan = true
	o.wantList(t, "viewer", false)
	for _, address := range []string{"data.example.com", "not a name"} { // the plan first, before anybody corrects a name for nothing
		_, err := o.createName(t, "admin", address)
		wantRefusal(t, address+" without a plan", err, connect.CodeFailedPrecondition, "ENDPOINT_NAME_NEEDS_PLAN", needsPlan)
	}
	proxy, err := o.create(t, "admin", "www.example.com/data")
	if err != nil {
		t.Errorf("a proxy without a plan: %v", err)
	}
	o.wantList(t, "viewer", false, proxy)

	o.exec(t, `insert into billing_subscriptions (currency, id, org_id, plan_slug, price_cents, provider, provider_customer_id,
		provider_status, provider_sub_id, provider_updated_at, status)
		values ('USD', $1, $2, $3, 0, 'dodo', 'cus', 'active', 'sub', now(), 'active')`, xid.New().String(), o.org, entitlement.SlugUsage)
	o.needsPlan = false
	o.wantList(t, "viewer", false, proxy)
	name, err := o.createName(t, "admin", "data.example.com")
	if err != nil {
		t.Fatalf("a name with a plan: %v", err)
	}

	o.exec(t, "update billing_subscriptions set status = 'cancelled' where org_id = $1", o.org)
	o.needsPlan = true
	o.wantList(t, "viewer", false, name, proxy)
	_, err = o.createName(t, "admin", "shop.example.com")
	wantRefusal(t, "another name after the plan ended", err, connect.CodeFailedPrecondition, "ENDPOINT_NAME_NEEDS_PLAN", needsPlan)
	o.exec(t, "update endpoints set check_time = now() + interval '1 hour' where id = $1", name.GetId()) // so that no name server is asked
	if got, err := o.check(t, "admin", o.project, name.GetId()); err != nil || !proto.Equal(got, name) {
		t.Errorf("checking a name after the plan ended: %v, %v; want %v", got, err, name)
	}
	if err := o.delete(t, "admin", o.project, name.GetId()); err != nil {
		t.Errorf("removing a name after the plan ended: %v", err)
	}
	o.wantList(t, "viewer", false, proxy)
}

// A server that runs no names has none to sell.
func TestNoPlanBringsNamesToAServerWithoutThem(t *testing.T) {
	o := openWith(t, coreendpoints.Config{}, corebilling.Config{Enabled: true})
	o.wantList(t, "viewer", false)
	_, err := o.createName(t, "admin", "data.example.com")
	wantRefusal(t, "a name on a server without them", err, connect.CodeInvalidArgument, "ENDPOINT_ADDRESS_INVALID",
		"This server runs no names on your domain. Enter the address of a proxy instead, such as www.example.com/data.")
}

// Whether a name takes a plan is never guessed.
func TestNamesWaitForTheEntitlement(t *testing.T) {
	o := openWith(t, runsNames, corebilling.Config{Enabled: true})
	o.exec(t, "drop table billing_subscriptions cascade")
	_, err := ask(t, o, "viewer", o.project, o.client.List, &endpointsv1.ListRequest{})
	wantRefusal(t, "List without the entitlement", err, connect.CodeInternal, "INTERNAL", "internal error")
	_, err = o.createName(t, "admin", "data.example.com")
	wantRefusal(t, "a name without the entitlement", err, connect.CodeInternal, "INTERNAL", "internal error")
}

// The entitlement comes from the replica, which may not have an org yet that somebody has just made.
func TestAnOrgThatTheReplicaLacks(t *testing.T) {
	refused, ok := errors.AsType[*apperr.Error](endpointError(entitlement.ErrOrgNotFound))
	if !ok || refused.Code() != connect.CodeNotFound || refused.Reason() != apperr.ReasonOrgNotFound {
		t.Errorf("an org that isn't there: %v, want NOT_FOUND %s", refused, apperr.ReasonOrgNotFound)
	}
}

func TestUnlistedProxy(t *testing.T) {
	o := open(t)
	o.service.UnlistedCame(t.Context(), o.project)
	o.wantList(t, "viewer", true)
	created, err := o.create(t, "admin", "www.example.com/data")
	if err != nil {
		t.Fatal(err)
	}
	o.wantList(t, "viewer", false, created)
}

// An entry decides whether Pug believes what a proxy says about a visitor, so only an admin makes one, and nobody who opened
// the demo.
func TestOnlyAdminsChangeEndpoints(t *testing.T) {
	o := open(t)
	created, err := o.create(t, "admin", "www.example.com/data")
	if err != nil {
		t.Fatal(err)
	}
	for _, person := range []string{"viewer", "member", "demo's user", "demo's viewer"} {
		_, creating := o.create(t, person, "shop.example.com/data")
		_, checking := o.check(t, person, o.project, created.GetId())
		for what, err := range map[string]error{"Create": creating, "Check": checking, "Delete": o.delete(t, person, o.project, created.GetId())} {
			wantRefusal(t, what+" by the "+person, err, connect.CodePermissionDenied, "ORG_ROLE_FORBIDDEN", "your role does not permit this action")
		}
		o.wantList(t, person, false, created)
	}
}

func TestEndpointErrors(t *testing.T) {
	o := open(t)
	created, err := o.create(t, "admin", "www.example.com/data")
	if err != nil {
		t.Fatal(err)
	}
	const missing = "This project has no such endpoint."
	wantRefusal(t, "deleting none", o.delete(t, "admin", o.project, xid.New().String()), connect.CodeNotFound, "ENDPOINT_NOT_FOUND", missing)
	wantRefusal(t, "deleting another project's", o.delete(t, "admin", o.other, created.GetId()), connect.CodeNotFound, "ENDPOINT_NOT_FOUND", missing)
	_, err = o.check(t, "admin", o.project, xid.New().String())
	wantRefusal(t, "checking none", err, connect.CodeNotFound, "ENDPOINT_NOT_FOUND", missing)
	_, err = o.check(t, "admin", o.other, created.GetId())
	wantRefusal(t, "checking another project's", err, connect.CodeNotFound, "ENDPOINT_NOT_FOUND", missing)
	_, err = o.create(t, "admin", "example.com")
	wantRefusal(t, "a proxy for a whole site", err, connect.CodeInvalidArgument, "ENDPOINT_ADDRESS_INVALID",
		"Enter the address where the proxy runs, with its path, such as www.example.com/data. It has to answer over https.")
	_, err = o.create(t, "admin", "https://www.example.com/data/")
	wantRefusal(t, "the same again", err, connect.CodeAlreadyExists, "ENDPOINT_TAKEN", "This project already has an endpoint at this address.")

	o.exec(t, `insert into endpoints (id, project_id, kind, address)
		select lpad(i::text, 20, '0'), $1, 'proxy', 'www.example.com/' || i from generate_series(2, 20) i`, o.project)
	_, err = o.create(t, "admin", "shop.example.com/data")
	wantRefusal(t, "a 21st", err, connect.CodeFailedPrecondition, "ENDPOINT_LIMIT_REACHED",
		"This project already has 20 proxies, the most it can have. Delete one to make room.")
	o.wantUnchanged(t, created)
}

// wantUnchanged checks that the refusals above changed nothing.
func (o *office) wantUnchanged(t *testing.T, first *endpointsv1.Endpoint) {
	t.Helper()
	listed, err := ask(t, o, "viewer", o.project, o.client.List, &endpointsv1.ListRequest{})
	if err != nil || len(listed.GetEndpoints()) != 20 {
		t.Fatalf("List = %d endpoints, %v; want 20", len(listed.GetEndpoints()), err)
	}
	if last := listed.GetEndpoints()[19]; !proto.Equal(last, first) {
		t.Errorf("the last is %v, want %v", last, first)
	}
}

// Pug stays out of private networks, so nobody answers there.
func TestCheck(t *testing.T) {
	o := open(t)
	const id = "00000000000000000001"
	o.exec(t, "insert into endpoints (id, project_id, kind, address) values ($1, $2, 'proxy', '127.0.0.1:1/data')", id, o.project)
	got, err := o.check(t, "admin", o.project, id)
	if err != nil {
		t.Fatal(err)
	}
	want := endpointsv1.Endpoint_builder{
		Id: proto.String(id), Address: proto.String("127.0.0.1:1/data"), Kind: endpointsv1.EndpointKind_ENDPOINT_KIND_PROXY.Enum(),
		State:   endpointsv1.EndpointState_ENDPOINT_STATE_WAITING.Enum(),
		Problem: endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_UNREACHABLE.Enum(), ProblemTime: got.GetProblemTime(), CreateTime: got.GetCreateTime(),
	}.Build()
	if time.Since(got.GetProblemTime().AsTime()).Abs() > time.Minute || !proto.Equal(got, want) {
		t.Errorf("Check = %v, want %v, found just now", got, want)
	}
	o.wantList(t, "viewer", false, want)
}

func TestEncode(t *testing.T) {
	now := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)
	created, failed, event := now.Add(-48*time.Hour), now.Add(-time.Hour), now.Add(-2*time.Hour)
	got := encode(coreendpoints.Endpoint{
		ID: "an ID", Address: "www.example.com/data", Proxy: "cloudflare/1", CreateTime: created, EventTime: event,
		AnswerTime: event, CheckTime: now, Problem: coreendpoints.ProblemOtherAnswer, ProblemTime: failed, ProblemCount: 3,
	}, now)
	want := endpointsv1.Endpoint_builder{
		Id: proto.String("an ID"), Address: proto.String("www.example.com/data"), Proxy: proto.String("cloudflare/1"),
		Kind:        endpointsv1.EndpointKind_ENDPOINT_KIND_PROXY.Enum(),
		State:       endpointsv1.EndpointState_ENDPOINT_STATE_BROKEN.Enum(),
		Problem:     endpointsv1.EndpointProblem_ENDPOINT_PROBLEM_OTHER_ANSWER.Enum(),
		ProblemTime: timestamppb.New(failed), EventTime: timestamppb.New(event), CreateTime: timestamppb.New(created),
	}.Build()
	if !proto.Equal(got, want) {
		t.Errorf("encode = %v, want %v", got, want)
	}
}

// Each state and problem that the contract names has one of ours, and each of ours has a name.
func TestStatesAndProblemsHaveNames(t *testing.T) {
	for state := coreendpoints.Waiting; state <= coreendpoints.Securing; state++ {
		if states[state] == endpointsv1.EndpointState_ENDPOINT_STATE_UNSPECIFIED {
			t.Errorf("state %d has no name", state)
		}
	}
	names := map[string]bool{}
	for _, name := range states {
		names[name.String()] = true
	}
	for _, name := range problems {
		names[name.String()] = true
	}
	delete(names, "ENDPOINT_STATE_UNSPECIFIED")
	delete(names, "ENDPOINT_PROBLEM_UNSPECIFIED")
	inContract := endpointsv1.EndpointState(0).Descriptor().Values().Len() + endpointsv1.EndpointProblem(0).Descriptor().Values().Len() - 2
	if len(names) != inContract {
		t.Errorf("%d names in use, want each of the %d in the contract: %v", len(names), inContract, names)
	}
}

func TestRequestRules(t *testing.T) {
	id := xid.New().String()
	for name, tc := range map[string]struct {
		msg proto.Message
		ok  bool
	}{
		"an address":        {endpointsv1.CreateRequest_builder{Address: proto.String("www.example.com/data")}.Build(), true},
		"no address":        {&endpointsv1.CreateRequest{}, false},
		"an address of 500": {endpointsv1.CreateRequest_builder{Address: proto.String(strings.Repeat("x", 500))}.Build(), true},
		"an address of 501": {endpointsv1.CreateRequest_builder{Address: proto.String(strings.Repeat("x", 501))}.Build(), false},
		"a name": {endpointsv1.CreateRequest_builder{
			Address: proto.String("data.example.com"), Kind: endpointsv1.EndpointKind_ENDPOINT_KIND_NAME.Enum(),
		}.Build(), true},
		"a kind that nobody knows": {endpointsv1.CreateRequest_builder{
			Address: proto.String("data.example.com"), Kind: endpointsv1.EndpointKind(3).Enum(),
		}.Build(), false},
		"an ID":                   {endpointsv1.DeleteRequest_builder{Id: proto.String(id)}.Build(), true},
		"no ID":                   {&endpointsv1.DeleteRequest{}, false},
		"an ID that can't be one": {endpointsv1.DeleteRequest_builder{Id: proto.String(id + "x")}.Build(), false},
		"an ID to check":          {endpointsv1.CheckRequest_builder{Id: proto.String(id)}.Build(), true},
		"no ID to check":          {&endpointsv1.CheckRequest{}, false},
		"no such ID to check":     {endpointsv1.CheckRequest_builder{Id: proto.String("X" + id[1:])}.Build(), false},
	} {
		if err := protovalidate.Validate(tc.msg); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok %t", name, err, tc.ok)
		}
	}
}
