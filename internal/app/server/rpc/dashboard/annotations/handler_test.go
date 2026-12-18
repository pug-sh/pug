package annotations

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1/annotationsv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// codeOf is the code an error reaches the client with: an apperr.Error's own,
// which the error interceptor turns into a Connect error, or a Connect error's.
func codeOf(err error) connect.Code {
	if appErr, ok := errors.AsType[*apperr.Error](err); ok {
		return appErr.Code()
	}
	return connect.CodeOf(err)
}

func TestAnnotationErrors(t *testing.T) {
	for _, c := range []struct {
		err    error
		code   connect.Code
		reason apperr.Reason
	}{
		{coreannotations.ErrNotFound, connect.CodeNotFound, apperr.ReasonAnnotationNotFound},
		{coreannotations.ErrNotEditable, connect.CodeFailedPrecondition, apperr.ReasonAnnotationNotEditable},
		{context.Canceled, connect.CodeCanceled, ""},
		{errors.New("boom"), connect.CodeInternal, ""},
	} {
		err := annotationError(c.err)
		if got := codeOf(err); got != c.code {
			t.Errorf("annotationError(%v) code = %v, want %v", c.err, got, c.code)
		}
		var appErr *apperr.Error
		if c.reason != "" && (!errors.As(err, &appErr) || appErr.Reason() != c.reason) {
			t.Errorf("annotationError(%v) = %v, want reason %s", c.err, err, c.reason)
		}
	}
}

func TestRequiresProject(t *testing.T) {
	_, err := NewServer(nil).List(t.Context(), connect.NewRequest(&annotationsv1.ListRequest{}))
	if got := codeOf(err); got != connect.CodeUnauthenticated {
		t.Fatalf("List with no principal = %v, want Unauthenticated", err)
	}
}

type harness struct {
	pg      *pgxpool.Pool
	project string
	client  annotationsv1connect.AnnotationsServiceClient
}

// newHarness serves the API over HTTP to a caller named Ada, as a member of
// one project would reach it.
func newHarness(t *testing.T) *harness {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t).PgW
	org, project, customer := xid.New().String(), xid.New().String(), xid.New().String()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
		{"insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Ada', 'ada@example.com', '', '')", []any{customer}},
	} {
		if _, err := pg.Exec(t.Context(), s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}
	path, handler := annotationsv1connect.NewAnnotationsServiceHandler(
		NewServer(coreannotations.NewService(pg)),
		connect.WithInterceptors(rpc.ErrorInterceptor(), validate.NewInterceptor(validate.WithoutErrorDetails())),
	)
	auth := authn.NewMiddleware(func(context.Context, *http.Request) (any, error) {
		return &rpc.Principal{
			Customer: &dbread.Customer{ID: customer, DisplayName: "Ada"},
			Project:  &dbread.Project{ID: project},
		}, nil
	})
	mux := http.NewServeMux()
	mux.Handle(path, auth.Wrap(handler))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return &harness{pg: pg, project: project, client: annotationsv1connect.NewAnnotationsServiceClient(server.Client(), server.URL)}
}

func TestCreateUsesTheCaller(t *testing.T) {
	h := newHarness(t)
	res, err := h.client.Create(t.Context(), connect.NewRequest(annotationsv1.CreateRequest_builder{
		Text:      proto.String("Launch"),
		StartTime: timestamppb.New(time.Date(2026, 5, 12, 9, 30, 0, 0, time.UTC)),
	}.Build()))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	a := res.Msg.GetAnnotation()
	if a.GetAuthorDisplayName() != "Ada" || a.GetOrigin() != annotationsv1.Origin_ORIGIN_PERSON {
		t.Errorf("Create = author %q, origin %v; want Ada, ORIGIN_PERSON", a.GetAuthorDisplayName(), a.GetOrigin())
	}
}

func TestRoundTrip(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	list := func(pageSize int32, token string) *annotationsv1.ListResponse {
		t.Helper()
		res, err := h.client.List(ctx, connect.NewRequest(annotationsv1.ListRequest_builder{
			StartTime: timestamppb.New(t0.Add(-time.Hour)),
			EndTime:   timestamppb.New(t0.Add(24 * time.Hour)),
			PageSize:  proto.Int32(pageSize),
			PageToken: proto.String(token),
		}.Build()))
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		return res.Msg
	}
	create := func(text string, at time.Time) string {
		t.Helper()
		res, err := h.client.Create(ctx, connect.NewRequest(annotationsv1.CreateRequest_builder{
			Text: proto.String(text), StartTime: timestamppb.New(at),
		}.Build()))
		if err != nil {
			t.Fatalf("Create %q: %v", text, err)
		}
		return res.Msg.GetAnnotation().GetId()
	}
	first := create("Launch", t0)
	second := create("Sale", t0.Add(time.Hour))

	page := list(1, "")
	if len(page.GetAnnotations()) != 1 || page.GetAnnotations()[0].GetId() != first || page.GetNextPageToken() == "" {
		t.Fatalf("first page = %v, token %q; want the first note and a token", page.GetAnnotations(), page.GetNextPageToken())
	}
	page = list(1, page.GetNextPageToken())
	if len(page.GetAnnotations()) != 1 || page.GetAnnotations()[0].GetId() != second || page.GetNextPageToken() != "" {
		t.Fatalf("second page = %v, token %q; want the second note and no token", page.GetAnnotations(), page.GetNextPageToken())
	}

	later := t0.Add(2 * time.Hour)
	res, err := h.client.Update(ctx, connect.NewRequest(annotationsv1.UpdateRequest_builder{
		Id: proto.String(first), Text: proto.String("Launch day"), StartTime: timestamppb.New(later),
	}.Build()))
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if a := res.Msg.GetAnnotation(); a.GetText() != "Launch day" || !a.GetStartTime().AsTime().Equal(later) {
		t.Errorf("Update = %q at %v, want Launch day at %v", a.GetText(), a.GetStartTime().AsTime(), later)
	}

	if _, err := h.client.Delete(ctx, connect.NewRequest(annotationsv1.DeleteRequest_builder{Id: proto.String(second)}.Build())); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if notes := list(0, "").GetAnnotations(); len(notes) != 1 || notes[0].GetId() != first {
		t.Errorf("after Delete, List = %v, want only the first note", notes)
	}

	burst, _, err := coreannotations.NewService(h.pg).CreateBurstNote(ctx, h.project, "k", "Likely automated",
		coreannotations.Span{Start: t0, End: t0.Add(time.Minute)}, t0, coreannotations.Live{}, annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(60)}.Build())
	if err != nil {
		t.Fatalf("CreateBurstNote: %v", err)
	}
	_, err = h.client.Update(ctx, connect.NewRequest(annotationsv1.UpdateRequest_builder{
		Id: proto.String(burst), Text: proto.String("Edited"), StartTime: timestamppb.New(t0),
	}.Build()))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Update of a burst note = %v, want FailedPrecondition", err)
	}
	_, err = h.client.Delete(ctx, connect.NewRequest(annotationsv1.DeleteRequest_builder{Id: proto.String(xid.New().String())}.Build()))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Delete of an unknown id = %v, want NotFound", err)
	}
}
