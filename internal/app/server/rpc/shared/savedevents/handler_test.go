package savedevents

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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/core/insights"
	coresavedevents "github.com/pug-sh/pug/internal/core/savedevents"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	savedeventsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/savedevents/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/savedevents/v1/savedeventsv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// reader answers ClickHouse queries with rows of numbers, or with an error.
type reader func() ([][]uint64, error)

func (r reader) EachRow(_ context.Context, _, _, _ string, _ []any, scan func(driver.Rows) error) error {
	all, err := r()
	for _, numbers := range all {
		if err := scan(row{numbers: numbers}); err != nil {
			return err
		}
	}
	return err
}

type row struct {
	driver.Rows
	numbers []uint64
}

func (r row) Scan(dest ...any) error {
	for i, d := range dest {
		*d.(*uint64) = r.numbers[i]
	}
	return nil
}

// serve serves the API over HTTP for a project of its own, whose ClickHouse queries r answers. It returns the project's
// database and id.
func serve(t *testing.T, r reader) (savedeventsv1connect.SavedEventsServiceClient, *pgxpool.Pool, string) {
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
	// A project as full as it can be, but for the places that a test needs.
	if _, err := pg.Exec(t.Context(), `insert into saved_events (id, project_id, display_name, events)
		select lpad(i::text, 20, '0'), $1, 'Z' || lpad(i::text, 2, '0'), '[{"kind": "signup"}]' from generate_series(1, 47) i`, project); err != nil {
		t.Fatal(err)
	}
	path, handler := savedeventsv1connect.NewSavedEventsServiceHandler(
		NewServer(coresavedevents.NewService(pg, r)),
		connect.WithInterceptors(rpc.ErrorInterceptor(), validate.NewInterceptor(validate.WithoutErrorDetails())),
	)
	auth := authn.NewMiddleware(func(context.Context, *http.Request) (any, error) {
		return &rpc.Principal{AuthType: rpc.AuthTypePrivateKey, Project: &dbread.Project{ID: project, OrgID: org}}, nil
	})
	mux := http.NewServeMux()
	mux.Handle(path, auth.Wrap(handler))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return savedeventsv1connect.NewSavedEventsServiceClient(server.Client(), server.URL), pg, project
}

func signup() *commonv1.EventFilter {
	return commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()
}

func create(t *testing.T, client savedeventsv1connect.SavedEventsServiceClient, name string, events ...*commonv1.EventFilter) *savedeventsv1.SavedEvent {
	t.Helper()
	resp, err := client.Create(t.Context(), connect.NewRequest(savedeventsv1.CreateRequest_builder{DisplayName: proto.String(name), Events: events}.Build()))
	if err != nil {
		t.Fatalf("Create %q: %v", name, err)
	}
	return resp.Msg.GetSavedEvent()
}

func update(
	t *testing.T, client savedeventsv1connect.SavedEventsServiceClient, e *savedeventsv1.SavedEvent, change savedeventsv1.UpdateRequest_builder,
) *savedeventsv1.SavedEvent {
	t.Helper()
	change.Id, change.Etag = proto.String(e.GetId()), proto.String(e.GetEtag())
	resp, err := client.Update(t.Context(), connect.NewRequest(change.Build()))
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	return resp.Msg.GetSavedEvent()
}

func list(t *testing.T, client savedeventsv1connect.SavedEventsServiceClient, showDeleted bool) []*savedeventsv1.SavedEvent {
	t.Helper()
	resp, err := client.List(t.Context(), connect.NewRequest(savedeventsv1.ListRequest_builder{ShowDeleted: proto.Bool(showDeleted)}.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return resp.Msg.GetSavedEvents()
}

func TestSavedEvents(t *testing.T) {
	client, pg, project := serve(t, func() ([][]uint64, error) { return nil, errors.New("no ClickHouse here") })
	account := commonv1.EventFilter_builder{Kind: proto.String("account_created")}.Build()
	created := create(t, client, "Signed up", signup(), account)
	want := savedeventsv1.SavedEvent_builder{
		Id: proto.String(created.GetId()), DisplayName: proto.String("Signed up"), Events: []*commonv1.EventFilter{signup(), account}, Etag: proto.String("1"),
	}.Build()
	if created.GetId() == "" || !proto.Equal(created, want) {
		t.Errorf("Create = %v, want %v", created, want)
	}

	renamed := update(t, client, created, savedeventsv1.UpdateRequest_builder{DisplayName: proto.String("Joined us")})
	want.SetDisplayName("Joined us")
	want.SetEtag("2")
	if !proto.Equal(renamed, want) {
		t.Errorf("Update of the name = %v, want %v", renamed, want)
	}
	changed := update(t, client, renamed, savedeventsv1.UpdateRequest_builder{Events: []*commonv1.EventFilter{account}})
	want.SetEvents([]*commonv1.EventFilter{account})
	want.SetEtag("3")
	if !proto.Equal(changed, want) {
		t.Errorf("Update of the events = %v, want %v", changed, want)
	}
	// Two tiles and a link have it.
	chart := `{"events": [{"event": {"kind": "@` + created.GetId() + `"}}]}`
	for sql, args := range map[string][]any{
		`with board as (insert into dashboards (id, project_id, display_name) values (lpad('board', 20, '0'), $1, 'Board') returning id)
			insert into dashboard_tiles (id, dashboard_id, kind, insight_query) select lpad(i::text, 20, '0'), id, 1, $2::text::jsonb
			from board, generate_series(1, 2) i`: {project, chart},
		`insert into insight_shares (id, project_id, share_token, display_name, insight_query, view_mode, granularity, rolling_range)
			values (lpad('link', 20, '0'), $1, repeat('0', 64), 'Link', $2::text::jsonb, 'line', 'GRANULARITY_DAY', 'ROLLING_RANGE_LAST_30_DAYS')`: {project, chart},
	} {
		if _, err := pg.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	want.SetTileCount(2)
	want.SetLinkCount(1)
	if got := list(t, client, false); len(got) != 48 || !proto.Equal(got[0], want) {
		t.Errorf("List = %d, the first %v, want 48, the first %v", len(got), got[0], want)
	}

	if _, err := client.Delete(t.Context(), connect.NewRequest(savedeventsv1.DeleteRequest_builder{
		Id: proto.String(changed.GetId()), Etag: proto.String(changed.GetEtag()),
	}.Build())); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := list(t, client, false); len(got) != 47 {
		t.Errorf("List after the delete = %d, want 47", len(got))
	}
	all := list(t, client, true)
	last := all[len(all)-1]
	want.SetEvents(nil)
	want.SetEtag("4")
	want.SetDeleteTime(last.GetDeleteTime())
	if len(all) != 48 || !proto.Equal(last, want) || time.Since(last.GetDeleteTime().AsTime()).Abs() > time.Minute {
		t.Errorf("List with the deleted = %d, the last %v, want 48, the last %v, deleted just now", len(all), last, want)
	}
}

func TestPreview(t *testing.T) {
	answer, failure := [][]uint64{{2, 5, 4, 0}, {0, 9, 7, 3}}, error(nil)
	client, _, _ := serve(t, func() ([][]uint64, error) { return answer, failure })
	preview := func() (*connect.Response[savedeventsv1.PreviewResponse], error) {
		return client.Preview(t.Context(), connect.NewRequest(savedeventsv1.PreviewRequest_builder{Events: []*commonv1.EventFilter{signup(), signup()}}.Build()))
	}
	counts := func(events, users int64) *savedeventsv1.SavedEventCounts {
		return savedeventsv1.SavedEventCounts_builder{EventCount: proto.Int64(events), UserCount: proto.Int64(users)}.Build()
	}
	want := savedeventsv1.PreviewResponse_builder{
		Total: counts(9, 7), Events: []*savedeventsv1.SavedEventCounts{counts(0, 0), counts(5, 4)}, OverlappingUserCount: proto.Int64(3),
	}.Build()
	if resp, err := preview(); err != nil || !proto.Equal(resp.Msg, want) {
		t.Errorf("Preview = %v, %v, want %v", resp, err, want)
	}

	answer, failure = nil, &insights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW, Message: "It ran too long."}
	_, err := preview()
	wantRefusal(t, "Preview", err, connect.CodeResourceExhausted, "QUERY_TOO_SLOW", "It ran too long.")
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
func TestRefusals(t *testing.T) {
	// Every name that could be an event's is one here.
	client, _, _ := serve(t, func() ([][]uint64, error) { return [][]uint64{{}}, nil })
	first := create(t, client, "Signed up", signup())
	last := create(t, client, "Asked for a demo", signup())
	create(t, client, "Opened pricing", signup())
	current := update(t, client, first, savedeventsv1.UpdateRequest_builder{DisplayName: proto.String("Joined us")})
	const nowhere = "vvvvvvvvvvvvvvvvvvvv"

	creating := func(name string) func() error {
		return func() error {
			_, err := client.Create(t.Context(), connect.NewRequest(savedeventsv1.CreateRequest_builder{
				DisplayName: proto.String(name), Events: []*commonv1.EventFilter{signup()},
			}.Build()))
			return err
		}
	}
	updating := func(id, etag, name string, events ...*commonv1.EventFilter) func() error {
		return func() error {
			change := savedeventsv1.UpdateRequest_builder{Id: proto.String(id), Etag: proto.String(etag), Events: events}
			if name != "" {
				change.DisplayName = proto.String(name)
			}
			_, err := client.Update(t.Context(), connect.NewRequest(change.Build()))
			return err
		}
	}
	deleting := func(id, etag string) func() error {
		return func() error {
			_, err := client.Delete(t.Context(), connect.NewRequest(savedeventsv1.DeleteRequest_builder{Id: proto.String(id), Etag: proto.String(etag)}.Build()))
			return err
		}
	}
	click := func(texts ...string) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String("click"), Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("text"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(), Values: texts,
		}.Build()}}.Build()
	}
	const (
		notFound = "This project has no such saved event. Call list_saved_events for the current ones."
		changed  = "The saved event changed since you read it. Read it again with list_saved_events, then send its new etag."
		taken    = "This project already has a saved event named %q. If an earlier call of yours got no answer, it may have saved this one: check with list_saved_events."
		anEvent  = "This project has an event called %q, and a list of events can't tell the two apart. Pick another name."
	)
	for _, c := range []struct {
		name    string
		call    func() error
		code    connect.Code
		reason  string
		message string
	}{
		{"changing one that isn't there", updating(nowhere, "1", "Joined"), connect.CodeNotFound, "SAVED_EVENT_NOT_FOUND", notFound},
		{"deleting one that isn't there", deleting(nowhere, "1"), connect.CodeNotFound, "SAVED_EVENT_NOT_FOUND", notFound},
		{"changing one that changed since", updating(first.GetId(), first.GetEtag(), "Joined them"), connect.CodeAborted, "SAVED_EVENT_CHANGED", changed},
		{"deleting one that changed since", deleting(first.GetId(), first.GetEtag()), connect.CodeAborted, "SAVED_EVENT_CHANGED", changed},
		{
			"one too many", creating("Bought it"), connect.CodeFailedPrecondition, "SAVED_EVENT_LIMIT_REACHED",
			"This project already has 50 saved events, the most it can have. Ask the person which one to change or delete.",
		},
		{"one twice", creating("asked for a DEMO"), connect.CodeAlreadyExists, "SAVED_EVENT_NAME_TAKEN", fmt.Sprintf(taken, "asked for a DEMO")},
		{
			"taking another's name", updating(current.GetId(), current.GetEtag(), " Asked for a demo "), connect.CodeAlreadyExists,
			"SAVED_EVENT_NAME_TAKEN", fmt.Sprintf(taken, "Asked for a demo"),
		},
		{"an event's name", creating("signup"), connect.CodeAlreadyExists, "SAVED_EVENT_NAME_TAKEN", fmt.Sprintf(anEvent, "signup")},
		{
			"events that can't be stored", updating(last.GetId(), last.GetEtag(), "", click("Buy\x00now")), connect.CodeInvalidArgument,
			"SAVED_EVENT_INVALID", "A filter's value holds a NUL character, which can't be stored. Take it out.",
		},
		{
			"a preview of events too long to store", func() error {
				_, err := client.Preview(t.Context(), connect.NewRequest(savedeventsv1.PreviewRequest_builder{
					Events: []*commonv1.EventFilter{click(slices.Repeat([]string{strings.Repeat("a", 1000)}, 9)...)},
				}.Build()))
				return err
			}, connect.CodeInvalidArgument, "SAVED_EVENT_INVALID",
			"The events' filters are too long. Keep them under 8 KiB in all, with fewer or shorter values.",
		},
	} {
		t.Run(c.name, func(t *testing.T) { wantRefusal(t, c.name, c.call(), c.code, c.reason, c.message) })
	}
}
