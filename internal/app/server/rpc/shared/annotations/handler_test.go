package annotations

import (
	"context"
	"fmt"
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
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	sharedannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1/sharedannotationsv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// harness is a project of Ada's, and another in the same org.
type harness struct {
	pg       *pgxpool.Pool
	core     *coreannotations.Service
	project  string
	other    string
	customer string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t).PgW
	h := &harness{
		pg:       pg,
		core:     coreannotations.NewService(pg),
		project:  xid.New().String(),
		other:    xid.New().String(),
		customer: xid.New().String(),
	}
	org := xid.New().String()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{h.project, org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'other')", []any{h.other, org}},
		{"insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Ada', 'ada@example.com', '', '')", []any{h.customer}},
	} {
		if _, err := pg.Exec(t.Context(), s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}
	return h
}

// client serves the API over HTTP to Ada on her project: through the app at clientHost, or from the dashboard when it
// is empty.
func (h *harness) client(t *testing.T, clientHost string) sharedannotationsv1connect.AnnotationsServiceClient {
	t.Helper()
	principal := &rpc.Principal{
		AuthType: rpc.AuthTypeJWT,
		Customer: &dbread.Customer{ID: h.customer, DisplayName: "Ada"},
		Project:  &dbread.Project{ID: h.project},
	}
	if clientHost != "" {
		principal.AuthType, principal.GrantID, principal.ClientHost = rpc.AuthTypeMCPToken, "grant-1", clientHost
	}
	path, handler := sharedannotationsv1connect.NewAnnotationsServiceHandler(
		NewServer(h.core),
		connect.WithInterceptors(rpc.ErrorInterceptor(), validate.NewInterceptor(validate.WithoutErrorDetails())),
	)
	auth := authn.NewMiddleware(func(context.Context, *http.Request) (any, error) { return principal, nil })
	mux := http.NewServeMux()
	mux.Handle(path, auth.Wrap(handler))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return sharedannotationsv1connect.NewAnnotationsServiceClient(server.Client(), server.URL)
}

var t0 = time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)

// texts lists [t0, t0+span) and returns the notes' texts and the next page's token.
func texts(t *testing.T, client sharedannotationsv1connect.AnnotationsServiceClient, span time.Duration, pageSize int32, token string) ([]string, string) {
	t.Helper()
	b := sharedannotationsv1.ListRequest_builder{
		StartTime: timestamppb.New(t0),
		EndTime:   timestamppb.New(t0.Add(span)),
		PageToken: proto.String(token),
	}
	if pageSize != 0 {
		b.PageSize = proto.Int32(pageSize)
	}
	resp, err := client.List(t.Context(), connect.NewRequest(b.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var out []string
	for _, n := range resp.Msg.GetAnnotations() {
		out = append(out, n.GetText())
	}
	return out, resp.Msg.GetNextPageToken()
}

func TestListPages(t *testing.T) {
	h := newHarness(t)
	client := h.client(t, "")
	for i := range 51 {
		note := coreannotations.PersonNote{Text: fmt.Sprintf("Note %d", i), Start: t0.Add(time.Duration(i) * time.Minute)}
		if _, err := h.core.Create(t.Context(), h.project, h.customer, note); err != nil {
			t.Fatalf("Create: %v", err)
		}
	}

	first, token := texts(t, client, 2*time.Minute, 1, "")
	if len(first) != 1 || first[0] != "Note 0" || token == "" {
		t.Fatalf("first page of one = %q and token %q, want Note 0 and a token", first, token)
	}
	second, token := texts(t, client, 2*time.Minute, 1, token)
	if len(second) != 1 || second[0] != "Note 1" || token != "" {
		t.Errorf("last page of one = %q and token %q, want Note 1 and no token", second, token)
	}

	page, token := texts(t, client, time.Hour, 0, "")
	if len(page) != 50 || token == "" {
		t.Errorf("a page with no page_size holds %d of 51 notes and token %q, want 50 and a token", len(page), token)
	}
}
