package activity

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestPassiveEvents_ReachTheClient: both lists of events say which are passive, exclude_passive gets to the explorer, and
// somebody who has passive events alone was never seen, which isn't the same as in 1970. What the reader makes of passive
// events is events.TestReaderTellsPassiveEvents.
func TestPassiveEvents_ReachTheClient(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := t.Context()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	const projectID = "proj-activity-passive"
	at := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	testutil.InsertEvents(ctx, t, ch.Conn,
		testutil.Event{EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "visitor", Kind: "page_view", SessionID: uuid.NewString(), OccurTime: at},
		testutil.Event{EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "visitor", Kind: "payment_succeeded", SessionID: uuid.NewString(), OccurTime: at.Add(time.Hour)},
		testutil.Event{EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "away", Kind: "payment_succeeded", SessionID: uuid.NewString(), OccurTime: at.Add(-time.Hour)})

	srv := NewServer(ch.Conn, nil, dbread.New(pg.PgRO))
	reqCtx := authn.SetInfo(ctx, &rpc.Principal{AuthType: rpc.AuthTypePrivateKey, Project: &dbread.Project{ID: projectID}})

	check := func(what string, got []*activityv1.ActivityEvent, want ...bool) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %d events, want %d", what, len(got), len(want))
		}
		for i, e := range got {
			if !e.HasPassive() || e.GetPassive() != want[i] {
				t.Errorf("%s: passive of %s is %t (set: %t), want %t", what, e.GetKind(), e.GetPassive(), e.HasPassive(), want[i])
			}
		}
	}
	feed, err := srv.GetActivityFeed(reqCtx, connect.NewRequest(activityv1.GetActivityFeedRequest_builder{DistinctId: proto.String("visitor")}.Build()))
	if err != nil {
		t.Fatalf("GetActivityFeed: %v", err)
	}
	check("the feed", feed.Msg.GetEvents(), true, false)
	for _, tc := range []struct {
		what    string
		exclude *bool
		want    []bool
	}{
		{"the explorer", nil, []bool{true, false, true}},
		{"the explorer without passive events", proto.Bool(true), []bool{false}},
	} {
		explorer, err := srv.GetEventExplorer(reqCtx, connect.NewRequest(activityv1.GetEventExplorerRequest_builder{ExcludePassive: tc.exclude}.Build()))
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		check(tc.what, explorer.Msg.GetEvents(), tc.want...)
	}

	stats := func(distinctID string) *activityv1.ProfileStats {
		t.Helper()
		resp, err := srv.GetProfileStats(reqCtx, connect.NewRequest(activityv1.GetProfileStatsRequest_builder{DistinctId: proto.String(distinctID)}.Build()))
		if err != nil {
			t.Fatalf("GetProfileStats: %v", err)
		}
		return resp.Msg.GetStats()
	}
	if got := stats("visitor").GetLastSeen().AsTime(); !got.Equal(at) {
		t.Errorf("the visitor was last seen %v, want %v", got, at)
	}
	if away := stats("away"); away.HasLastSeen() || away.GetTotalEvents() != 1 {
		t.Errorf("whoever has passive events alone: last seen %v and %d events, want none and 1", away.GetLastSeen(), away.GetTotalEvents())
	}
}

// TestGetProfileSessions_AssistantReachesTheClient: a session in which an assistant used tools says so, also when it has no
// name, and somebody's own says nothing of one. Which is which is events.TestGetProfileSessions_NamesAssistants.
func TestGetProfileSessions_AssistantReachesTheClient(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := t.Context()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	const projectID = "proj-activity-assistants"
	at := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	for i, e := range []struct {
		kind   string
		custom map[string]string
	}{{"mcp_tool_called", map[string]string{"clientName": "ChatGPT"}}, {"mcp_tool_called", nil}, {"page_view", nil}} {
		testutil.InsertEvents(ctx, t, ch.Conn, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "visitor", Kind: e.kind, SessionID: uuid.NewString(),
			Custom: e.custom, OccurTime: at.Add(-time.Duration(i) * time.Hour),
		})
	}

	srv := NewServer(ch.Conn, nil, dbread.New(pg.PgRO))
	reqCtx := authn.SetInfo(ctx, &rpc.Principal{AuthType: rpc.AuthTypePrivateKey, Project: &dbread.Project{ID: projectID}})
	resp, err := srv.GetProfileSessions(reqCtx, connect.NewRequest(activityv1.GetProfileSessionsRequest_builder{DistinctId: proto.String("visitor")}.Build()))
	if err != nil {
		t.Fatalf("GetProfileSessions: %v", err)
	}
	var got []string
	for _, s := range resp.Msg.GetSessions() {
		got = append(got, fmt.Sprintf("%t %q", s.HasAssistant(), s.GetAssistant().GetName()))
	}
	if want := []string{`true "ChatGPT"`, `true ""`, `false ""`}; !slices.Equal(got, want) {
		t.Errorf("assistants = %v, want %v", got, want)
	}
}
