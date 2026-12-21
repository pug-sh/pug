package rpc

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"

	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/correlation"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	orgsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/orgs/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/orgs/v1/orgsv1connect"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1/insightsv1connect"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

type tenantCaptureHandler struct {
	mu      sync.Mutex
	tenants []correlation.Tenant
	levels  []slog.Level
}

func (h *tenantCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *tenantCaptureHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "rpc ok" || r.Message == "rpc error" {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.tenants = append(h.tenants, correlation.TenantFromContext(ctx))
		h.levels = append(h.levels, r.Level)
	}
	return nil
}
func (h *tenantCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *tenantCaptureHandler) WithGroup(string) slog.Handler      { return h }

func (h *tenantCaptureHandler) got() []correlation.Tenant {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.tenants
}

func (h *tenantCaptureHandler) gotLevels() []slog.Level {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.levels
}

// recordChain returns HandlerOptions wired to capture each access log's tenant and
// the server span.
func recordChain(t *testing.T, lookup memberRoleLookup) (connect.HandlerOption, *tenantCaptureHandler, *tracetest.InMemoryExporter) {
	t.Helper()
	logs := &tenantCaptureHandler{}
	old := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(old) })

	spans := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel, err := otelconnect.NewInterceptor(otelconnect.WithTracerProvider(tp))
	if err != nil {
		t.Fatalf("otelconnect.NewInterceptor: %v", err)
	}
	return HandlerOptions(otel, mustAuthorizer(t), lookup), logs, spans
}

func serveAs(t *testing.T, principal *Principal, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(authn.SetInfo(r.Context(), principal)))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// cancelingRoleLookup is a client leaving during the role lookup, whose failed read
// records the cancel, as GetMemberRole does.
type cancelingRoleLookup struct{ cancel context.CancelFunc }

func (l *cancelingRoleLookup) GetMemberRole(ctx context.Context, _, _ string) (coreorgs.Role, error) {
	l.cancel()
	telemetry.RecordError(ctx, ctx.Err())
	return "", ctx.Err()
}

func onlySpanAttrs(t *testing.T, spans *tracetest.InMemoryExporter) map[string]string {
	t.Helper()
	got := spans.GetSpans()
	if len(got) != 1 {
		t.Fatalf("recorded %d spans, want the one server span", len(got))
	}
	return spanAttrs(got[0])
}

// TestHandlerOptions_rejectedRequestLogsTenant pins the chain order: PrincipalInterceptor
// must run inside otel, or the server span loses the principal, and before validate,
// or a request that fails validation logs no tenant.
func TestHandlerOptions_rejectedRequestLogsTenant(t *testing.T) {
	opts, logs, spans := recordChain(t, fakeRoleLookup{})
	_, handler := profilesv1connect.NewProfilesServiceHandler(profilesv1connect.UnimplementedProfilesServiceHandler{}, opts)
	srv := serveAs(t, &Principal{
		AuthType: AuthTypePrivateKey,
		Project:  &dbread.Project{ID: "proj-1", OrgID: "org-1"},
	}, handler)

	_, err := profilesv1connect.NewProfilesServiceClient(srv.Client(), srv.URL).
		Get(context.Background(), connect.NewRequest(&profilesv1.GetRequest{}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument from validate", connect.CodeOf(err))
	}

	want := correlation.Tenant{OrgID: "org-1", ProjectID: "proj-1"}
	if got := logs.got(); len(got) != 1 || got[0] != want {
		t.Errorf("access log tenants = %+v, want one with %+v", got, want)
	}
	attrs := onlySpanAttrs(t, spans)
	for k, v := range map[string]string{"auth.type": "priv_key", "org.id": "org-1", "project.id": "proj-1"} {
		if attrs[k] != v {
			t.Errorf("span %s = %q, want %q", k, attrs[k], v)
		}
	}
}

// TestHandlerOptions_validatesStreamingRequest covers the path validate takes on a
// streaming RPC, where it checks the request as the handler receives it. List
// relies on it for page_size's cap and doesn't check the size again.
func TestHandlerOptions_validatesStreamingRequest(t *testing.T) {
	opts, _, _ := recordChain(t, fakeRoleLookup{})
	_, handler := profilesv1connect.NewProfilesServiceHandler(profilesv1connect.UnimplementedProfilesServiceHandler{}, opts)
	srv := serveAs(t, &Principal{
		AuthType: AuthTypePrivateKey,
		Project:  &dbread.Project{ID: "proj-1", OrgID: "org-1"},
	}, handler)

	stream, err := profilesv1connect.NewProfilesServiceClient(srv.Client(), srv.URL).
		List(context.Background(), connect.NewRequest(profilesv1.ListRequest_builder{PageSize: proto.Int32(1001)}.Build()))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if stream.Receive() {
		t.Fatal("List answered a page_size over the cap")
	}
	if code := connect.CodeOf(stream.Err()); code != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument from validate", code)
	}
}

// TestHandlerOptions_orgRPCNamesOnlyAuthorizedOrg: the chain gates an org RPC, and
// its logs and span name the message's org once authorized, never the x-project-id
// project the caller sent.
func TestHandlerOptions_orgRPCNamesOnlyAuthorizedOrg(t *testing.T) {
	tests := []struct {
		name     string
		lookup   fakeRoleLookup
		wantCode connect.Code
		want     correlation.Tenant
	}{
		{name: "refused", lookup: fakeRoleLookup{err: coreorgs.ErrMemberNotFound}, wantCode: connect.CodePermissionDenied},
		{name: "authorized", lookup: fakeRoleLookup{role: coreorgs.RoleViewer}, wantCode: connect.CodeUnimplemented, want: correlation.Tenant{OrgID: "org-9"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts, logs, spans := recordChain(t, tt.lookup)
			_, handler := orgsv1connect.NewOrgsServiceHandler(orgsv1connect.UnimplementedOrgsServiceHandler{}, opts)
			srv := serveAs(t, &Principal{
				AuthType: AuthTypeJWT,
				Customer: &dbread.Customer{ID: "cust-1"},
				Project:  &dbread.Project{ID: "proj-1", OrgID: "org-1"},
			}, handler)

			_, err := orgsv1connect.NewOrgsServiceClient(srv.Client(), srv.URL).
				ListMembers(context.Background(), connect.NewRequest(orgsv1.ListMembersRequest_builder{OrgId: proto.String("org-9")}.Build()))
			if connect.CodeOf(err) != tt.wantCode {
				t.Fatalf("code = %v, want %v", connect.CodeOf(err), tt.wantCode)
			}

			if got := logs.got(); len(got) != 1 || got[0] != tt.want {
				t.Errorf("access log tenants = %+v, want one with %+v", got, tt.want)
			}
			attrs := onlySpanAttrs(t, spans)
			if attrs["org.id"] != tt.want.OrgID {
				t.Errorf("span org.id = %q, want %q", attrs["org.id"], tt.want.OrgID)
			}
			if got, ok := attrs["project.id"]; ok {
				t.Errorf("span project.id = %q, want none", got)
			}
		})
	}
}

// TestHandlerOptions_canceledRequestIsNotAServerError replays trace
// c4182c606000f6a01c82e9dd44ff8c97: a cancel during the authz role lookup answered
// INTERNAL, logged the access line at ERROR and left the server span red.
func TestHandlerOptions_canceledRequestIsNotAServerError(t *testing.T) {
	lookup := &cancelingRoleLookup{}
	opts, logs, spans := recordChain(t, lookup)
	_, handler := orgsv1connect.NewOrgsServiceHandler(orgsv1connect.UnimplementedOrgsServiceHandler{}, opts)
	srv := serveAs(t, &Principal{AuthType: AuthTypeJWT, Customer: &dbread.Customer{ID: "cust-1"}},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			lookup.cancel = cancel
			handler.ServeHTTP(w, r.WithContext(ctx))
		}))

	_, err := orgsv1connect.NewOrgsServiceClient(srv.Client(), srv.URL).
		ListMembers(context.Background(), connect.NewRequest(orgsv1.ListMembersRequest_builder{OrgId: proto.String("org-9")}.Build()))
	if connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("code = %v, want Canceled", connect.CodeOf(err))
	}

	got := spans.GetSpans()
	if len(got) != 1 {
		t.Fatalf("recorded %d spans, want the one server span", len(got))
	}
	if got[0].Status.Code == codes.Error {
		t.Errorf("server span status = Error (%q), want not an error", got[0].Status.Description)
	}
	for _, e := range got[0].Events {
		if e.Name == "exception" {
			t.Errorf("server span has an exception event: %v", e.Attributes)
		}
	}
	if levels := logs.gotLevels(); len(levels) != 1 || levels[0] != slog.LevelWarn {
		t.Errorf("access log levels = %v, want one WARN", levels)
	}
}

// TestHandlerOptions_refusesWithTheFirstBrokenRule: validation stops at a request's
// first broken rule, so an empty Query, which leaves three required fields out, is
// refused naming one.
func TestHandlerOptions_refusesWithTheFirstBrokenRule(t *testing.T) {
	opts, _, _ := recordChain(t, fakeRoleLookup{})
	_, handler := insightsv1connect.NewInsightsServiceHandler(insightsv1connect.UnimplementedInsightsServiceHandler{}, opts)
	srv := serveAs(t, &Principal{
		AuthType: AuthTypePrivateKey,
		Project:  &dbread.Project{ID: "proj-1", OrgID: "org-1"},
	}, handler)

	_, err := insightsv1connect.NewInsightsServiceClient(srv.Client(), srv.URL).
		Query(context.Background(), connect.NewRequest(&insightsv1.QueryRequest{}))
	cerr, ok := errors.AsType[*connect.Error](err)
	if !ok || cerr.Code() != connect.CodeInvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument from validate", err)
	}
	var fields []string
	for _, d := range cerr.Details() {
		if msg, err := d.Value(); err == nil {
			if br, ok := msg.(*errdetails.BadRequest); ok {
				for _, fv := range br.GetFieldViolations() {
					fields = append(fields, fv.GetField())
				}
			}
		}
	}
	if want := []string{"spec"}; !slices.Equal(fields, want) {
		t.Errorf("BadRequest names %q, want %q", fields, want)
	}
}

// The interceptor's validator stops at a request's first broken rule: a spec with a
// million empty filters in a group, or a million values over the length limit, is
// refused with one violation, in little time and memory.
func TestFailFastValidatorStopsAtTheFirstBrokenRule(t *testing.T) {
	empty := make([]*commonv1.PropertyFilter, 1_000_000)
	for i := range empty {
		empty[i] = &commonv1.PropertyFilter{}
	}
	value := long(1025)
	tooLong := make([]string, 1_000_000)
	for i := range tooLong {
		tooLong[i] = value
	}
	tests := []struct {
		name string
		req  *insightsv1.QueryRequest
		want string
	}{
		{
			name: "a million empty filters",
			req: trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.SetFilterGroups([]*insightsv1.FilterGroup{groupOf(empty...)})
			}),
			want: "spec.filter_groups.filters: repeated.max_items",
		},
		{
			name: "a million values over the length limit",
			req: trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.SetFilterGroups([]*insightsv1.FilterGroup{groupOf(inFilter(tooLong...))})
			}),
			want: "spec.filter_groups.filters.values: repeated.max_items",
		},
	}
	// The validator compiles a message's rules on first use; do it off the clock.
	_ = failFastValidator{}.Validate(trendsQuery(func(*insightsv1.InsightQuerySpec) {}))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			start := time.Now()
			err := failFastValidator{}.Validate(tt.req)
			took := time.Since(start)
			runtime.ReadMemStats(&after)
			if got := brokenRules(err); len(got) != 1 || got[0] != tt.want {
				t.Fatalf("broke %d rules, first %q, want only %q", len(got), got[:min(len(got), 1)], tt.want)
			}
			if took > time.Second {
				t.Errorf("took %v, want under a second", took)
			}
			if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 1<<20 {
				t.Errorf("allocated %d bytes, want under 1 MiB", alloc)
			}
		})
	}
}
