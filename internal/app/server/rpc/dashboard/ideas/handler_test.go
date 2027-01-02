package ideas

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/app/server/rpc"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/authz"
	"github.com/pug-sh/pug/internal/core/goals"
	coreideas "github.com/pug-sh/pug/internal/core/ideas"
	"github.com/pug-sh/pug/internal/core/insights"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1/ideasv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// office is the API as the app reaches it, for one project. A viewer and a member work there, and the demo's user, whom
// somebody made an admin.
type office struct {
	client  ideasv1connect.IdeasServiceClient
	pg      *pgxpool.Pool
	project string
	tokens  map[string]string // by person
	query   func(context.Context) error
	mu      sync.Mutex
	args    []any // of all queries
	nightly func() (time.Time, error)
	weekly  func() (time.Time, error)
}

// EachRow answers each ClickHouse query with no rows.
func (o *office) EachRow(ctx context.Context, _, _, _ string, args []any, _ func(driver.Rows) error) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.args = append(o.args, args...)
	return o.query(ctx)
}

func open(t *testing.T) *office {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	o := &office{
		pg: testutil.SetupPostgres(t).PgW, project: xid.New().String(), tokens: map[string]string{},
		query:   func(context.Context) error { return nil },
		nightly: func() (time.Time, error) { return time.Time{}, nil },
		weekly:  func() (time.Time, error) { return time.Time{}, nil },
	}
	org, key := xid.New().String(), []byte("test key")
	o.exec(t, "insert into orgs (id, display_name) values ($1, 'org')", org)
	o.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'project')", o.project, org)
	for _, person := range []struct {
		name, email string
		role        coreorgs.Role
	}{
		{"viewer", "viewer@pug.example", coreorgs.RoleViewer},
		{"member", "member@pug.example", coreorgs.RoleMember},
		{"demo", coreauth.DemoUserEmail, coreorgs.RoleAdmin},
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
	service := coreideas.NewService(o.pg, o, goals.NewService(o.pg, nil))
	path, handler := ideasv1connect.NewIdeasServiceHandler(
		NewServer(service, coreideas.NewJourneys(service, profiles.NewService(nil, nil)), func(_ context.Context, task cron.Task) (time.Time, error) {
			if task == cron.TaskSearchIdeas {
				return o.weekly()
			}
			return o.nightly()
		}),
		rpc.HandlerOptions(otel, authorizer, coreorgs.NewService(o.pg, o.pg, nil)))
	mux := http.NewServeMux()
	mux.Handle(path, authn.NewMiddleware(rpc.WithJWTAuth(key, dbread.New(o.pg))).Wrap(handler))
	server := httptest.NewServer(rpc.WithCorrelationID(mux))
	t.Cleanup(server.Close)
	o.client = ideasv1connect.NewIdeasServiceClient(server.Client(), server.URL)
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

func does(kind string) *commonv1.EventFilter {
	return commonv1.EventFilter_builder{Kind: &kind}.Build()
}

// before is the request for an idea: whoever does an event signs up.
func before(event *commonv1.EventFilter) *ideasv1.CreateRequest {
	return ideasv1.CreateRequest_builder{
		Event: event, Outcome: ideasv1.Outcome_builder{SameDayEvent: ideasv1.SameDayEvent_builder{Event: does("signup")}.Build()}.Build(),
	}.Build()
}

// found is something that pug tried by itself: it has had its delete_time from the start.
func (o *office) found(t *testing.T, kind string) string {
	t.Helper()
	id := o.create(t, kind)
	o.exec(t, "update ideas set delete_time = create_time, created_by = null where id = $1", id)
	return id
}

func (o *office) create(t *testing.T, kind string) string {
	t.Helper()
	resp, err := ask(t, o, "member", o.client.Create, before(does(kind)))
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetIdea().GetId()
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

func TestAnIdeaFromStartToEnd(t *testing.T) {
	o := open(t)
	created, err := ask(t, o, "member", o.client.Create, before(does("invite_sent")))
	if err != nil {
		t.Fatal(err)
	}
	want := created.GetIdea()
	if want.GetId() == "" || !proto.Equal(want.GetEvent(), does("invite_sent")) || !proto.Equal(want.GetOutcome(), before(nil).GetOutcome()) {
		t.Errorf("Create = %v, want the idea", created)
	}
	want.SetDisplayName("Invite a friend")
	if renamed, err := ask(t, o, "member", o.client.Update, ideasv1.UpdateRequest_builder{
		Id: proto.String(want.GetId()), DisplayName: proto.String("Invite a friend"),
	}.Build()); err != nil || !proto.Equal(renamed.GetIdea(), want) {
		t.Errorf("Update = %v, %v, want %v", renamed, err, want)
	}
	tested, err := ask(t, o, "member", o.client.Test, ideasv1.TestRequest_builder{Id: proto.String(want.GetId())}.Build())
	if test := tested.GetIdea().GetTest(); err != nil || time.Since(test.GetTestTime().AsTime()).Abs() > time.Minute {
		t.Fatalf("Test = %v, %v, want the idea with a test of now", tested, err)
	}
	if listed, err := ask(t, o, "viewer", o.client.List, &ideasv1.ListRequest{}); err != nil ||
		!proto.Equal(listed, ideasv1.ListResponse_builder{Ideas: []*ideasv1.Idea{tested.GetIdea()}, SupportsTries: new(true)}.Build()) {
		t.Errorf("List = %v, %v, want only %v", listed, err, tested.GetIdea())
	}
	if _, err := ask(t, o, "member", o.client.Delete, ideasv1.DeleteRequest_builder{Id: proto.String(want.GetId())}.Build()); err != nil {
		t.Fatal(err)
	}
	if listed, err := ask(t, o, "viewer", o.client.List, &ideasv1.ListRequest{}); err != nil || len(listed.GetIdeas()) != 0 {
		t.Errorf("List = %v, %v, want nothing", listed, err)
	}
}

// Whoever wrote an idea down is stored with it.
func TestCreateStoresThePerson(t *testing.T) {
	o := open(t)
	id := o.create(t, "invite_sent")
	var email string
	if err := o.pg.QueryRow(t.Context(), "select c.email from ideas i join customers c on c.id = i.created_by where i.id = $1", id).Scan(&email); err != nil {
		t.Fatal(err)
	}
	if email != "member@pug.example" {
		t.Errorf("the idea is by %q, want the member", email)
	}
}

// A test costs as much as a chart over a year, and a viewer may be anybody who opened the demo.
func TestOnlyMembersChangeAndTestIdeas(t *testing.T) {
	o := open(t)
	id := proto.String(o.create(t, "invite_sent"))
	for _, person := range []string{"viewer", "demo"} {
		if listed, err := ask(t, o, person, o.client.List, &ideasv1.ListRequest{}); err != nil || len(listed.GetIdeas()) != 1 {
			t.Errorf("the %s lists %v, %v, want the idea", person, listed, err)
		}
		_, creating := ask(t, o, person, o.client.Create, before(does("search")))
		_, renaming := ask(t, o, person, o.client.Update, ideasv1.UpdateRequest_builder{Id: id, DisplayName: proto.String("Theirs")}.Build())
		_, testing := ask(t, o, person, o.client.Test, ideasv1.TestRequest_builder{Id: id}.Build())
		_, deleting := ask(t, o, person, o.client.Delete, ideasv1.DeleteRequest_builder{Id: id}.Build())
		_, starting := ask(t, o, person, o.client.StartTry, ideasv1.StartTryRequest_builder{Id: id}.Build())
		_, stopping := ask(t, o, person, o.client.StopTry, ideasv1.StopTryRequest_builder{Id: id, TryId: id}.Build())
		for what, err := range map[string]error{
			"Create": creating, "Update": renaming, "Test": testing, "Delete": deleting, "StartTry": starting, "StopTry": stopping,
		} {
			wantRefusal(t, what+" by the "+person, err, connect.CodePermissionDenied, "ORG_ROLE_FORBIDDEN", "your role does not permit this action")
		}
	}
}

func TestIdeaErrors(t *testing.T) {
	o := open(t)
	id, nowhere := proto.String(o.create(t, "invite_sent")), proto.String("00000000000000000000")

	const missing = "This project has no such idea."
	_, err := ask(t, o, "member", o.client.Update, ideasv1.UpdateRequest_builder{Id: nowhere, DisplayName: proto.String("Gone")}.Build())
	wantRefusal(t, "renaming no idea", err, connect.CodeNotFound, "IDEA_NOT_FOUND", missing)
	_, err = ask(t, o, "member", o.client.Test, ideasv1.TestRequest_builder{Id: nowhere}.Build())
	wantRefusal(t, "testing no idea", err, connect.CodeNotFound, "IDEA_NOT_FOUND", missing)
	_, err = ask(t, o, "member", o.client.Delete, ideasv1.DeleteRequest_builder{Id: nowhere}.Build())
	wantRefusal(t, "deleting no idea", err, connect.CodeNotFound, "IDEA_NOT_FOUND", missing)
	_, err = ask(t, o, "member", o.client.StartTry, ideasv1.StartTryRequest_builder{Id: nowhere}.Build())
	wantRefusal(t, "trying no idea", err, connect.CodeNotFound, "IDEA_NOT_FOUND", missing)
	_, err = ask(t, o, "member", o.client.StopTry, ideasv1.StopTryRequest_builder{Id: nowhere, TryId: nowhere}.Build())
	wantRefusal(t, "no longer trying no idea", err, connect.CodeNotFound, "IDEA_NOT_FOUND", missing)

	_, err = ask(t, o, "member", o.client.Create, before(does("signup")))
	wantRefusal(t, "an idea about its own outcome", err, connect.CodeInvalidArgument, "IDEA_EVENT_INVALID",
		"This event is the outcome itself. Pick something that people do before it.")
	found := o.found(t, "tour_taken")
	for i := range 49 {
		o.create(t, "event_"+strconv.Itoa(i))
	}
	_, err = ask(t, o, "member", o.client.Create, before(does("search")))
	wantRefusal(t, "a 51st idea", err, connect.CodeFailedPrecondition, "IDEA_LIMIT_REACHED",
		"This project already has 50 ideas, the most it can have. Delete one to make room.")
	_, err = ask(t, o, "member", o.client.StartTry, ideasv1.StartTryRequest_builder{Id: &found}.Build())
	wantRefusal(t, "trying what pug found as a 51st idea", err, connect.CodeFailedPrecondition, "IDEA_LIMIT_REACHED",
		"This project already has 50 ideas, the most it can have. Delete one to make room.")

	// Whoever waits for a test gives up after a minute.
	var inTime bool
	o.query = func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		inTime = ok && time.Until(deadline) <= 55*time.Second
		return &insights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW, Message: "It ran too long."}
	}
	_, err = ask(t, o, "member", o.client.Test, ideasv1.TestRequest_builder{Id: id}.Build())
	wantRefusal(t, "a test over a limit", err, connect.CodeResourceExhausted, "QUERY_TOO_SLOW", "It ran too long.")
	if !inTime {
		t.Error("the test had over 55 seconds, or no query ran")
	}
	inTime = false
	_, err = ask(t, o, "member", o.client.StartTry, ideasv1.StartTryRequest_builder{Id: id}.Build())
	wantRefusal(t, "a try over a limit", err, connect.CodeResourceExhausted, "QUERY_TOO_SLOW", "It ran too long.")
	if !inTime {
		t.Error("the try had over 55 seconds to begin, or no query ran")
	}
	o.query = func(context.Context) error { return context.DeadlineExceeded }
	_, err = ask(t, o, "member", o.client.Test, ideasv1.TestRequest_builder{Id: id}.Build())
	wantRefusal(t, "a test out of time", err, connect.CodeDeadlineExceeded, "DEADLINE_EXCEEDED", "request timed out")
	o.query = func(context.Context) error { return errors.New("no ClickHouse here") }
	_, err = ask(t, o, "member", o.client.Test, ideasv1.TestRequest_builder{Id: id}.Build())
	wantRefusal(t, "a test that failed", err, connect.CodeInternal, "INTERNAL", "internal error")
}

func TestTestsByTheProjectsDays(t *testing.T) {
	o := open(t)
	o.exec(t, "update projects set reporting_timezone = 'Asia/Kolkata' where id = $1", o.project)
	id := o.create(t, "invite_sent")
	if _, err := ask(t, o, "member", o.client.Test, ideasv1.TestRequest_builder{Id: &id}.Build()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(o.args, any("Asia/Kolkata")) {
		t.Errorf("the queries have the arguments %v, want the project's time zone among them", o.args)
	}
}

// The page says so when nobody tests at night, so it has to know that from a server that couldn't tell.
func TestListSaysWhenPugTestedLast(t *testing.T) {
	o := open(t)
	if listed, err := ask(t, o, "viewer", o.client.List, &ideasv1.ListRequest{}); err != nil || listed.HasNightlyTestTime() {
		t.Errorf("List = %v, %v, want no nightly_test_time where the job never ran", listed, err)
	}
	last := time.Date(2026, 3, 4, 2, 30, 0, 0, time.UTC)
	o.nightly = func() (time.Time, error) { return last, nil }
	if listed, err := ask(t, o, "viewer", o.client.List, &ideasv1.ListRequest{}); err != nil || !listed.GetNightlyTestTime().AsTime().Equal(last) {
		t.Errorf("List = %v, %v, want nightly_test_time %v", listed, err, last)
	}
	o.nightly = func() (time.Time, error) { return time.Time{}, errors.New("no Postgres here") }
	_, err := ask(t, o, "viewer", o.client.List, &ideasv1.ListRequest{})
	wantRefusal(t, "List without the job's state", err, connect.CodeInternal, "INTERNAL", "internal error")
}

// It names people, whom every role may look up in Profiles.
func TestJourneysForEveryRole(t *testing.T) {
	o := open(t)
	o.exec(t, "update projects set reporting_timezone = 'Asia/Kolkata' where id = $1", o.project)
	signup := ideasv1.ListJourneysRequest_builder{Outcome: before(nil).GetOutcome()}.Build()
	for _, person := range []string{"viewer", "member", "demo"} {
		if got, err := ask(t, o, person, o.client.ListJourneys, signup); err != nil || len(got.GetJourneys()) != 0 || got.GetNextPageToken() != "" {
			t.Errorf("the %s sees %v, %v, want nobody", person, got, err)
		}
	}
	if !slices.Contains(o.args, any("Asia/Kolkata")) {
		t.Errorf("the queries have the arguments %v, want the project's time zone among them", o.args)
	}

	o.query = func(context.Context) error {
		return &insights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW, Message: "It ran too long."}
	}
	_, err := ask(t, o, "viewer", o.client.ListJourneys, signup)
	wantRefusal(t, "journeys over a limit", err, connect.CodeResourceExhausted, "QUERY_TOO_SLOW", "It ran too long.")
}

// Each page is as long as asked, and the next one goes on where it ended.
func TestPagesOfJourneys(t *testing.T) {
	if testing.Short() {
		t.Skip("requires ClickHouse")
	}
	ch := testutil.SetupClickHouse(t).Conn
	service := coreideas.NewService(nil, insights.NewExecutor(ch), nil)
	server := NewServer(service, coreideas.NewJourneys(service, profiles.NewService(nil, ch)), nil)
	project := dbread.Project{ID: xid.New().String()}
	var events []testutil.Event
	for i, who := range []string{"cy", "bo", "ada"} {
		came := time.Now().Add(-time.Duration(40-i) * 24 * time.Hour)
		for _, e := range []testutil.Event{{Kind: "page_view", OccurTime: came}, {Kind: "page_view", OccurTime: came.Add(8 * 24 * time.Hour)}} {
			e.EventID, e.SessionID, e.ProjectID, e.DistinctID = uuid.NewString(), uuid.NewString(), project.ID, who
			e.InsertTime = e.OccurTime // what came in during this second isn't on the list yet
			events = append(events, e)
		}
	}
	testutil.InsertEvents(t.Context(), t, ch, events...)
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{Project: &project})
	var token string
	for _, want := range [][]string{{"ada", "bo"}, {"cy"}} {
		resp, err := server.ListJourneys(ctx, connect.NewRequest(ideasv1.ListJourneysRequest_builder{
			Outcome: ideasv1.Outcome_builder{SecondWeekReturn: &ideasv1.SecondWeekReturn{}}.Build(), PageSize: proto.Int32(2), PageToken: &token,
		}.Build()))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, j := range resp.Msg.GetJourneys() {
			got = append(got, j.GetProfile().GetId())
		}
		if !slices.Equal(got, want) {
			t.Errorf("a page of 2 has %q, want %q", got, want)
		}
		token = resp.Msg.GetNextPageToken()
	}
	if token != "" {
		t.Errorf("the last page leads to %q, want no further page", token)
	}
}

// pug looks by itself in a job of its own, and the page promises a search only where that job runs.
func TestListSearches(t *testing.T) {
	o := open(t)
	for _, c := range []struct {
		what      string
		last      time.Duration // ago, or never when it is 0
		searching bool
	}{
		{"never", 0, false}, {"an hour ago", time.Hour, true}, {"yesterday", 47 * time.Hour, true}, {"days ago", 49 * time.Hour, false},
	} {
		o.weekly = func() (time.Time, error) {
			if c.last == 0 {
				return time.Time{}, nil
			}
			return time.Now().Add(-c.last), nil
		}
		for _, person := range []string{"viewer", "member", "demo"} {
			got, err := ask(t, o, person, o.client.ListSearches, &ideasv1.ListSearchesRequest{})
			if err != nil || got.GetSearching() != c.searching || len(got.GetSearches()) != 0 {
				t.Errorf("when the job last searched %s, the %s gets %v, %v, want searching = %t and no search", c.what, person, got, err, c.searching)
			}
		}
	}

	service := coreideas.NewService(o.pg, o, goals.NewService(o.pg, nil))
	o.exec(t, "update projects set create_time = now() - interval '3 days' where id = $1", o.project)
	if _, err := service.SearchPass(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	got, err := ask(t, o, "viewer", o.client.ListSearches, &ideasv1.ListSearchesRequest{})
	if err != nil || len(got.GetSearches()) != 1 || !got.GetSearches()[0].GetOutcome().HasSecondWeekReturn() {
		t.Errorf("after a search ListSearches = %v, %v, want the one for coming back", got, err)
	}

	o.weekly = func() (time.Time, error) { return time.Time{}, errors.New("no Postgres here") }
	_, err = ask(t, o, "viewer", o.client.ListSearches, &ideasv1.ListSearchesRequest{})
	wantRefusal(t, "ListSearches without the job's state", err, connect.CodeInternal, "INTERNAL", "internal error")
}

func TestGet(t *testing.T) {
	o := open(t)
	created, err := ask(t, o, "member", o.client.Create, before(does("invite_sent")))
	if err != nil {
		t.Fatal(err)
	}
	for _, person := range []string{"viewer", "member", "demo"} {
		got, err := ask(t, o, person, o.client.Get, ideasv1.GetRequest_builder{Id: proto.String(created.GetIdea().GetId())}.Build())
		if err != nil || !proto.Equal(got.GetIdea(), created.GetIdea()) {
			t.Errorf("the %s gets %v, %v, want %v", person, got, err, created.GetIdea())
		}
	}
	_, err = ask(t, o, "viewer", o.client.Get, ideasv1.GetRequest_builder{Id: proto.String("00000000000000000000")}.Build())
	wantRefusal(t, "Get of no idea", err, connect.CodeNotFound, "IDEA_NOT_FOUND", "This project has no such idea.")
}

// Somebody presses "I'm trying this" on what pug found, everybody sees it, and somebody ends it.
func TestATry(t *testing.T) {
	o := open(t)
	o.exec(t, "update projects set reporting_timezone = 'Asia/Kolkata' where id = $1", o.project)
	id := o.found(t, "invite_sent")
	started, err := ask(t, o, "member", o.client.StartTry, ideasv1.StartTryRequest_builder{Id: &id}.Build())
	if err != nil {
		t.Fatal(err)
	}
	tries := started.GetIdea().GetTries()
	if len(tries) != 1 || tries[0].HasEndTime() || time.Since(tries[0].GetStartTime().AsTime()).Abs() > time.Minute {
		t.Fatalf("StartTry = %v, want the idea with a try that has just begun", started)
	}
	if !slices.Contains(o.args, any("Asia/Kolkata")) {
		t.Errorf("the queries have the arguments %v, want the project's time zone among them", o.args)
	}
	var email string
	if err := o.pg.QueryRow(t.Context(), "select c.email from ideas i join customers c on c.id = i.created_by where i.id = $1", id).Scan(&email); err != nil || email != "member@pug.example" {
		t.Errorf("the idea is by %q, %v, want the member who took it up", email, err)
	}
	for _, person := range []string{"viewer", "member", "demo"} {
		listed, err := ask(t, o, person, o.client.List, &ideasv1.ListRequest{})
		if err != nil || len(listed.GetIdeas()) != 1 || !proto.Equal(listed.GetIdeas()[0], started.GetIdea()) {
			t.Errorf("the %s lists %v, %v, want %v", person, listed, err, started.GetIdea())
		}
	}
	stopped, err := ask(t, o, "member", o.client.StopTry, ideasv1.StopTryRequest_builder{Id: &id, TryId: new(tries[0].GetId())}.Build())
	if err != nil {
		t.Fatal(err)
	}
	if tries := stopped.GetIdea().GetTries(); len(tries) != 1 || time.Since(tries[0].GetEndTime().AsTime()).Abs() > time.Minute {
		t.Errorf("StopTry = %v, want the idea with a try that has just ended", stopped)
	}
}

// A colleague has begun to try something else since the page was opened. Whoever presses there hears of it, and can then say that it ends.
func TestATryThatThePageDoesNotShow(t *testing.T) {
	o := open(t)
	id, other := o.create(t, "invite_sent"), o.create(t, "search")
	started, err := ask(t, o, "member", o.client.StartTry, ideasv1.StartTryRequest_builder{Id: &other}.Build())
	if err != nil {
		t.Fatal(err)
	}
	_, err = ask(t, o, "member", o.client.StartTry, ideasv1.StartTryRequest_builder{Id: &id}.Build())
	wantRefusal(t, "a try beside another one", err, connect.CodeAborted, "IDEA_TRY_RUNNING",
		"This project is already trying another idea for this outcome. Load the page again to see it.")
	got, err := ask(t, o, "member", o.client.StartTry, ideasv1.StartTryRequest_builder{
		Id: &id, ReplacedTryId: new(started.GetIdea().GetTries()[0].GetId()),
	}.Build())
	if err != nil || len(got.GetIdea().GetTries()) != 1 {
		t.Errorf("StartTry = %v, %v, want the idea with a try in place of the other one's", got, err)
	}
}
