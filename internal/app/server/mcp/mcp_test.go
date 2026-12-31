package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
	findingsrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/findings"
	insightsrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/insights"
	sharedtrackinghealthrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/trackinghealth"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/authz"
	corefindings "github.com/pug-sh/pug/internal/core/findings"
	coregoals "github.com/pug-sh/pug/internal/core/goals"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	"github.com/pug-sh/pug/internal/core/mcpgrants"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	coretrackinghealth "github.com/pug-sh/pug/internal/core/trackinghealth"
	"github.com/pug-sh/pug/internal/core/weeksummary"
	"github.com/pug-sh/pug/internal/correlation"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1/activityv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1/findingsv1connect"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1/insightsv1connect"
	insightsv1mcp "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1/insightsv1mcp"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	profilesv1mcp "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1mcp"
	sharedprojectsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/projects/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/projects/v1/sharedprojectsv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1/sharedtrackinghealthv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
	mcpruntime "github.com/redpanda-data/protoc-gen-go-mcp/pkg/runtime"
	"google.golang.org/protobuf/proto"
)

const (
	testPrivateKey  = "prv_testkey"
	otherPrivateKey = "prv_otherkey"
	testAccessToken = "mcp_at_testtoken"
)

var (
	keyCredential   = credential{pogrpc.HeaderAPIKey, testPrivateKey}
	tokenCredential = credential{"Authorization", "Bearer " + testAccessToken}
)

// testJWTKey signs the dashboard tokens the shared services accept, so the /mcp
// rejection tests can present a genuinely valid dashboard credential rather than
// a malformed one.
var testJWTKey = []byte("test-jwt-key")

// signDashboardJWT mints a real dashboard access token, the exact shape WithJWTAuth
// accepts.
func signDashboardJWT(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	claims["aud"] = coreauth.Audience
	claims["iss"] = coreauth.Issuer
	claims["exp"] = time.Now().Add(time.Hour).Unix()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(testJWTKey)
	if err != nil {
		t.Fatalf("sign dashboard JWT: %v", err)
	}
	return signed
}

// curatedToolNames is the pinned public contract: exactly the tools /mcp exposes.
// Kept as a literal (deliberately NOT derived from toolPolicy) so an accidental
// edit to the policy table is caught here; a derived list would pass tautologically.
var curatedToolNames = []string{
	"check_tracking_health",
	"create_annotation",
	"create_goal",
	"delete_annotation",
	"delete_goal",
	"explain_change",
	"explore_events",
	"get_activity_feed",
	"get_activity_filter_schema",
	"get_activity_heatmap",
	"get_activity_property_values",
	"get_dashboard",
	"get_deletion_request",
	"get_insights_filter_schema",
	"get_insights_property_values",
	"get_profile",
	"get_profile_by_external_id",
	"get_profile_sessions",
	"get_profile_stats",
	"list_annotations",
	"list_dashboards",
	"list_email_subscriptions",
	"list_goals",
	"list_ideas",
	"list_projects",
	"preview_goal",
	"query_insights",
	"suggest_goals",
	"summarize_week",
	"update_annotation",
	"update_email_subscription",
	"update_goal",
	"upsert_dashboard",
}

// writingTools are the tools that change data, pinned as a literal for the same
// reason. Every other tool must be read-only.
var writingTools = []string{
	"create_annotation", "create_goal", "delete_annotation", "delete_goal", "update_annotation", "update_email_subscription", "update_goal",
	"upsert_dashboard",
}

// maxGuidance is where clients cut a tool's description, and the server's instructions, without saying so.
const maxGuidance = 4096

// ---------- stubs ----------

// stubKeyLookup resolves each private key in keys to its project. A project no
// longer carries its keys on its own row, so the pairing lives here instead.
type stubKeyLookup struct {
	keys map[string]dbread.Project
}

func (s *stubKeyLookup) GetProjectByPublicApiKey(context.Context, string) (dbread.Project, error) {
	return dbread.Project{}, pgx.ErrNoRows
}

func (s *stubKeyLookup) GetProjectByPrivateApiKey(_ context.Context, key string) (dbread.Project, error) {
	if p, ok := s.keys[key]; ok {
		return p, nil
	}
	return dbread.Project{}, pgx.ErrNoRows
}

func (s *stubKeyLookup) InvalidateProjectKeys(context.Context, string, ...string) {}

// stubTokens resolves testAccessToken to a person whose grant reads proj-mcp.
type stubTokens struct{}

func (stubTokens) ResolveAccessToken(_ context.Context, token string) (mcpgrants.Access, error) {
	if token != testAccessToken {
		return mcpgrants.Access{}, mcpgrants.ErrInvalidToken
	}
	return mcpgrants.Access{GrantID: "grant-mcp", Customer: dbread.Customer{ID: "cust-mcp"}}, nil
}

func (stubTokens) ResolveProject(_ context.Context, grantID, projectID string) (dbread.Project, error) {
	if grantID != "grant-mcp" || projectID != "proj-mcp" {
		return dbread.Project{}, mcpgrants.ErrProjectNotFound
	}
	return dbread.Project{ID: "proj-mcp", OrgID: "org-mcp"}, nil
}

// stubRoleLookup satisfies the authz interceptor's memberRoleLookup. On the
// private-key path the interceptor short-circuits without a role lookup, so this
// must never be called.
type stubRoleLookup struct{}

func (stubRoleLookup) GetMemberRole(context.Context, string, string) (coreorgs.Role, error) {
	return coreorgs.Role(""), errors.New("role lookup must not run on the private-key path")
}

type stubInsights struct {
	insightsv1connect.UnimplementedInsightsServiceHandler
	queryCalls int
	lastQuery  *insightsv1.QueryRequest
}

func (s *stubInsights) Query(_ context.Context, req *connect.Request[insightsv1.QueryRequest]) (*connect.Response[insightsv1.QueryResponse], error) {
	s.queryCalls++
	s.lastQuery = req.Msg
	return connect.NewResponse(&insightsv1.QueryResponse{}), nil
}

type stubActivity struct {
	activityv1connect.UnimplementedActivityServiceHandler
}

// stubProjects lists the key's own project, as the real handler does for a key.
type stubProjects struct {
	sharedprojectsv1connect.UnimplementedProjectsServiceHandler
}

func (stubProjects) List(ctx context.Context, _ *connect.Request[sharedprojectsv1.ListRequest]) (*connect.Response[sharedprojectsv1.ListResponse], error) {
	p, err := pogrpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(sharedprojectsv1.ListResponse_builder{Projects: []*sharedprojectsv1.Project{sharedprojectsv1.Project_builder{Id: proto.String(p.Project.ID)}.Build()}}.Build()), nil
}

type stubProfiles struct {
	profilesv1connect.UnimplementedProfilesServiceHandler
	gotID       string
	sawProject  bool
	principal   *pogrpc.Principal
	sawDeadline bool
	getResp     *profilesv1.GetResponse // if set, returned from Get
	getErr      error                   // if set, returned from Get (takes precedence)
	getPanic    bool                    // if set, Get panics (takes precedence over all)
}

func (s *stubProfiles) Get(ctx context.Context, req *connect.Request[profilesv1.GetRequest]) (*connect.Response[profilesv1.GetResponse], error) {
	s.gotID = req.Msg.GetId()
	if p, err := pogrpc.MustGetPrincipalWithProject(ctx); err == nil && p.Project != nil {
		s.sawProject = true
		s.principal = p
	}
	_, s.sawDeadline = ctx.Deadline()
	if s.getPanic {
		// Stands in for a latent nil deref / nil-map write / out-of-range index in a
		// real handler, the class of bug an LLM's arbitrary-but-schema-valid arguments
		// are most likely to find. Reached through /mcp it unwinds on a go-sdk jsonrpc2
		// goroutine that net/http's per-connection recover does not cover, so without
		// containment it kills the process.
		panic("simulated handler bug")
	}
	if s.getErr != nil {
		return nil, s.getErr
	}
	if s.getResp != nil {
		return connect.NewResponse(s.getResp), nil
	}
	return connect.NewResponse(&profilesv1.GetResponse{}), nil
}

// ---------- harness ----------

type testDeps struct {
	server   *httptest.Server
	insights *stubInsights
	profiles *stubProfiles
	sent     *recordingSender
}

func newTestServer(t *testing.T) testDeps {
	t.Helper()
	return newTestServerWith(t, OAuth{})
}

func newTestServerWith(t *testing.T, oauth OAuth) testDeps {
	t.Helper()
	insights := &stubInsights{}
	deps := newTestServerServing(t, oauth, insights, findingsv1connect.UnimplementedFindingsServiceHandler{},
		sharedtrackinghealthv1connect.UnimplementedTrackingHealthServiceHandler{})
	deps.insights = insights
	return deps
}

func newTestServerServing(
	t *testing.T,
	oauth OAuth,
	insights insightsv1connect.InsightsServiceHandler,
	findings findingsv1connect.FindingsServiceHandler,
	health sharedtrackinghealthv1connect.TrackingHealthServiceHandler,
) testDeps {
	t.Helper()

	profiles := &stubProfiles{}
	repo := &stubKeyLookup{keys: map[string]dbread.Project{
		testPrivateKey: {
			ID: "proj-mcp", OrgID: "org-mcp", ReportingTimezone: "UTC",
			CreateTime: pgtype.Timestamptz{Time: time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC), Valid: true},
		},
		otherPrivateKey: {ID: "proj-other", OrgID: "org-other"},
	}}

	authorizer, err := authz.NewAuthorizer()
	if err != nil {
		t.Fatalf("authz.NewAuthorizer: %v", err)
	}

	// The production handler options, with otel on the global no-op provider.
	// validate proves protovalidate runs on the loopback path; authz proves the
	// API-key no-op path; principal proves the handler sees an authenticated
	// Principal; WithRecover lets TestE2E_HandlerPanicSurfacesAsToolError exercise
	// the real panic containment rather than a harness-only approximation.
	otelInterceptor, err := otelconnect.NewInterceptor()
	if err != nil {
		t.Fatalf("otelconnect.NewInterceptor: %v", err)
	}
	handlerOpts := pogrpc.HandlerOptions(otelInterceptor, authorizer, stubRoleLookup{})

	mux := http.NewServeMux()
	// The shared services keep dual auth, as in production, so the /mcp JWT-rejection
	// test has teeth: a JWT these handlers accept must still be refused at /mcp.
	sharedMW := authn.NewMiddleware(pogrpc.WithDualAuth(testJWTKey, nil, repo, oauth.Grants))

	sp, sh := sharedprojectsv1connect.NewProjectsServiceHandler(stubProjects{}, handlerOpts)
	mux.Handle(sp, sharedMW.Wrap(sh))
	ip, ih := insightsv1connect.NewInsightsServiceHandler(insights, handlerOpts)
	mux.Handle(ip, sharedMW.Wrap(ih))
	fp, fh := findingsv1connect.NewFindingsServiceHandler(findings, handlerOpts)
	mux.Handle(fp, sharedMW.Wrap(fh))
	hp, hh := sharedtrackinghealthv1connect.NewTrackingHealthServiceHandler(health, handlerOpts)
	mux.Handle(hp, sharedMW.Wrap(hh))
	ap, ah := activityv1connect.NewActivityServiceHandler(&stubActivity{}, handlerOpts)
	mux.Handle(ap, sharedMW.Wrap(ah))
	pp, ph := profilesv1connect.NewProfilesServiceHandler(profiles, handlerOpts)
	mux.Handle(pp, sharedMW.Wrap(ph))

	// Identical to the production call in server.start: Mount builds the handler and
	// the auth boundary itself, so tests can't wire /mcp differently.
	sent := &recordingSender{}
	if err := Mount(mux, mux, repo, oauth, sent); err != nil {
		t.Fatalf("Mount: %v", err)
	}

	srv := httptest.NewServer(pogrpc.WithCorrelationID(mux))
	t.Cleanup(srv.Close)
	return testDeps{server: srv, profiles: profiles, sent: sent}
}

type headerRoundTripper struct {
	base        http.RoundTripper
	name, value string
}

func (h headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(h.name, h.value)
	return h.base.RoundTrip(req)
}

func connectMCP(t *testing.T, endpoint, header, value string) (*gomcp.ClientSession, context.Context) {
	t.Helper()
	transport := &gomcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           &http.Client{Transport: headerRoundTripper{base: http.DefaultTransport, name: header, value: value}},
		DisableStandaloneSSE: true,
	}
	client := gomcp.NewClient(&gomcp.Implementation{Name: "test", Version: "0"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, ctx
}

func toolText(res *gomcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*gomcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// callTool calls a tool about proj-mcp and reads what it answers into answer.
func callTool(ctx context.Context, t *testing.T, session *gomcp.ClientSession, tool string, args map[string]any, answer any) {
	t.Helper()
	args["project_id"] = "proj-mcp"
	res, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	if res.IsError {
		t.Fatalf("%s: %s", tool, toolText(res))
	}
	if err := json.Unmarshal([]byte(toolText(res)), answer); err != nil {
		t.Fatalf("%s answered %s: %v", tool, toolText(res), err)
	}
}

// ---------- e2e ----------

func TestE2E_ToolsListPinsCuratedNames(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	got := make([]string, 0, len(res.Tools))
	for _, tl := range res.Tools {
		got = append(got, tl.Name)
	}
	sort.Strings(got)

	if strings.Join(got, ",") != strings.Join(curatedToolNames, ",") {
		t.Errorf("tools/list =\n  %v\nwant\n  %v", got, curatedToolNames)
	}
}

// Claude's connector directory requires a title on every tool, and ChatGPT's requires
// readOnlyHint, destructiveHint and openWorldHint set explicitly on every tool.
func TestE2E_ToolsAreTitledAndAnnotated(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	byTitle := make(map[string]string)
	for _, tl := range res.Tools {
		if tl.Title == "" {
			t.Errorf("tool %q has no title", tl.Name)
		}
		if tl.Description == "" {
			t.Errorf("tool %q has no description", tl.Name)
		}
		if n := utf8.RuneCountInString(tl.Description); n > maxGuidance {
			t.Errorf("tool %q has a description of %d characters, and clients cut it at %d", tl.Name, n, maxGuidance)
		}
		if prev, dup := byTitle[tl.Title]; dup {
			t.Errorf("tools %q and %q share the title %q", prev, tl.Name, tl.Title)
		}
		byTitle[tl.Title] = tl.Name

		a := tl.Annotations
		if a == nil {
			t.Errorf("tool %q has no annotations", tl.Name)
			continue
		}
		if a.Title != tl.Title {
			t.Errorf("tool %q: annotations.title = %q, want %q", tl.Name, a.Title, tl.Title)
		}
		writes := slices.Contains(writingTools, tl.Name)
		if a.ReadOnlyHint == writes {
			t.Errorf("tool %q: readOnlyHint = %v, want %v", tl.Name, a.ReadOnlyHint, !writes)
		}
		if a.DestructiveHint == nil || *a.DestructiveHint != writes {
			t.Errorf("tool %q: destructiveHint must be explicitly %v", tl.Name, writes)
		}
		if a.OpenWorldHint == nil || *a.OpenWorldHint {
			t.Errorf("tool %q: openWorldHint must be explicitly false", tl.Name)
		}
	}
}

func TestE2E_GetProfileHappyPath(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "get_profile",
		Arguments: map[string]any{"id": "user-123"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("expected success, got tool error: %s", toolText(res))
	}
	if deps.profiles.gotID != "user-123" {
		t.Errorf("handler saw id %q, want %q", deps.profiles.gotID, "user-123")
	}
	if !deps.profiles.sawProject {
		t.Error("handler did not see an authenticated Principal with a Project")
	}
}

// Every tool reads one project, so each takes project_id, except list_projects,
// which names them. Required, so a model never leaves it out of a token call.
func TestE2E_ProjectScopedToolsTakeProjectID(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tl := range res.Tools {
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		raw, err := json.Marshal(tl.InputSchema)
		if err != nil || json.Unmarshal(raw, &schema) != nil {
			t.Fatalf("tool %q: unreadable input schema %s (%v)", tl.Name, raw, err)
		}
		_, takes := schema.Properties["project_id"]
		if takes != (tl.Name != "list_projects") {
			t.Errorf("tool %q takes project_id = %v, want %v", tl.Name, takes, !takes)
		}
		if requires := slices.Contains(schema.Required, "project_id"); requires != takes {
			t.Errorf("tool %q requires project_id = %v, want %v", tl.Name, requires, takes)
		}
	}
}

// A model reads every argument its schema leaves out of required as optional, so
// each tool must list what protovalidate requires, and nothing else.
func TestE2E_InputSchemasRequireValidatedFields(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	generated := make(map[string]string)
	for name, d := range toolPolicy {
		generated[d.curated] = name
	}
	requests := requestMessages()

	type object struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Items      json.RawMessage            `json:"items"`
		Required   []string                   `json:"required"`
	}
	read := func(raw []byte) object {
		t.Helper()
		var o object
		if err := json.Unmarshal(raw, &o); err != nil {
			t.Fatalf("unreadable schema %s: %v", raw, err)
		}
		return o
	}
	inputs := make(map[string]object)
	for _, tl := range res.Tools {
		raw, err := json.Marshal(tl.InputSchema)
		if err != nil {
			t.Fatalf("tool %q: %v", tl.Name, err)
		}
		request, ok := requests[generated[tl.Name]]
		if !ok {
			t.Fatalf("tool %q: no request message", tl.Name)
		}

		var want []string
		for i := range request.Fields().Len() {
			fd := request.Fields().Get(i)
			if o := fd.ContainingOneof(); o != nil && !o.IsSynthetic() {
				continue
			}
			if rules, _ := proto.GetExtension(fd.Options(), validate.E_Field).(*validate.FieldRules); rules.GetRequired() {
				want = append(want, string(fd.Name()))
			}
		}
		if tl.Name != "list_projects" {
			want = append(want, "project_id")
		}
		got := read(raw).Required
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("tool %q requires %v, want %v", tl.Name, got, want)
		}
		inputs[tl.Name] = read(raw)
	}

	input := func(tool string) object {
		t.Helper()
		o, ok := inputs[tool]
		if !ok {
			t.Fatalf("no tool %q", tool)
		}
		return o
	}
	// The loop finds each request message as required.go does, so pin one by hand.
	profile := input("get_profile").Required
	slices.Sort(profile)
	if !slices.Equal(profile, []string{"id", "project_id"}) {
		t.Errorf("get_profile requires %v, want [id project_id]", profile)
	}
	query := input("query_insights").Properties
	if spec := read(query["spec"]).Required; !slices.Contains(spec, "insight_type") {
		t.Errorf("query_insights spec requires %v, want insight_type among them", spec)
	}
	if window := read(query["time_range"]).Required; !slices.Equal(window, []string{"from", "to"}) {
		t.Errorf("query_insights time_range requires %v, want [from to]", window)
	}
	tile := read(read(input("upsert_dashboard").Properties["tiles"]).Items)
	if spec := read(tile.Properties["spec"]).Required; !slices.Contains(spec, "insight_type") {
		t.Errorf("upsert_dashboard tiles[].spec requires %v, want insight_type among them", spec)
	}
}

// A key reads its own project whether or not the call names it, and refuses any other.
func TestE2E_KeyReadsOnlyItsOwnProject(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)
	call := func(args map[string]any) *gomcp.CallToolResult {
		t.Helper()
		res, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "get_profile", Arguments: args})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		return res
	}

	if res := call(map[string]any{"id": "user-1", "project_id": "proj-mcp"}); res.IsError || deps.profiles.principal.Project.ID != "proj-mcp" {
		t.Errorf("naming its own project = %s on %+v, want proj-mcp read", toolText(res), deps.profiles.principal)
	}
	deps.profiles.gotID = ""
	res := call(map[string]any{"id": "user-2", "project_id": "proj-other"})
	if !res.IsError || !strings.Contains(toolText(res), "project not found or access denied") || deps.profiles.gotID != "" {
		t.Errorf("naming another project = %q (handler saw %q), want a refusal before the handler", toolText(res), deps.profiles.gotID)
	}

	listed, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "list_projects"})
	if err != nil || listed.IsError || !strings.Contains(toolText(listed), "proj-mcp") {
		t.Errorf("list_projects = %v, %v; want the key's project", listed, err)
	}
}

func TestE2E_GetProfileReturnsBody(t *testing.T) {
	deps := newTestServer(t)
	// A populated response must round-trip through the loopback responseRecorder
	// and the generated forwarder into readable MCP tool text: the adapter's
	// whole job. The empty-response happy path can't catch a dropped body/header.
	deps.profiles.getResp = profilesv1.GetResponse_builder{
		Profile: profilesv1.Profile_builder{
			Id:         proto.String("user-123"),
			ExternalId: proto.String("ext-abc"),
		}.Build(),
	}.Build()
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "get_profile",
		Arguments: map[string]any{"id": "user-123"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("expected success, got tool error: %s", toolText(res))
	}
	if text := toolText(res); !strings.Contains(text, "ext-abc") {
		t.Errorf("tool result %q does not carry the response body (external_id); loopback body round-trip broken", text)
	}
	if sc, err := json.Marshal(res.StructuredContent); err != nil || !strings.Contains(string(sc), "ext-abc") {
		t.Errorf("structured content %s does not carry the response body", sc)
	}
}

func TestE2E_GetProfileHandlerErrorSurfaces(t *testing.T) {
	deps := newTestServer(t)
	// A handler-returned connect error travels a different recorder path than a
	// pre-handler validation rejection (populated error body + connect status
	// mapping); it must still surface as a model-readable tool error, not a
	// swallowed success or a dropped connection.
	deps.profiles.getErr = connect.NewError(connect.CodeNotFound, errors.New("profile not found"))
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "get_profile",
		Arguments: map[string]any{"id": "user-404"},
	})
	if err != nil {
		t.Fatalf("CallTool returned a protocol error, want a tool error result: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected the handler error surfaced as a tool error, got success: %s", toolText(res))
	}
	if text := toolText(res); !strings.Contains(text, "profile not found") {
		t.Errorf("tool error text %q does not contain the handler error message", text)
	}
}

// TestE2E_HandlerPanicSurfacesAsToolError is the regression guard for the
// loopback's worst failure mode. A handler panic on the ordinary Connect path is
// contained by net/http's per-connection recover, but a tool call runs the
// handler on a go-sdk jsonrpc2 goroutine that recover never reaches, so an
// escaping panic took down the whole process (every tenant), remotely triggerable
// by any key or token holder. The panic must surface as a tool error and the
// process must live.
func TestE2E_HandlerPanicSurfacesAsToolError(t *testing.T) {
	deps := newTestServer(t)
	deps.profiles.getPanic = true
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "get_profile",
		Arguments: map[string]any{"id": "user-boom"},
	})
	if err != nil {
		t.Fatalf("CallTool returned a protocol error, want a tool error result: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected the handler panic surfaced as a tool error, got success: %s", toolText(res))
	}
	// The client must not be handed the panic value or a stack trace.
	if text := toolText(res); strings.Contains(text, "simulated handler bug") {
		t.Errorf("tool error text %q leaks the panic value; it must be a generic internal error", text)
	}
}

// TestLoopbackRecoversPanicOutsideConnect covers the second layer. connect's
// WithRecover only contains panics inside the Connect handler chain; a panic in
// the authn middleware or in mux routing unwinds past it and still reaches the
// jsonrpc2 goroutine. Do is the backstop that must catch anything, so it is
// exercised here against a raw panicking handler with no Connect chain at all.
//
// It is also the only place the sanitisation on this layer can be pinned.
// TestE2E_HandlerPanicSurfacesAsToolError panics *inside* a handler, so
// RecoverHandlerPanic contains it first and the recover here never runs; that test
// guards a path which is already safe. Only a panic from outside the Connect chain
// reaches the error Do builds, and runtime.HandleError renders that error straight
// into the tool text the model reads.
func TestLoopbackRecoversPanicOutsideConnect(t *testing.T) {
	lb := &loopbackClient{handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom outside the connect chain")
	})}

	req, err := http.NewRequestWithContext(
		correlation.WithID(withCredential(context.Background(), keyCredential), "test-correlation-id"),
		http.MethodPost, loopbackBaseURL+"/shared.x/Y", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	resp, doErr := lb.Do(req) // must not panic
	if doErr == nil {
		t.Fatal("Do returned nil error after a handler panic; the panic must be contained and reported")
	}
	if resp != nil {
		t.Errorf("Do returned a response alongside the panic error: %v", resp)
	}
	if strings.Contains(doErr.Error(), "boom outside the connect chain") {
		t.Errorf("error = %q leaks the panic value; it must be a generic internal error", doErr.Error())
	}
	// The id is what makes the sanitised error actionable: without it nothing ties the
	// model's "internal error" back to the log line holding the panic value and stack.
	if !strings.Contains(doErr.Error(), "test-correlation-id") {
		t.Errorf("error = %q, want it to carry the correlation id", doErr.Error())
	}
}

type tenantCaptureHandler struct {
	tenants []correlation.Tenant
	errs    []error
}

func (h *tenantCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *tenantCaptureHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "recovered panic in mcp loopback handler" {
		h.tenants = append(h.tenants, correlation.TenantFromContext(ctx))
		h.errs = append(h.errs, ctx.Err())
	}
	return nil
}
func (h *tenantCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *tenantCaptureHandler) WithGroup(string) slog.Handler      { return h }

func TestLoopbackPanicLogNamesTenant(t *testing.T) {
	logs := &tenantCaptureHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })

	lb := &loopbackClient{handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom outside the connect chain")
	})}
	ctx := authn.SetInfo(withCredential(context.Background(), keyCredential), &pogrpc.Principal{
		AuthType: pogrpc.AuthTypePrivateKey,
		Project:  &dbread.Project{ID: "proj-1", OrgID: "org-1"},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, loopbackBaseURL+"/shared.x/Y", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	if _, err := lb.Do(req); err == nil {
		t.Fatal("Do returned nil error after a handler panic")
	}
	want := correlation.Tenant{OrgID: "org-1", ProjectID: "proj-1"}
	if len(logs.tenants) != 1 || logs.tenants[0] != want {
		t.Errorf("panic log tenants = %+v, want one with %+v", logs.tenants, want)
	}
}

// Do's deferred timeout cancel runs before its recover, so the panic must be logged
// under a live context or the log handler would turn it into a WARN.
func TestLoopbackPanicLogsUnderALiveContext(t *testing.T) {
	logs := &tenantCaptureHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(prev) })

	lb := &loopbackClient{handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom outside the connect chain")
	})}
	req, err := http.NewRequestWithContext(
		correlation.WithID(withCredential(context.Background(), keyCredential), "test-correlation-id"),
		http.MethodPost, loopbackBaseURL+"/shared.x/Y", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	if _, err := lb.Do(req); err == nil {
		t.Fatal("Do returned nil error after a handler panic")
	}
	if len(logs.errs) != 1 || logs.errs[0] != nil {
		t.Errorf("panic log ctx errors = %v, want one live context", logs.errs)
	}
}

// TestPanicToolError pins the fallback branch the loopback test cannot reach: with no
// correlation id in context the message must degrade cleanly, not trail an empty
// "(correlation id: )".
func TestPanicToolError(t *testing.T) {
	got := panicToolError(context.Background()).Error()
	if !strings.Contains(got, "internal error") {
		t.Errorf("error = %q, want a generic internal error", got)
	}
	if strings.Contains(got, "correlation id") {
		t.Errorf("error = %q, want no correlation-id clause when the context carries none", got)
	}
}

func TestE2E_QueryInsightsValidationRejected(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	// Empty args violate the required spec/time_range/granularity constraints.
	res, err := session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "query_insights",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool returned a protocol error, want a tool error result: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected a validation tool error, got success: %s", toolText(res))
	}
	if text := toolText(res); !strings.Contains(text, "spec") {
		t.Errorf("validation error text %q does not mention the offending field", text)
	}
	if deps.insights.queryCalls != 0 {
		t.Errorf("handler was invoked %d times; validation must reject before the handler", deps.insights.queryCalls)
	}
}

// sessionStatsArgs is a valid query_insights call for session stats, with a
// comparison period.
func sessionStatsArgs() map[string]any {
	return map[string]any{
		"spec": map[string]any{
			"insight_type": "INSIGHT_TYPE_SESSION_STATS",
			"session": map[string]any{
				"metrics": []any{"SESSION_METRIC_BOUNCE_RATE", "SESSION_METRIC_SESSIONS"},
				"scope":   map[string]any{"kind": "page_view"},
			},
		},
		"time_range":            map[string]any{"from": "2026-01-02T00:00:00Z", "to": "2026-01-03T00:00:00Z"},
		"comparison_time_range": map[string]any{"from": "2026-01-01T00:00:00Z", "to": "2026-01-02T00:00:00Z"},
		"granularity":           "GRANULARITY_HOUR",
	}
}

func TestE2E_QueryInsightsSessionStatsReachesHandler(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "query_insights", Arguments: sessionStatsArgs()})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("expected success, got: %s", toolText(res))
	}
	got := deps.insights.lastQuery
	want := []insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE, insightsv1.SessionMetric_SESSION_METRIC_SESSIONS}
	if got == nil || !slices.Equal(got.GetSpec().GetSession().GetMetrics(), want) {
		t.Fatalf("handler saw metrics %v, want %v in that order", got.GetSpec().GetSession().GetMetrics(), want)
	}
	if !got.HasComparisonTimeRange() {
		t.Error("handler saw no comparison_time_range")
	}
}

// An agent gets the fields of an answer in alphabetical order, and a client can cut a long one short. So
// the link has to stand before the numbers.
func TestE2E_QueryInsightsLinksItsChartFirst(t *testing.T) {
	executor := coreinsights.NewExecutor(insightstest.Empty{})
	deps := newTestServerServing(t, OAuth{},
		insightsrpc.NewServer(coreinsights.NewService(executor, insightstest.NoRedis()), executor, "https://app.example.com"),
		findingsv1connect.UnimplementedFindingsServiceHandler{},
		sharedtrackinghealthv1connect.UnimplementedTrackingHealthServiceHandler{})
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "query_insights", Arguments: map[string]any{
		"spec": map[string]any{
			"insight_type": "INSIGHT_TYPE_TRENDS",
			"events":       []any{map[string]any{"event": map[string]any{"kind": "signup"}}},
		},
		"time_range":  map[string]any{"from": "2026-12-01T00:00:00Z", "to": "2026-12-02T00:00:00Z"},
		"granularity": "GRANULARITY_HOUR",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"chart_url":"https://app.example.com/p/proj-mcp/insights/open#q=`; !strings.HasPrefix(toolText(res), want) {
		t.Errorf("the tool answered %q, want it to start with %q", toolText(res), want)
	}
}

// The agent can only ask for less if the tool error tells it to.
func TestE2E_AQueryAtItsLimitTellsTheAgent(t *testing.T) {
	executor := coreinsights.NewExecutor(insightstest.OverMemory{})
	deps := newTestServerServing(t, OAuth{},
		insightsrpc.NewServer(coreinsights.NewService(executor, insightstest.NoRedis()), executor, ""),
		findingsv1connect.UnimplementedFindingsServiceHandler{},
		sharedtrackinghealthv1connect.UnimplementedTrackingHealthServiceHandler{})
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "query_insights", Arguments: sessionStatsArgs()})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(toolText(res), insightstest.TooMuchMemory) {
		t.Errorf("the tool answered %q (error %t), want %q", toolText(res), res.IsError, insightstest.TooMuchMemory)
	}
}

// A refused call is one of the two things an agent reads about a request, so the
// session stats rules' messages have to reach the tool error.
func TestE2E_QueryInsightsSessionStatsRefusalReachesAgent(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	args := sessionStatsArgs()
	args["spec"].(map[string]any)["breakdowns"] = []any{map[string]any{"property": "$pathname"}}
	res, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "query_insights", Arguments: args})
	if err != nil {
		t.Fatalf("CallTool returned a protocol error, want a tool error result: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected a validation tool error, got success: %s", toolText(res))
	}
	want := "breakdowns are not supported for session stats insight type; break down one session metric with trends"
	if text := toolText(res); !strings.Contains(text, want) {
		t.Errorf("tool error %q does not carry the rule's message %q", text, want)
	}
	if deps.insights.queryCalls != 0 {
		t.Errorf("handler was invoked %d times; validation must reject before the handler", deps.insights.queryCalls)
	}
}

func TestE2E_BearerAuthSucceeds(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", "Authorization", "Bearer "+testPrivateKey)

	res, err := session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "get_profile",
		Arguments: map[string]any{"id": "user-xyz"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("expected success over Bearer auth, got: %s", toolText(res))
	}
	if deps.profiles.gotID != "user-xyz" {
		t.Errorf("handler saw id %q, want %q", deps.profiles.gotID, "user-xyz")
	}
}

func TestE2E_UnauthorizedRawPOST(t *testing.T) {
	deps := newTestServer(t)

	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	cases := []struct {
		name   string
		header string
		value  string
	}{
		{"no key", "", ""},
		{"public key", pogrpc.HeaderAPIKey, "pub_something"},
		{"unknown private key", pogrpc.HeaderAPIKey, "prv_unknown"},
		{"non-prv bearer", "Authorization", "Bearer pub_something"},
		// A valid dashboard JWT (one the shared Connect services would accept)
		// must still be refused at /mcp. Mount builds WithMCPAuth itself, so there is
		// no wiring in which this endpoint admits a JWT.
		{"valid dashboard jwt", "Authorization", "Bearer " + signDashboardJWT(t, jwt.MapClaims{"sub": "cust-mcp"})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, deps.server.URL+"/mcp", strings.NewReader(body))
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			if tc.header != "" {
				req.Header.Set(tc.header, tc.value)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("POST: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", resp.StatusCode)
			}
		})
	}
}

// TestE2E_TrailingSlashServed pins both spellings of the endpoint. Go 1.22's
// ServeMux exact-matches a pattern with no trailing slash, and the subtree
// redirect only fires the other way, so "/mcp/" would 404, an opaque failure for
// anyone who pastes the URL with a slash or sits behind an ingress that appends
// one. MCP clients POST byte-for-byte what they are configured with.
func TestE2E_TrailingSlashServed(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp/", pogrpc.HeaderAPIKey, testPrivateKey)

	res, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools over /mcp/: %v", err)
	}
	if len(res.Tools) != len(curatedToolNames) {
		t.Errorf("tools over /mcp/ = %d, want %d", len(res.Tools), len(curatedToolNames))
	}
}

// ---------- unit ----------

type recordingServer struct{ names []string }

func (r *recordingServer) AddTool(tool *gomcp.Tool, _ gomcp.ToolHandler) {
	r.names = append(r.names, tool.Name)
}

// A person checks the assistant's number against their chart, so explain_change and
// query_insights must give the same one, called as a client calls them.
func TestE2E_ExplainChangeAgreesWithQueryInsights(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	pg := testutil.SetupPostgres(t).PgW
	for _, row := range []string{
		"insert into orgs (id, display_name) values ('org-mcp', 'org')",
		"insert into projects (id, org_id, display_name) values ('proj-mcp', 'org-mcp', 'project')",
		"insert into customers (id, display_name, email, password_hash, picture_uri) values ('ada', 'Ada', 'ada@example.com', '', '')",
	} {
		if _, err := pg.Exec(t.Context(), row); err != nil {
			t.Fatalf("seed %q: %v", row, err)
		}
	}
	notes := coreannotations.NewService(pg)
	executor := coreinsights.NewExecutor(ch.Conn, coreinsights.WithRollup30m(true))
	deps := newTestServerServing(t, OAuth{},
		insightsrpc.NewServer(coreinsights.NewService(executor, testutil.SetupRedis(t).Client), executor, ""),
		findingsrpc.NewServer(corefindings.NewService(executor, notes, nil), nil),
		sharedtrackinghealthv1connect.UnimplementedTrackingHealthServiceHandler{})

	// Twelve sign-ups an hour in each of the four weeks before, two by each of six people, half of
	// them on iOS, and then only the six by the three who weren't. Each is a session of its own, but
	// for u1's last two, which share one.
	from := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2).Add(9 * time.Hour)
	shared := uuid.NewString()
	var events []testutil.Event
	for week := range 5 {
		for i := range 12 {
			os, session := []string{"iOS", "Android"}[i%2], uuid.NewString()
			if week == 0 && os == "iOS" {
				continue
			}
			if week == 0 && i%6 == 1 {
				session = shared
			}
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: "proj-mcp", DistinctID: fmt.Sprintf("u%d", i%6), Kind: "sign_up", SessionID: session,
				Auto: map[string]string{"$os": os}, OccurTime: from.AddDate(0, 0, -7*week).Add(time.Duration(i) * 5 * time.Minute),
			})
		}
	}
	testutil.InsertEvents(t.Context(), t, ch.Conn, events...)

	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)
	theHour := func(aggregation string) map[string]any {
		return map[string]any{
			"spec": map[string]any{
				"insight_type": "INSIGHT_TYPE_TRENDS",
				"events":       []any{map[string]any{"event": map[string]any{"kind": "sign_up"}, "aggregation": aggregation}},
			},
			"time_range":  map[string]any{"from": from.Format(time.RFC3339), "to": from.Add(time.Hour).Format(time.RFC3339)},
			"granularity": "GRANULARITY_HOUR",
		}
	}
	type change struct {
		Value    string
		Baseline float64
		Change   float64
	}
	type observed struct {
		change
		EventCount string `json:"event_count"`
		UserCount  string `json:"user_count"`
		Lead       struct {
			Property string
			Value    change
		}
	}
	for aggregation, want := range map[string]struct {
		bar            string
		events, people string
		whole, iOS     change
	}{
		"AGGREGATION_TYPE_TOTAL":        {"6", "6", "", change{Baseline: 12, Change: -6}, change{"iOS", 6, -6}},
		"AGGREGATION_TYPE_UNIQUE_USERS": {"3", "", "3", change{Baseline: 6, Change: -3}, change{"iOS", 3, -3}},
	} {
		var chart struct {
			Result struct {
				Trends struct {
					Series []struct {
						Points []struct{ Value float64 }
					}
				}
			}
		}
		callTool(ctx, t, session, "query_insights", theHour(aggregation), &chart)
		var explained struct{ Finding struct{ Observed observed } }
		callTool(ctx, t, session, "explain_change", theHour(aggregation), &explained)

		if got := fmt.Sprint(chart.Result.Trends.Series); got != "[{[{"+want.bar+"}]}]" {
			t.Errorf("%s: the chart shows %s, want %s", aggregation, got, want.bar)
		}
		got := explained.Finding.Observed
		if got.EventCount != want.events || got.UserCount != want.people || got.change != want.whole {
			t.Errorf("%s: observed %+v, want the chart's %s: %+v", aggregation, got, want.bar, want.whole)
		}
		if got.Lead.Property != "$os" || got.Lead.Value != want.iOS {
			t.Errorf("%s: lead = %+v, want all of iOS's, %+v", aggregation, got.Lead, want.iOS)
		}
	}

	// Asked about a note, its id is enough: that explains the chart it was written on.
	type window struct {
		TimeRange map[string]any `json:"time_range"`
	}
	type finding struct {
		window
		Observed        observed
		BaselineWindows []window       `json:"baseline_windows"`
		NoteSpec        map[string]any `json:"note_spec"`
	}
	afterANoteOn := func(chart *insightsv1.InsightQuerySpec) finding {
		t.Helper()
		note, err := notes.Create(t.Context(), "proj-mcp", "ada", coreannotations.PersonNote{Text: "v2 is out", Start: from, ChartQuery: chart})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		var explained struct{ Finding finding }
		callTool(ctx, t, session, "explain_change", map[string]any{"annotation_id": note.GetId()}, &explained)
		return explained.Finding
	}
	got := afterANoteOn(insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{Kind: proto.String("sign_up")}.Build(),
		}.Build()},
	}.Build())
	if want := (change{Baseline: 12, Change: -6}); got.Observed.EventCount != "6" || got.Observed.change != want {
		t.Errorf("after the note: observed %+v, want 6: %+v", got.Observed, want)
	}
	if want := (change{"iOS", 6, -6}); got.Observed.Lead.Value != want {
		t.Errorf("after the note: lead = %+v, want all of iOS's, %+v", got.Observed.Lead, want)
	}

	// It can't count a bounce rate. The note's chart, which it names then, goes into query_insights
	// over the windows it answers with, as one figure each.
	got = afterANoteOn(insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Session:     insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE.Enum()}.Build(),
	}.Build())
	if len(got.BaselineWindows) != 4 || got.NoteSpec == nil {
		t.Fatalf("after the note: %d weeks before it and the chart %v, want 4 and the note's", len(got.BaselineWindows), got.NoteSpec)
	}
	got.NoteSpec["insight_type"] = "INSIGHT_TYPE_SEGMENTATION"
	for i, w := range append([]window{got.window}, got.BaselineWindows...) {
		var bounces struct {
			Result struct{ Segmentation struct{ Total float64 } }
		}
		callTool(ctx, t, session, "query_insights", map[string]any{"spec": got.NoteSpec, "time_range": w.TimeRange, "granularity": "GRANULARITY_DAY"}, &bounces)
		want := 100.0
		if i == 0 {
			want = 80
		}
		if bounces.Result.Segmentation.Total != want {
			t.Errorf("the bounce rate over %v = %v, want %v", w.TimeRange, bounces.Result.Segmentation.Total, want)
		}
	}
}

// An assistant goes on from summarize_week to explain_change with the time_range and the event the week names, so both
// must give the same numbers.
func TestE2E_SummarizeWeekAgreesWithExplainChange(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	pg := testutil.SetupPostgres(t).PgW
	executor, notes := coreinsights.NewExecutor(ch.Conn, coreinsights.WithRollup30m(true)), coreannotations.NewService(pg)
	findings := corefindings.NewService(executor, notes, nil)
	weeks := weeksummary.NewService(executor, findings, coregoals.NewService(pg, executor), coretrackinghealth.NewService(ch.Conn, nil), notes)
	deps := newTestServerServing(t, OAuth{}, &stubInsights{}, findingsrpc.NewServer(findings, weeks),
		sharedtrackinghealthv1connect.UnimplementedTrackingHealthServiceHandler{})

	// Sixty people a week, and twenty in the last one.
	monday := weeksummary.LastWeek(time.UTC, time.Now())
	var events []testutil.Event
	for week := range 6 {
		for i := range 60 {
			if week == 0 && i >= 20 {
				break
			}
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: "proj-mcp", DistinctID: uuid.NewString(), Kind: "page_view", SessionID: uuid.NewString(),
				OccurTime: monday.AddDate(0, 0, i%7-7*week).Add(12 * time.Hour),
			})
		}
	}
	testutil.InsertEvents(t.Context(), t, ch.Conn, events...)

	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)
	var week struct {
		Summary struct {
			TimeRange map[string]string `json:"time_range"`
			Visitors  struct {
				VisitorCount      string  `json:"visitor_count"`
				UsualVisitorCount float64 `json:"usual_visitor_count"`
				Usual             *bool
				EventKind         string `json:"event_kind"`
			}
		}
	}
	callTool(ctx, t, session, "summarize_week", map[string]any{}, &week)
	got := week.Summary.Visitors
	if from := week.Summary.TimeRange["from"]; from != monday.Format(time.RFC3339) {
		t.Errorf("summed up the week from %s, want the last whole one, from %s", from, monday.Format(time.RFC3339))
	}
	if got.VisitorCount != "20" || got.UsualVisitorCount != 60 || got.Usual == nil || *got.Usual {
		t.Errorf("visitors = %+v, want 20 beside 60, not usual", got)
	}
	var explained struct {
		Finding struct {
			Observed struct {
				UserCount string `json:"user_count"`
				Baseline  float64
			}
		}
	}
	callTool(ctx, t, session, "explain_change", map[string]any{
		"spec": map[string]any{
			"insight_type":       "INSIGHT_TYPE_TRENDS",
			"events":             []any{map[string]any{"event": map[string]any{"kind": got.EventKind}, "aggregation": "AGGREGATION_TYPE_UNIQUE_USERS"}},
			"include_cookieless": true,
		},
		"time_range":  week.Summary.TimeRange,
		"granularity": "GRANULARITY_DAY",
	}, &explained)
	if o := explained.Finding.Observed; o.UserCount != got.VisitorCount || o.Baseline != got.UsualVisitorCount {
		t.Errorf("explain_change finds %+v, summarize_week %+v", o, got)
	}
}

// An assistant reads what the app's page shows: here, sign-ups that stopped while people kept visiting, and that came
// under another name than pug's.
func TestE2E_CheckTrackingHealth(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	deps := newTestServerServing(t, OAuth{}, &stubInsights{}, findingsv1connect.UnimplementedFindingsServiceHandler{},
		sharedtrackinghealthrpc.NewServer(coretrackinghealth.NewService(ch.Conn, nil)))

	// Two new visitors a day. Each signs up, until ten days ago.
	noon := time.Now().UTC().Truncate(24 * time.Hour).Add(-12 * time.Hour)
	var events []testutil.Event
	for day := range 50 {
		for i := range 2 {
			visitor := fmt.Sprintf("u%d-%d", day, i)
			for _, kind := range []string{"page_view", "sign_up"} {
				if kind == "sign_up" && day < 10 {
					continue
				}
				events = append(events, testutil.Event{
					EventID: uuid.NewString(), ProjectID: "proj-mcp", DistinctID: visitor, Kind: kind, SessionID: uuid.NewString(),
					OccurTime: noon.AddDate(0, 0, -day),
				})
			}
		}
	}
	testutil.InsertEvents(t.Context(), t, ch.Conn, events...)

	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)
	res, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "check_tracking_health", Arguments: map[string]any{"project_id": "proj-mcp"}})
	if err != nil {
		t.Fatalf("check_tracking_health: %v", err)
	}
	type stopped struct {
		EventKind     string `json:"event_kind"`
		VisitorCount  string `json:"visitor_count"`
		LastEventTime string `json:"last_event_time"`
		AutoCaptured  bool   `json:"auto_captured"`
	}
	type nonstandard struct {
		EventKind          string `json:"event_kind"`
		WellKnownEventKind string `json:"well_known_event_kind"`
		LastEventTime      string `json:"last_event_time"`
	}
	var got struct {
		Checks []struct {
			Kind    string
			State   string
			Details struct {
				StoppedEvents struct {
					Events []stopped
				} `json:"stopped_events"`
				NonstandardNames struct {
					Events []nonstandard
				} `json:"nonstandard_names"`
			}
		}
	}
	if res.IsError || json.Unmarshal([]byte(toolText(res)), &got) != nil {
		t.Fatalf("check_tracking_health = %s", toolText(res))
	}
	var said []string
	for _, c := range got.Checks {
		said = append(said, strings.TrimPrefix(c.Kind, "TRACKING_CHECK_KIND_")+" "+strings.TrimPrefix(c.State, "TRACKING_CHECK_STATE_"))
	}
	if want := []string{"OLD_BROWSER_SDK OK", "EMAIL_ADDRESSES OK", "CLOCKS_AHEAD OK", "BEFORE_PROJECT OK", "STOPPED_EVENTS INFO", "NONSTANDARD_NAMES INFO"}; !slices.Equal(said, want) {
		t.Fatalf("checks = %q, want %q", said, want)
	}
	last := noon.AddDate(0, 0, -10).Format(time.RFC3339)
	want := []stopped{{EventKind: "sign_up", VisitorCount: "56", LastEventTime: last}}
	if events := got.Checks[4].Details.StoppedEvents.Events; !slices.Equal(events, want) {
		t.Errorf("stopped = %+v, want %+v", events, want)
	}
	names := []nonstandard{{EventKind: "sign_up", WellKnownEventKind: "signup", LastEventTime: last}}
	if events := got.Checks[5].Details.NonstandardNames.Events; !slices.Equal(events, names) {
		t.Errorf("nonstandard names = %+v, want %+v", events, names)
	}
}

func TestRegisterToolsPinsCuratedSurface(t *testing.T) {
	rec := &recordingServer{}
	// Registration only builds tool descriptors; the loopback is never dialed.
	err := registerRenamed(rec, func(srv mcpruntime.MCPServer) {
		registerTools(srv, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	})
	if err != nil {
		t.Fatalf("tool policy drifted from generated tools: %v", err)
	}

	got := append([]string(nil), rec.names...)
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(curatedToolNames, ",") {
		t.Errorf("registered tools =\n  %v\nwant\n  %v", got, curatedToolNames)
	}
}

// TestRenamerRejectsUnknownTool exercises the FAILURE direction of the drift
// guard: a generated tool with no policy row must make registration error (and
// must NOT reach the inner server). This is the case a codegen change that adds a
// new shared RPC hits: it must fail startup, not ship unnamed.
func TestRenamerRejectsUnknownTool(t *testing.T) {
	rec := &recordingServer{}
	err := registerRenamed(rec, func(srv mcpruntime.MCPServer) {
		srv.AddTool(mcpruntime.Tool{Name: "shared_bogus_v1_BogusService_Frobnicate"}, nil)
	})

	if err == nil {
		t.Fatal("registerRenamed = nil, want an error for a tool with no policy entry")
	}
	if !strings.Contains(err.Error(), "no entry in the tool policy table") {
		t.Errorf("error = %q, want it to mention the missing policy entry", err.Error())
	}
	if len(rec.names) != 0 {
		t.Errorf("unknown tool was forwarded to the inner server (%v); it must be dropped", rec.names)
	}
}

// TestRenamerRejectsStaleEntry exercises the other FAILURE direction: an exposed
// policy row that no generated tool consumed (left behind after an RPC is removed
// upstream) must error. Registering only one tool leaves the rest stale.
func TestRenamerRejectsStaleEntry(t *testing.T) {
	err := registerRenamed(&recordingServer{}, func(srv mcpruntime.MCPServer) {
		srv.AddTool(insightsv1mcp.InsightsService_QueryTool, nil)
	})

	if err == nil {
		t.Fatal("registerRenamed = nil, want an error for unconsumed (stale) policy entries")
	}
	if !strings.Contains(err.Error(), "stale") {
		t.Errorf("error = %q, want it to mention %q", err.Error(), "stale")
	}
}

// TestRenamerRejectsHiddenToolReachingRegistration is the belt-and-braces guard.
// keepTool already withholds hidden tools, so this state is unreachable in
// production, which is exactly why it must fail loudly if it ever happens: a
// regressed filter must not silently hand GDPR erasure to an LLM agent.
func TestRenamerRejectsHiddenToolReachingRegistration(t *testing.T) {
	rec := &recordingServer{}
	err := registerRenamed(rec, func(srv mcpruntime.MCPServer) {
		srv.AddTool(profilesv1mcp.ProfilesService_DeleteTool, nil) // bypasses keepTool
	})

	if err == nil {
		t.Fatal("registerRenamed = nil, want an error for a hidden tool reaching registration")
	}
	if !strings.Contains(err.Error(), "hidden tool") {
		t.Errorf("error = %q, want it to mention the hidden tool", err.Error())
	}
	if len(rec.names) != 0 {
		t.Errorf("hidden tool %v was forwarded to the inner server; erasure must never be exposed", rec.names)
	}
}

// TestRenamerRejectsCuratedNameCollision guards a failure the old rename table was
// blind to: two generated tools mapping to one curated name. checkComplete saw no
// stale entry and no unnamed tool, while the go-sdk's feature set silently REPLACED
// the first registration with the second, quietly dropping a tool from the surface.
func TestRenamerRejectsCuratedNameCollision(t *testing.T) {
	rec := &recordingServer{}
	// Two real generated tools, both forced through the same curated name.
	err := registerRenamed(rec, func(srv mcpruntime.MCPServer) {
		r, ok := srv.(*renamer)
		if !ok {
			t.Fatalf("registerRenamed passed a %T, want *renamer", srv)
		}
		r.claimed["query_insights"] = "shared_insights_v1_InsightsService_Impostor"
		srv.AddTool(insightsv1mcp.InsightsService_QueryTool, nil)
	})

	if err == nil {
		t.Fatal("registerRenamed = nil, want an error for a duplicate curated name")
	}
	if !strings.Contains(err.Error(), "claimed by both") {
		t.Errorf("error = %q, want it to report the collision", err.Error())
	}
}

// A tool whose request message can't be found would ship with nothing marked
// required, so it fails startup instead, as when the generator renames tools.
func TestRenamerRejectsToolWithoutRequestMessage(t *testing.T) {
	rec := &recordingServer{}
	err := registerRenamed(rec, func(srv mcpruntime.MCPServer) {
		r, ok := srv.(*renamer)
		if !ok {
			t.Fatalf("registerRenamed passed a %T, want *renamer", srv)
		}
		delete(r.requests, insightsv1mcp.InsightsService_QueryTool.Name)
		srv.AddTool(insightsv1mcp.InsightsService_QueryTool, nil)
	})

	if err == nil {
		t.Fatal("registerRenamed = nil, want an error for a tool with no request message")
	}
	if !strings.Contains(err.Error(), "names no RPC method") {
		t.Errorf("error = %q, want it to name the missing method", err.Error())
	}
	if len(rec.names) != 0 {
		t.Errorf("tool %v was forwarded to the inner server without its required arguments", rec.names)
	}
}

func TestKeepToolWithholdsErasureAndSegmentUsers(t *testing.T) {
	// The irreversible erasure RPCs and the WIP SegmentUsers must be withheld; every
	// curated read must pass. Referencing the generated Tool vars (rather than string
	// literals) keeps this in lockstep with codegen at compile time.
	for _, tl := range []mcpruntime.Tool{
		profilesv1mcp.ProfilesService_DeleteTool,
		profilesv1mcp.ProfilesService_DeleteDataSubjectTool,
		insightsv1mcp.InsightsService_SegmentUsersTool,
	} {
		if keepTool(tl.Name) {
			t.Errorf("keepTool(%q) = true, want it withheld", tl.Name)
		}
	}
	for _, tl := range []mcpruntime.Tool{
		profilesv1mcp.ProfilesService_GetTool,
		insightsv1mcp.InsightsService_QueryTool,
	} {
		if !keepTool(tl.Name) {
			t.Errorf("keepTool(%q) = false, want it exposed", tl.Name)
		}
	}
	// An unrecognised tool must PASS the filter so the renamer rejects it and startup
	// fails. Silently dropping it would ship a hole in the tool surface.
	if !keepTool("shared_bogus_v1_BogusService_Frobnicate") {
		t.Error("keepTool dropped an unknown tool; it must pass so the renamer can reject it")
	}
}

// TestInstructionsMatchToolPolicy pins the server's LLM-facing instructions against
// the tool surface. instructions is prose and has no compile-time link to the
// policy table, so without this a curated rename leaves the server telling agents
// to call a tool that no longer exists, and a newly exposed tool goes unmentioned.
//
// Only the exposed direction is checkable: a hidden tool has no curated name, so
// there is no string whose absence could be asserted.
func TestInstructionsMatchToolPolicy(t *testing.T) {
	if n := utf8.RuneCountInString(instructions); n > maxGuidance {
		t.Errorf("instructions are %d characters, and clients cut them at %d", n, maxGuidance)
	}
	for generated, d := range toolPolicy {
		if !d.exposed() {
			continue
		}
		if !strings.Contains(instructions, d.curated) {
			t.Errorf("instructions never mention exposed tool %q (%s); an agent is never told it exists",
				d.curated, generated)
		}
	}
}

// An assistant learns what query_insights can answer from these two texts.
func TestEveryReportIsNamed(t *testing.T) {
	plain := strings.NewReplacer("-", " ", " and ", " ")
	texts := plain.Replace(strings.ToLower(instructions + insightsv1mcp.InsightsService_QueryTool.Description))
	for number, name := range insightsv1.InsightType_name {
		report := strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(name, "INSIGHT_TYPE_"), "_", " "))
		if number != 0 && !strings.Contains(texts, plain.Replace(report)) {
			t.Errorf("neither text says what %s is", report)
		}
	}
}

func TestWithCredentialPassthrough(t *testing.T) {
	token := "Bearer " + testAccessToken
	cases := []struct {
		name       string
		apiKey     string     // x-api-key header
		authHeader string     // Authorization header
		wantKey    string     // expected x-api-key seen downstream
		want       credential // expected stash
	}{
		{"x-api-key passes through", testPrivateKey, "", testPrivateKey, keyCredential},
		// Precedence matters for more than tidiness: NormalizeBearerAPIKey MUTATES the
		// request header, so if a Bearer could overwrite an explicit x-api-key, anything
		// able to inject an Authorization header (a proxy, a misconfigured gateway) could
		// swap the caller onto another project's key. x-api-key must win.
		{"x-api-key wins over a conflicting bearer", testPrivateKey, "Bearer prv_otherproject", testPrivateKey, keyCredential},
		{"x-api-key wins over an MCP token", testPrivateKey, token, testPrivateKey, keyCredential},
		{"bearer prv normalized", "", "Bearer " + testPrivateKey, testPrivateKey, keyCredential},
		{"lowercase bearer prv normalized", "", "bearer " + testPrivateKey, testPrivateKey, keyCredential},
		{"uppercase BEARER prv normalized", "", "BEARER " + testPrivateKey, testPrivateKey, keyCredential},
		{"MCP token stashed as it came", "", token, "", credential{"Authorization", token}},
		{"lowercase bearer MCP token stashed", "", "bearer " + testAccessToken, "", credential{"Authorization", "bearer " + testAccessToken}},
		{"bearer pub not normalized", "", "Bearer pub_x", "", credential{}},
		{"bearer non-key not normalized", "", "Bearer abc123", "", credential{}},
		{"bare bearer scheme not normalized", "", "Bearer", "", credential{}},
		{"no credential", "", "", "", credential{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotHeader string
			var got credential
			next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				gotHeader = r.Header.Get(pogrpc.HeaderAPIKey)
				got, _ = credentialFrom(r.Context())
			})
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			if tc.apiKey != "" {
				req.Header.Set(pogrpc.HeaderAPIKey, tc.apiKey)
			}
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			withCredentialPassthrough(next).ServeHTTP(httptest.NewRecorder(), req)

			if gotHeader != tc.wantKey {
				t.Errorf("downstream x-api-key = %q, want %q", gotHeader, tc.wantKey)
			}
			if got != tc.want {
				t.Errorf("stashed credential = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestE2E_ToolCallContextIsBounded pins the deadline the loopback imposes. The
// go-sdk runs tool handlers on a jsonrpc2 context with cancellation detached
// (Done and Deadline are nil/zero, though Values still resolve), so a client that
// hangs up mid-query cancels nothing: without a deadline of our own, a wide
// query_insights keeps a ClickHouse query running to completion with nobody
// waiting for it. Every insight and profile handler threads ctx into its query, so
// a deadline here is what bounds them.
func TestE2E_ToolCallContextIsBounded(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	if _, err := session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "get_profile",
		Arguments: map[string]any{"id": "user-123"},
	}); err != nil {
		t.Fatalf("CallTool: %v", err)
	}

	if !deps.profiles.sawDeadline {
		t.Error("inner handler ran with no deadline; a tool call must be bounded or a runaway query has nothing to stop it")
	}
}

// keySwitch presents whichever key it holds, so a test can change it mid-session.
type keySwitch struct{ key atomic.Pointer[string] }

func (k *keySwitch) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(pogrpc.HeaderAPIKey, *k.key.Load())
	return http.DefaultTransport.RoundTrip(req)
}

// Each tool call runs as the credential its own request sent, never one an earlier
// request on the session sent: a connection's token changes every hour.
func TestE2E_ToolCallUsesItsOwnCredential(t *testing.T) {
	deps := newTestServer(t)
	keys := &keySwitch{}
	first := testPrivateKey
	keys.key.Store(&first)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	session, err := gomcp.NewClient(&gomcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx,
		&gomcp.StreamableClientTransport{Endpoint: deps.server.URL + "/mcp", HTTPClient: &http.Client{Transport: keys}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	for _, want := range []struct{ key, project string }{{testPrivateKey, "proj-mcp"}, {otherPrivateKey, "proj-other"}} {
		keys.key.Store(&want.key)
		res, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "get_profile", Arguments: map[string]any{"id": "user-1"}})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if res.IsError {
			t.Fatalf("CallTool failed: %s", toolText(res))
		}
		if p := deps.profiles.principal; p == nil || p.Project.ID != want.project {
			t.Errorf("a call sending %s ran as %+v, want %s", want.key, p, want.project)
		}
	}
}

// A missing credential is a wiring bug (no passthrough, or one that misses a
// credential WithMCPAuth takes). The loopback must say so, not send an anonymous
// inner call whose 401 logs nothing.
func TestLoopbackFailsLoudWithoutCredential(t *testing.T) {
	lb := &loopbackClient{handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("inner handler ran without a credential; the loopback must refuse first")
	})}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, loopbackBaseURL+"/shared.x/Y", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	if _, doErr := lb.Do(req); doErr == nil {
		t.Fatal("Do returned nil error with no credential in context; a missing one is a wiring bug and must not degrade into a mystery 401")
	}
}

func TestResponseRecorder(t *testing.T) {
	t.Run("defaults to 200 when WriteHeader is never called", func(t *testing.T) {
		rec := newResponseRecorder()
		if _, err := rec.Write([]byte("body")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if got := rec.result(nil).StatusCode; got != http.StatusOK {
			t.Errorf("StatusCode = %d, want 200", got)
		}
	})

	t.Run("first WriteHeader wins", func(t *testing.T) {
		rec := newResponseRecorder()
		rec.WriteHeader(http.StatusNotFound)
		rec.WriteHeader(http.StatusInternalServerError)
		if got := rec.result(nil).StatusCode; got != http.StatusNotFound {
			t.Errorf("StatusCode = %d, want the first status (404)", got)
		}
	})

	t.Run("a late WriteHeader after a body write is ignored", func(t *testing.T) {
		rec := newResponseRecorder()
		if _, err := rec.Write([]byte("body")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		rec.WriteHeader(http.StatusInternalServerError)
		if got := rec.result(nil).StatusCode; got != http.StatusOK {
			t.Errorf("StatusCode = %d; the implicit 200 committed by Write must stand", got)
		}
	})

	t.Run("Status carries the numeric code", func(t *testing.T) {
		// connect surfaces Response.Status verbatim as the error message when the body
		// is not connect-wire JSON (an inner-mux 404, say), and that string is all the
		// operator and the model ever see on a path that logs nothing.
		rec := newResponseRecorder()
		rec.WriteHeader(http.StatusNotFound)
		if got := rec.result(nil).Status; got != "404 Not Found" {
			t.Errorf("Status = %q, want %q", got, "404 Not Found")
		}
	})

	t.Run("ContentLength reports the buffered body", func(t *testing.T) {
		rec := newResponseRecorder()
		if _, err := rec.Write([]byte("hello")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if got := rec.result(nil).ContentLength; got != int64(len("hello")) {
			t.Errorf("ContentLength = %d, want %d", got, len("hello"))
		}
	})

	t.Run("the response does not alias the recorder's header map", func(t *testing.T) {
		// net/http snapshots headers when the status commits. A live map would let a
		// header set after the fact appear on an already-returned response.
		rec := newResponseRecorder()
		rec.Header().Set("X-Before", "1")
		resp := rec.result(nil)
		rec.Header().Set("X-After", "2")

		if resp.Header.Get("X-Before") != "1" {
			t.Error("committed header was lost")
		}
		if resp.Header.Get("X-After") != "" {
			t.Error("a header set after result() leaked into the returned response; it must be a snapshot")
		}
	})
}

func TestLoopbackPresentsCredential(t *testing.T) {
	for _, cred := range []credential{keyCredential, tokenCredential} {
		var got string
		lb := &loopbackClient{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.Header.Get(cred.header)
			w.WriteHeader(http.StatusNoContent)
		})}
		req, err := http.NewRequestWithContext(withCredential(context.Background(), cred), http.MethodPost, loopbackBaseURL+"/shared.x/Y", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}

		resp, err := lb.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_ = resp.Body.Close()
		if got != cred.value {
			t.Errorf("inner handler saw %s %q, want %q", cred.header, got, cred.value)
		}
		if resp.StatusCode != http.StatusNoContent {
			t.Errorf("status = %d, want 204", resp.StatusCode)
		}
	}
}

// The inner auth takes an MCP token only on a request the loopback marked, and on
// the project the call named.
func TestLoopbackMarksItsRequests(t *testing.T) {
	var principal *pogrpc.Principal
	inner := authn.NewMiddleware(pogrpc.WithDualAuth(testJWTKey, nil, &stubKeyLookup{}, stubTokens{})).Wrap(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, _ = pogrpc.MustGetPrincipalWithProject(r.Context())
			w.WriteHeader(http.StatusNoContent)
		}))
	ctx := context.WithValue(withCredential(context.Background(), tokenCredential), projectIDKey{}, "proj-mcp")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, loopbackBaseURL+"/shared.x/Y", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	resp, err := (&loopbackClient{handler: inner}).Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || principal == nil || principal.AuthType != pogrpc.AuthTypeMCPToken ||
		principal.Project.ID != "proj-mcp" {
		t.Errorf("status = %d, principal = %+v; want the token taken on proj-mcp", resp.StatusCode, principal)
	}
}
