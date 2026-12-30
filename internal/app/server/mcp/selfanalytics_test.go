package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
)

// sentEvent is an event about a person, or about the organization whose private key was used.
type sentEvent struct {
	customer, org string
	event         proto.Message
}

func (s sentEvent) String() string {
	return fmt.Sprintf("customer=%q org=%q %T{%v}", s.customer, s.org, s.event, s.event)
}

// recordingSender keeps what /mcp sends.
type recordingSender struct {
	mu   sync.Mutex
	sent []sentEvent
}

func (r *recordingSender) Send(_ context.Context, customerID string, event proto.Message) {
	r.add(sentEvent{customer: customerID, event: event})
}

func (r *recordingSender) SendForOrg(_ context.Context, orgID string, event proto.Message) {
	r.add(sentEvent{org: orgID, event: event})
}

func (r *recordingSender) add(s sentEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, s)
}

// expect compares whole events, so that nothing of a call's arguments or answer slips into one, and forgets them. How long a
// call took only has to be there.
func (r *recordingSender) expect(t *testing.T, want ...sentEvent) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	got := r.sent
	r.sent = nil
	if len(got) != len(want) {
		t.Errorf("sent %v, want %v", got, want)
		return
	}
	for i := range got {
		if call, ok := got[i].event.(*commoneventsv1.McpToolCalledProperties); ok {
			if call.GetDuration().AsDuration() <= 0 {
				t.Errorf("the call took %v, want a duration", call.GetDuration())
			}
			call.ClearDuration()
		}
		if got[i].customer != want[i].customer || got[i].org != want[i].org || !proto.Equal(got[i].event, want[i].event) {
			t.Errorf("sent %v, want %v", got[i], want[i])
		}
	}
}

// profileRead is the event of a get_profile that failed with errorType, or worked when that is empty.
func profileRead(errorType, client, version string) proto.Message {
	event := commoneventsv1.McpToolCalledProperties_builder{
		ToolName: new("get_profile"), IsError: new(errorType != ""), ServerName: new("pug"),
	}.Build()
	if errorType != "" {
		event.SetErrorType(errorType)
	}
	if client != "" {
		event.SetClientName(client)
	}
	if version != "" {
		event.SetClientVersion(version)
	}
	return event
}

func TestE2E_ToolCallsAreReported(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)
	deps.sent.expect(t) // connecting is no use of a tool

	mine := map[string]any{"id": "user-1", "project_id": "proj-mcp"}
	for _, tc := range []struct {
		name      string
		args      map[string]any
		err       error
		panics    bool
		errorType string
	}{
		{name: "works", args: mine},
		{name: "breaks a rule", args: map[string]any{"project_id": "proj-mcp"}, errorType: "INVALID_ARGUMENT"},
		{name: "can't be read", args: map[string]any{"id": []int{1}, "project_id": "proj-mcp"}, errorType: "INVALID_ARGUMENT"},
		{name: "names another project", args: map[string]any{"id": "user-1", "project_id": "proj-other"}, errorType: "UNAUTHENTICATED"},
		{name: "is refused with a reason", args: mine, err: apperr.NotFound(apperr.ReasonProfileNotFound, "no user-1"), errorType: "PROFILE_NOT_FOUND"},
		{name: "is refused without one", args: mine, err: connect.NewError(connect.CodeNotFound, errors.New("no user-1")), errorType: "NOT_FOUND"},
		{name: "crashes", args: mine, panics: true, errorType: "INTERNAL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps.profiles.getErr, deps.profiles.getPanic = tc.err, tc.panics
			res, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "get_profile", Arguments: tc.args})
			if failed := err != nil || res.IsError; failed != (tc.errorType != "") {
				t.Fatalf("CallTool = %+v, %v", res, err)
			}
			deps.sent.expect(t, sentEvent{org: "org-mcp", event: profileRead(tc.errorType, "test", "0")})
		})
	}

	if _, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "made_up"}); err == nil {
		t.Fatal("a tool that doesn't exist answered")
	}
	deps.sent.expect(t) // its name is whatever the assistant wrote
}

func TestE2E_ToolListsAreReported(t *testing.T) {
	deps := newTestServer(t)
	session, ctx := connectMCP(t, deps.server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)
	if _, err := session.ListTools(ctx, nil); err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	deps.sent.expect(t, sentEvent{org: "org-mcp", event: commoneventsv1.McpToolsListedProperties_builder{
		ToolCount: new(int32(len(curatedToolNames))), ServerName: new("pug"), ClientName: new("test"), ClientVersion: new("0"),
	}.Build()})
}

// Before MCP 2026-07-28 an assistant says its name only while it connects, which this server doesn't keep. It then goes by the
// name that the person approved it under.
func TestE2E_SignedInAssistantsAreReported(t *testing.T) {
	b := newOAuthBackend(t)
	session, tok, _ := b.connect()
	if _, err := session.CallTool(t.Context(), &gomcp.CallToolParams{
		Name: "get_profile", Arguments: map[string]any{"id": "user-1", "project_id": b.project},
	}); err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	b.sent.expect(t, sentEvent{customer: b.customer, event: profileRead("", "test", "0")})

	for _, tc := range []struct {
		name, header, value string
		want                sentEvent
	}{
		{"signed in", "Authorization", "Bearer " + tok.AccessToken, sentEvent{customer: b.customer, event: profileRead("", "Test client", "")}},
		{"with a private key", pogrpc.HeaderAPIKey, testPrivateKey, sentEvent{org: b.org, event: profileRead("", "", "")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, b.url+"/mcp", strings.NewReader(
				`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_profile","arguments":{"id":"user-1","project_id":"`+b.project+`"}}}`))
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
			req.Header.Set(tc.header, tc.value)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("POST: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || strings.Contains(string(body), `"error"`) {
				t.Fatalf("POST /mcp = %d %s", resp.StatusCode, body)
			}
			b.sent.expect(t, tc.want)
		})
	}
}

// An assistant's name is whatever it wrote.
func TestAssistant(t *testing.T) {
	const none = "(none)"
	text := func(s *string) string {
		if s == nil {
			return none
		}
		return *s
	}
	long := strings.Repeat("n", 201)
	for _, tc := range []struct {
		name            string
		info            *gomcp.Implementation
		approvedAs      string
		client, version string
	}{
		{"names itself", &gomcp.Implementation{Name: "Acme", Version: "2.1"}, "Approved", "Acme", "2.1"},
		{"doesn't", nil, "Approved", "Approved", none},
		{"doesn't and has a private key", nil, "", none, none},
		{"has only a version", &gomcp.Implementation{Version: "2.1"}, "Approved", "Approved", none},
		{"has a name too long", &gomcp.Implementation{Name: long, Version: "2.1"}, "Approved", "Approved", none},
		{"has a line break in its name", &gomcp.Implementation{Name: "Ac\nme", Version: "2.1"}, "Approved", "Approved", none},
		{"has no version", &gomcp.Implementation{Name: "Acme"}, "Approved", "Acme", none},
		{"has a version too long", &gomcp.Implementation{Name: "Acme", Version: long}, "Approved", "Acme", none},
	} {
		if client, version := assistant(tc.info, tc.approvedAs); text(client) != tc.client || text(version) != tc.version {
			t.Errorf("an assistant that %s = %q %q, want %q %q", tc.name, text(client), text(version), tc.client, tc.version)
		}
	}
}
