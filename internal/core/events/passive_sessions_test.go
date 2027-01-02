package events_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/events"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// sessionEvent is an event of somebody's session, which has a name in these tests.
type sessionEvent struct {
	session, kind string
	minute        int
	auto, custom  map[string]string
}

// insertSessions writes what "visitor" did in a project, and returns the names of the sessions by their id.
func insertSessions(t *testing.T, ch *testutil.TestClickHouse, projectID string, began time.Time, happened []sessionEvent) map[string]string {
	t.Helper()
	ids, names := map[string]string{}, map[string]string{}
	var rows []testutil.Event
	for _, e := range happened {
		if ids[e.session] == "" {
			ids[e.session] = uuid.NewString()
			names[ids[e.session]] = e.session
		}
		rows = append(rows, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "visitor", Kind: e.kind, SessionID: ids[e.session],
			Auto: e.auto, Custom: e.custom, OccurTime: began.Add(time.Duration(e.minute) * time.Minute),
		})
	}
	testutil.InsertEvents(t.Context(), t, ch.Conn, rows...)
	return names
}

// TestGetProfileSessions_LeavesOutPassiveEvents lists the sessions of somebody whom passive events reached before, in and
// after their visits. Such an event doesn't begin a visit, nor make it longer, and is no session of its own.
func TestGetProfileSessions_LeavesOutPassiveEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	began := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	laptop := map[string]string{"$platform": "web", "$browser": "Firefox", "$os": "Ubuntu"}
	phone := map[string]string{"$platform": "android", "$os": "Android", "$device": "Pixel 11"}
	opened := map[string]string{"$passive": "false"}
	marked := map[string]string{"$passive": "true"}
	names := insertSessions(t, ch, "proj-passive", began, []sessionEvent{
		{"short", "notification_received", -10, phone, nil},
		{"short", "page_view", 0, laptop, nil},
		{"short", "page_view", 5, laptop, nil},
		{"short", "payment_failed", 20, nil, nil},
		{"short", "export_ready", 40, marked, nil},
		{"short", "notification_received", 50, phone, nil},
		{"a push", "notification_received", 90, phone, nil},
		{"long", "page_view", 120, laptop, nil},
		{"long", "page_view", 121, laptop, nil},
		{"long", "page_view", 132, laptop, nil},
		{"an export", "export_ready", 150, marked, nil},
		{"read at once", "notification_received", 180, opened, nil},
	})
	reader := events.NewReader(ch.Conn)

	type told struct {
		Began, Ended        string
		Events              int64
		Browser, OS, Device string
		Platform            string
	}
	want := map[string]told{
		"short":        {"10:00", "10:05", 2, "Firefox", "Ubuntu", "", "web"},
		"long":         {"12:00", "12:12", 3, "Firefox", "Ubuntu", "", "web"},
		"read at once": {"13:00", "13:00", 1, "", "", "", ""},
	}
	for sort, order := range map[events.ProfileSessionSort][]string{
		events.ProfileSessionSortStartedAt:  {"read at once", "long", "short"},
		events.ProfileSessionSortDuration:   {"long", "short", "read at once"},
		events.ProfileSessionSortEventCount: {"long", "short", "read at once"},
	} {
		t.Run(string(sort), func(t *testing.T) {
			var listed []string
			got := map[string]told{}
			params := events.ProfileSessionsParams{ProjectID: "proj-passive", DistinctID: "visitor", Sort: sort, PageSize: 1}
			for range len(names) + 1 {
				page, next, err := reader.GetProfileSessions(t.Context(), params)
				if err != nil {
					t.Fatalf("GetProfileSessions: %v", err)
				}
				for _, s := range page {
					listed = append(listed, names[s.SessionID])
					got[names[s.SessionID]] = told{
						s.StartedAt.UTC().Format("15:04"), s.EndedAt.UTC().Format("15:04"), s.EventCount, s.Browser, s.OS, s.Device, s.Platform,
					}
				}
				if params.PageToken = next; next == nil {
					break
				}
			}
			if !slices.Equal(listed, order) {
				t.Errorf("order = %q, want %q", listed, order)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("sessions (-want +got):\n%s", diff)
			}
		})
	}
}

// TestGetProfileSessions_PassiveEventOfABot lists a visit of which only a passive event is known to be a bot's. That makes the
// whole visit a bot's, as an active one would. Whoever asks for bots too gets it as its active events have it.
func TestGetProfileSessions_PassiveEventOfABot(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	began := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	names := insertSessions(t, ch, "proj-bot", began, []sessionEvent{
		{"a bot's", "page_view", 0, nil, nil},
		{"a bot's", "page_view", 5, nil, nil},
		{"a bot's", "notification_received", 9, map[string]string{"$bot": "true"}, nil},
		{"a person's", "page_view", 60, nil, nil},
		{"a person's", "page_view", 62, nil, nil},
		{"a person's", "notification_received", 69, nil, nil},
	})
	for includeBots, want := range map[bool][]string{
		false: {"a person's: 11:00 to 11:02, 2 events"},
		true:  {"a person's: 11:00 to 11:02, 2 events", "a bot's: 10:00 to 10:05, 2 events"},
	} {
		page, _, err := events.NewReader(ch.Conn).GetProfileSessions(t.Context(), events.ProfileSessionsParams{
			ProjectID: "proj-bot", DistinctID: "visitor", Sort: events.ProfileSessionSortStartedAt, PageSize: 10, IncludeBots: includeBots,
		})
		if err != nil {
			t.Fatalf("GetProfileSessions: %v", err)
		}
		var got []string
		for _, s := range page {
			got = append(got, fmt.Sprintf("%s: %s to %s, %d events",
				names[s.SessionID], s.StartedAt.UTC().Format("15:04"), s.EndedAt.UTC().Format("15:04"), s.EventCount))
		}
		if !slices.Equal(got, want) {
			t.Errorf("with bots %t: %q, want %q", includeBots, got, want)
		}
	}
}

// TestGetProfileSessions_NamesAssistants lists sessions in which an AI assistant used tools for somebody. It goes by what
// the assistant calls itself, which can change during a session, be empty or not be there. Whoever sends it without an SDK can
// take the name that the field has in the catalog. A session with anything else in it is somebody's own.
func TestGetProfileSessions_NamesAssistants(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	began := time.Date(2026, 11, 3, 10, 0, 0, 700_000_000, time.UTC) // a name can be in the last fraction of a second
	client := func(name string) map[string]string {
		return map[string]string{"toolName": "find_pets", "clientName": name}
	}
	happened := []sessionEvent{
		{"named", "mcp_tool_called", 0, nil, client("ChatGPT")},
		{"named", "mcp_resource_read", 1, nil, nil},
		{"renamed", "mcp_tool_called", 10, nil, client("copilot-beta")},
		{"renamed", "mcp_tool_called", 12, nil, client("Copilot")},
		{"renamed", "mcp_tool_called", 14, nil, client("")},
		{"renamed", "mcp_user_input_requested", 15, nil, nil},
		{"nameless", "mcp_prompt_used", 20, nil, nil},
		{"only listed the tools", "mcp_tools_listed", 30, nil, client("ChatGPT")},
		{"listed them last", "mcp_tool_called", 40, nil, client("ChatGPT")},
		{"listed them last", "mcp_tools_listed", 45, nil, client("Cursor")},
		{"with a renewal", "mcp_tool_called", 50, nil, client("ChatGPT")},
		{"with a renewal", "subscription_renewed", 51, nil, nil},
		{"sent under either name", "mcp_tool_called", 53, nil, client("copilot-beta")},
		{"sent under either name", "mcp_tool_called", 54, nil, map[string]string{"clientName": "", "client_name": "Copilot"}},
		{"sent under both names", "mcp_tool_called", 56, nil, map[string]string{"clientName": "ChatGPT", "client_name": "Cursor"}},
		{"in a visit", "page_view", 60, nil, nil},
		{"in a visit", "mcp_tool_called", 61, nil, client("ChatGPT")},
		{"a visit", "page_view", 70, nil, client("ChatGPT")},
		{"almost one of them", "mcprider_started", 80, nil, client("ChatGPT")},
	}
	names := insertSessions(t, ch, "proj-mcp", began, happened)
	// The nameless one's session in another project, and somebody else's events in it: neither gives it a name.
	for id, name := range names {
		if name != "nameless" {
			continue
		}
		for project, visitor := range map[string]string{"proj-other": "visitor", "proj-mcp": "somebody else"} {
			testutil.InsertEvents(t.Context(), t, ch.Conn, testutil.Event{
				EventID: uuid.NewString(), ProjectID: project, DistinctID: visitor, Kind: "mcp_tool_called", SessionID: id,
				Custom: client("Gemini"), OccurTime: began.Add(25 * time.Minute),
			})
		}
	}

	asked := &asksForNames{Conn: ch.Conn}
	whose := func(from int, sort events.ProfileSessionSort) map[string]string {
		t.Helper()
		sessions, _, err := events.NewReader(asked).GetProfileSessions(t.Context(), events.ProfileSessionsParams{
			ProjectID: "proj-mcp", DistinctID: "visitor", Sort: sort, TimeRange: commonv1.TimeRange_builder{
				From: timestamppb.New(began.Add(time.Duration(from) * time.Minute)), To: timestamppb.New(began.Add(2 * time.Hour)),
			}.Build(),
		})
		if err != nil {
			t.Fatalf("GetProfileSessions: %v", err)
		}
		got := map[string]string{}
		for _, s := range sessions {
			who := "somebody"
			if s.Assistant != nil {
				who = fmt.Sprintf("an assistant named %q", s.Assistant.Name)
			}
			got[names[s.SessionID]] = who
		}
		return got
	}
	want := map[string]string{
		"named":                  `an assistant named "ChatGPT"`,
		"renamed":                `an assistant named "Copilot"`,
		"nameless":               `an assistant named ""`,
		"with a renewal":         `an assistant named "ChatGPT"`,
		"listed them last":       `an assistant named "ChatGPT"`,
		"sent under either name": `an assistant named "Copilot"`,
		"sent under both names":  `an assistant named "ChatGPT"`,
		"in a visit":             "somebody",
		"a visit":                "somebody",
		"almost one of them":     "somebody",
	}
	for _, sort := range []events.ProfileSessionSort{
		events.ProfileSessionSortStartedAt, events.ProfileSessionSortDuration, events.ProfileSessionSortEventCount,
	} {
		asked.times = 0
		if diff := cmp.Diff(want, whose(0, sort)); diff != "" {
			t.Errorf("whose each session is, by %s (-want +got):\n%s", sort, diff)
		}
		if asked.times != 1 {
			t.Errorf("by %s, the names were looked up %d times, want once for the whole page", sort, asked.times)
		}
	}
	// Most pages have no assistant, and a name is in a wide column.
	asked.times = 0
	if whose(60, events.ProfileSessionSortStartedAt); asked.times != 0 {
		t.Error("names were looked up for a page without an assistant")
	}

	// The names are a convenience: without them it is still a list, and each assistant is still one.
	asked.fail = errors.New("too slow")
	for session, who := range want {
		if who != "somebody" {
			want[session] = `an assistant named ""`
		}
	}
	if diff := cmp.Diff(want, whose(0, events.ProfileSessionSortStartedAt)); diff != "" {
		t.Errorf("without the names (-want +got):\n%s", diff)
	}
}

// asksForNames counts how often the names of assistants are looked up, and fails that if it is told to.
type asksForNames struct {
	driver.Conn
	times int
	fail  error
}

func (c *asksForNames) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	if strings.Contains(query, "clientName") {
		if c.times++; c.fail != nil {
			return nil, c.fail
		}
	}
	return c.Conn.Query(ctx, query, args...)
}
