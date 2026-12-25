package goals

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/rs/xid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	coregoals "github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/insights"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	goalsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/goals/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/goals/v1/goalsv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// reader answers ClickHouse queries.
type reader func(ctx context.Context) error

func (r reader) EachRow(ctx context.Context, _, _, _ string, _ []any, _ func(driver.Rows) error) error {
	return r(ctx)
}

// serve serves the API over HTTP for a project of its own, whose ClickHouse queries r answers.
func serve(t *testing.T, r reader) goalsv1connect.GoalsServiceClient {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t).PgW
	org, project := xid.New().String(), xid.New().String()
	if _, err := pg.Exec(t.Context(), "insert into orgs (id, display_name) values ($1, 'org')", org); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(t.Context(), "insert into projects (id, org_id, display_name) values ($1, $2, 'project')", project, org); err != nil {
		t.Fatal(err)
	}
	path, handler := goalsv1connect.NewGoalsServiceHandler(
		NewServer(coregoals.NewService(pg, r)),
		connect.WithInterceptors(rpc.ErrorInterceptor(), validate.NewInterceptor(validate.WithoutErrorDetails())),
	)
	auth := authn.NewMiddleware(func(context.Context, *http.Request) (any, error) {
		return &rpc.Principal{AuthType: rpc.AuthTypePrivateKey, Project: &dbread.Project{ID: project, OrgID: org}}, nil
	})
	mux := http.NewServeMux()
	mux.Handle(path, auth.Wrap(handler))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return goalsv1connect.NewGoalsServiceClient(server.Client(), server.URL)
}

func signup() *commonv1.EventFilter {
	return commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()
}

func create(t *testing.T, client goalsv1connect.GoalsServiceClient, name string, event *commonv1.EventFilter) *goalsv1.Goal {
	t.Helper()
	resp, err := client.Create(t.Context(), connect.NewRequest(goalsv1.CreateRequest_builder{DisplayName: proto.String(name), Event: event}.Build()))
	if err != nil {
		t.Fatalf("Create %q: %v", name, err)
	}
	return resp.Msg.GetGoal()
}

func update(t *testing.T, client goalsv1connect.GoalsServiceClient, goal *goalsv1.Goal, change goalsv1.UpdateRequest_builder) *goalsv1.Goal {
	t.Helper()
	change.Id, change.Etag = proto.String(goal.GetId()), proto.String(goal.GetEtag())
	resp, err := client.Update(t.Context(), connect.NewRequest(change.Build()))
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	return resp.Msg.GetGoal()
}

// wantListed checks the project's goals, as List returns them in view.
func wantListed(t *testing.T, client goalsv1connect.GoalsServiceClient, view goalsv1.GoalView, want ...*goalsv1.Goal) {
	t.Helper()
	resp, err := client.List(t.Context(), connect.NewRequest(goalsv1.ListRequest_builder{View: view.Enum()}.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if want := (goalsv1.ListResponse_builder{Goals: want}).Build(); !proto.Equal(resp.Msg, want) {
		t.Errorf("List = %v, want %v", resp.Msg, want)
	}
}

// Whoever saves a goal has seen its numbers by then, and the app draws its goals before they are counted.
func TestOnlyTheFullListCounts(t *testing.T) {
	client := serve(t, func(context.Context) error {
		t.Error("it queried ClickHouse")
		return errors.New("no ClickHouse here")
	})
	signedUp := create(t, client, "Signed up", signup())
	want := goalsv1.Goal_builder{Id: proto.String(signedUp.GetId()), DisplayName: proto.String("Signed up"), Event: signup(), Etag: proto.String("1")}.Build()
	if signedUp.GetId() == "" || !proto.Equal(signedUp, want) {
		t.Errorf("Create = %v, want %v", signedUp, want)
	}

	renamed := update(t, client, signedUp, goalsv1.UpdateRequest_builder{DisplayName: proto.String("Signups")})
	want.SetDisplayName("Signups")
	want.SetEtag("2")
	if !proto.Equal(renamed, want) {
		t.Errorf("Update of the name = %v, want %v", renamed, want)
	}
	purchase := commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build()
	changed := update(t, client, renamed, goalsv1.UpdateRequest_builder{Event: purchase})
	want.SetEvent(purchase)
	want.SetEtag("3")
	if !proto.Equal(changed, want) {
		t.Errorf("Update of the event = %v, want %v", changed, want)
	}
	contacted := create(t, client, "Contact", signup())
	wantListed(t, client, goalsv1.GoalView_GOAL_VIEW_BASIC, changed, contacted)

	if _, err := client.Delete(t.Context(), connect.NewRequest(goalsv1.DeleteRequest_builder{
		Id: proto.String(changed.GetId()), Etag: proto.String(changed.GetEtag()),
	}.Build())); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	wantListed(t, client, goalsv1.GoalView_GOAL_VIEW_BASIC, contacted)
}

// Goals can be read and changed without their numbers, so ClickHouse gets 10 seconds, and failing costs only them. The
// other two are all numbers, so they say what went wrong.
func TestGoalsShowWithoutCounts(t *testing.T) {
	var hurried bool
	client := serve(t, func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		hurried = ok && time.Until(deadline) <= 10*time.Second
		return &insights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW, Message: "It ran too long."}
	})
	goal := create(t, client, "Signed up", signup())
	for _, view := range []goalsv1.GoalView{goalsv1.GoalView_GOAL_VIEW_UNSPECIFIED, goalsv1.GoalView_GOAL_VIEW_FULL} {
		hurried = false
		wantListed(t, client, view, goal)
		if !hurried {
			t.Errorf("%v: the count had over 10 seconds, or no query ran", view)
		}
	}

	_, err := client.Preview(t.Context(), connect.NewRequest(goalsv1.PreviewRequest_builder{Event: signup()}.Build()))
	wantRefusal(t, "Preview", err, connect.CodeResourceExhausted, "QUERY_TOO_SLOW", "It ran too long.")
	_, err = client.Suggest(t.Context(), connect.NewRequest(&goalsv1.SuggestRequest{}))
	wantRefusal(t, "Suggest", err, connect.CodeResourceExhausted, "QUERY_TOO_SLOW", "It ran too long.")
}

// wantRefusal checks what a refused call reaches the client with.
func wantRefusal(t *testing.T, call string, err error, code connect.Code, reason, message string) {
	t.Helper()
	refused, ok := errors.AsType[*connect.Error](err)
	if !ok {
		t.Errorf("%s: %v, want %s", call, err, reason)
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
		t.Errorf("%s refused with %v %s %q, want %v %s %q", call, refused.Code(), got, refused.Message(), code, reason, message)
	}
}

// An assistant decides from a refusal what to do next, so each says what would work.
func TestGoalErrors(t *testing.T) {
	client := serve(t, func(context.Context) error { return errors.New("no ClickHouse here") })
	first := create(t, client, "Signed up", signup())
	create(t, client, "Contact", signup())
	last := create(t, client, "Opened pricing", signup())
	current := update(t, client, first, goalsv1.UpdateRequest_builder{DisplayName: proto.String("Signups")})
	const nowhere = "00000000000000000000"

	creating := func(name string, event *commonv1.EventFilter) func() error {
		return func() error {
			_, err := client.Create(t.Context(), connect.NewRequest(goalsv1.CreateRequest_builder{DisplayName: proto.String(name), Event: event}.Build()))
			return err
		}
	}
	updating := func(id, etag, name string) func() error {
		return func() error {
			_, err := client.Update(t.Context(), connect.NewRequest(goalsv1.UpdateRequest_builder{
				Id: proto.String(id), Etag: proto.String(etag), DisplayName: proto.String(name),
			}.Build()))
			return err
		}
	}
	deleting := func(id, etag string) func() error {
		return func() error {
			_, err := client.Delete(t.Context(), connect.NewRequest(goalsv1.DeleteRequest_builder{Id: proto.String(id), Etag: proto.String(etag)}.Build()))
			return err
		}
	}
	click := func(texts ...string) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String("click"), Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("text"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(), Values: texts,
		}.Build()}}.Build()
	}
	tooLong := click(slices.Repeat([]string{strings.Repeat("a", 1000)}, 9)...)
	const (
		notFound = "This project has no such goal. Call list_goals for the current ones."
		changed  = "The goal changed since you read it. Read it again with list_goals, then send its new etag."
		taken    = "This project already has a goal named %q. If an earlier call of yours got no answer, it may have saved this goal: check with list_goals."
	)
	for _, c := range []struct {
		name    string
		call    func() error
		code    connect.Code
		reason  string
		message string
	}{
		{"changing a goal that isn't there", updating(nowhere, "1", "Bought"), connect.CodeNotFound, "GOAL_NOT_FOUND", notFound},
		{"removing a goal that isn't there", deleting(nowhere, "1"), connect.CodeNotFound, "GOAL_NOT_FOUND", notFound},
		{"changing a goal that changed since", updating(first.GetId(), first.GetEtag(), "Bought"), connect.CodeAborted, "GOAL_CHANGED", changed},
		{"removing a goal that changed since", deleting(first.GetId(), first.GetEtag()), connect.CodeAborted, "GOAL_CHANGED", changed},
		{
			"setting a fourth", creating("Bought", signup()), connect.CodeFailedPrecondition, "GOAL_LIMIT_REACHED",
			"This project already has 3 goals, the most it can have. Ask the person which one to replace, then change it with update_goal.",
		},
		{"setting one twice", creating("Contact", signup()), connect.CodeAlreadyExists, "GOAL_NAME_TAKEN", fmt.Sprintf(taken, "Contact")},
		{
			"taking another's name", updating(current.GetId(), current.GetEtag(), " Contact "), connect.CodeAlreadyExists, "GOAL_NAME_TAKEN",
			fmt.Sprintf(taken, "Contact"),
		},
		{
			"an event that can't be stored", func() error {
				_, err := client.Update(t.Context(), connect.NewRequest(goalsv1.UpdateRequest_builder{
					Id: proto.String(last.GetId()), Etag: proto.String(last.GetEtag()), Event: click("Buy\x00now"),
				}.Build()))
				return err
			}, connect.CodeInvalidArgument, "GOAL_EVENT_INVALID",
			"A filter's value holds a NUL character, which can't be stored. Take it out.",
		},
		{
			"a preview of an event too long to store", func() error {
				_, err := client.Preview(t.Context(), connect.NewRequest(goalsv1.PreviewRequest_builder{Event: tooLong}.Build()))
				return err
			}, connect.CodeInvalidArgument, "GOAL_EVENT_INVALID",
			"The event's filters are too long. Keep them under 8 KiB, with fewer or shorter values.",
		},
	} {
		t.Run(c.name, func(t *testing.T) { wantRefusal(t, c.name, c.call(), c.code, c.reason, c.message) })
	}
}
