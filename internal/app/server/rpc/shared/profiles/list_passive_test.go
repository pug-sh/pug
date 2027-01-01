package profiles

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestList_SaysWhetherThereArePassiveEvents: has_passive_events is about the whole project, so it's true on a page without
// anybody who has one. It comes once, with the start of a list, as false or true. A client that goes on from a token knows
// it, and an absent field tells it so.
func TestList_SaysWhetherThereArePassiveEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := t.Context()
	ch := testutil.SetupClickHouse(t)
	at := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	seedCHProfiles(t, ctx, ch, "with", pageSize)
	seedCHProfiles(t, ctx, ch, "without", 1)
	testutil.InsertEvents(ctx, t, ch.Conn,
		testutil.Event{EventID: uuid.NewString(), ProjectID: "with", DistinctID: "away", Kind: "notification_received", SessionID: uuid.NewString(), OccurTime: at},
		testutil.Event{EventID: uuid.NewString(), ProjectID: "without", DistinctID: "visitor", Kind: "page_view", SessionID: uuid.NewString(), OccurTime: at},
		testutil.Event{
			EventID: uuid.NewString(), ProjectID: "without", DistinctID: "crawler", Kind: "notification_received", SessionID: uuid.NewString(),
			Auto: map[string]string{"$bot": "true", "$bot_reason": "user_agent"}, OccurTime: at,
		})

	// said is what each message of the answer to req says: "true", "false" or nothing.
	said := func(project string, req *profilesv1.ListRequest) (answers []string, next string) {
		t.Helper()
		client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn), nil), project)
		for _, page := range receiveListPages(t, ctx, client, req) {
			answer := ""
			if page.HasHasPassiveEvents() {
				answer = map[bool]string{false: "false", true: "true"}[page.GetHasPassiveEvents()]
			}
			answers, next = append(answers, answer), page.GetNextPageToken()
		}
		return answers, next
	}
	check := func(what string, got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %d messages, want %d", what, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: message %d says %q, want %q", what, i, got[i], want[i])
			}
		}
	}

	// Whoever was there first comes last, so the person with the event is on the second page.
	all, _ := said("with", &profilesv1.ListRequest{})
	check("everybody in one stream", all, "true", "")
	first, token := said("with", profilesv1.ListRequest_builder{PageSize: proto.Int32(1)}.Build())
	check("a first page", first, "true")
	second, _ := said("with", profilesv1.ListRequest_builder{PageSize: proto.Int32(1), PageToken: proto.String(token)}.Build())
	check("the page after it", second, "")
	none, _ := said("without", &profilesv1.ListRequest{})
	check("a project where only a bot has one", none, "false")
	bots, _ := said("without", profilesv1.ListRequest_builder{IncludeBots: proto.Bool(true)}.Build())
	check("the same with bots in the list", bots, "true")
}
