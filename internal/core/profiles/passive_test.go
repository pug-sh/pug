package profiles_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestProfilesList_PassiveEvents lists people whose last event came without them, such as a push that arrived after their
// last visit. That doesn't move when they were last seen, and has a time of its own. Each of the three orders by a last
// time puts the fixture in another order, and whoever has no such time comes last in both directions.
func TestProfilesList_PassiveEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	const projectID = "proj-passive"
	base := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	at := func(minute int) time.Time { return base.Add(time.Duration(minute) * time.Minute) }

	//             active  passive
	// anon-push     20      50
	// anon-came     40      10
	// anon-away      -      30
	// anon-quiet    25       -
	// u-1           35      60    visits under the linked id, and is paid for under the external one
	// u-2            -       -    identified, no activity
	seedProfile(ctx, t, ch, projectID, "u-1", "ext-1", `{}`, at(70))
	seedAlias(ctx, t, ch, projectID, "anon-1", "u-1")
	seedProfile(ctx, t, ch, projectID, "u-2", "ext-2", `{}`, at(70))
	var events []testutil.Event
	for _, e := range []struct {
		distinctID, kind string
		minute           int
	}{
		{"anon-push", "page_view", 20},
		{"anon-push", "notification_received", 50},
		{"anon-came", "notification_received", 10},
		{"anon-came", "page_view", 40},
		{"anon-away", "notification_received", 30},
		{"anon-quiet", "page_view", 25},
		{"anon-1", "page_view", 35},
		{"ext-1", "payment_succeeded", 60},
	} {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: e.distinctID, Kind: e.kind, SessionID: uuid.NewString(), OccurTime: at(e.minute),
		})
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	service := profiles.NewService(nil, ch.Conn)
	for _, tc := range []struct {
		order profiles.ListOrder
		want  []string
	}{
		{profiles.ListOrder{Sort: profiles.ListSortLastSeen}, []string{"anon-came", "u-1", "anon-quiet", "anon-push", "u-2", "anon-away"}},
		{profiles.ListOrder{Sort: profiles.ListSortLastSeen, Ascending: true}, []string{"anon-push", "anon-quiet", "u-1", "anon-came", "anon-away", "u-2"}},
		{profiles.ListOrder{Sort: profiles.ListSortLastPassiveEvent}, []string{"u-1", "anon-push", "anon-away", "anon-came", "u-2", "anon-quiet"}},
		{profiles.ListOrder{Sort: profiles.ListSortLastPassiveEvent, Ascending: true}, []string{"anon-came", "anon-away", "anon-push", "u-1", "anon-quiet", "u-2"}},
		{profiles.ListOrder{Sort: profiles.ListSortLastEvent}, []string{"u-1", "anon-push", "anon-came", "anon-away", "anon-quiet", "u-2"}},
		{profiles.ListOrder{Sort: profiles.ListSortLastEvent, Ascending: true}, []string{"anon-quiet", "anon-away", "anon-came", "anon-push", "u-1", "u-2"}},
	} {
		t.Run(orderName(tc.order), func(t *testing.T) {
			if got := walkList(ctx, t, service, projectID, tc.order, len(tc.want)); !slices.Equal(got, tc.want) {
				t.Fatalf("order = %v, want %v", got, tc.want)
			}
		})
	}

	// What a row says, which is the same when one person is looked up.
	type times struct {
		LastSeen, LastPassiveEvent, Updated string
		Events, Sessions                    int64
	}
	clock := func(at time.Time) string {
		if at.IsZero() {
			return "never"
		}
		return at.UTC().Format("15:04")
	}
	timesOf := func(p profiles.Profile) times {
		if p.Activity == nil {
			return times{}
		}
		return times{clock(p.Activity.LastSeen), clock(p.Activity.LastPassiveEvent), clock(p.UpdateTime), p.Activity.TotalEvents, p.Activity.Sessions}
	}
	want := map[string]times{
		"anon-push":  {"10:20", "10:50", "10:50", 2, 1},
		"anon-came":  {"10:40", "10:10", "10:40", 2, 1},
		"anon-away":  {"never", "10:30", "10:30", 1, 0},
		"anon-quiet": {"10:25", "never", "10:25", 1, 1},
		"u-1":        {"10:35", "11:00", "11:10", 2, 1},
		"u-2":        {},
	}
	listed, err := service.List(ctx, profiles.ListParams{ProjectID: projectID, PageSize: 100})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := map[string]times{}
	for _, p := range listed {
		got[p.ID] = timesOf(p.Profile)
		one, err := service.GetByID(ctx, projectID, p.ID, false)
		if err != nil {
			t.Errorf("GetByID(%q): %v", p.ID, err)
		} else if diff := cmp.Diff(p.Profile, one); diff != "" {
			t.Errorf("GetByID(%q) differs from the list (-list +got):\n%s", p.ID, diff)
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("List (-want +got):\n%s", diff)
	}
}

// TestHasPassiveEvents asks about projects with one event each. A bot's counts only where the list has bots.
func TestHasPassiveEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	at := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	bot := map[string]string{"$bot": "true", "$bot_reason": "user_agent"}
	var events []testutil.Event
	for project, e := range map[string]testutil.Event{
		"visited": {Kind: "page_view"},
		"pushed":  {Kind: "notification_received"},
		"marked":  {Kind: "export_ready", Auto: map[string]string{"$passive": "true"}},
		"opened":  {Kind: "notification_received", Auto: map[string]string{"$passive": "false"}},
		"crawled": {Kind: "notification_received", Auto: bot},
	} {
		e.EventID, e.ProjectID, e.DistinctID, e.SessionID, e.OccurTime = uuid.NewString(), project, "anon-1", uuid.NewString(), at
		events = append(events, e)
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	service := profiles.NewService(nil, ch.Conn)
	for _, tc := range []struct {
		project     string
		includeBots bool
		want        bool
	}{
		{"nobody", false, false},
		{"visited", false, false},
		{"pushed", false, true},
		{"marked", false, true},
		{"opened", false, false},
		{"crawled", false, false},
		{"crawled", true, true},
	} {
		t.Run(fmt.Sprintf("%s, bots=%t", tc.project, tc.includeBots), func(t *testing.T) {
			got, err := service.HasPassiveEvents(ctx, tc.project, tc.includeBots)
			if err != nil {
				t.Fatalf("HasPassiveEvents: %v", err)
			}
			if got != tc.want {
				t.Errorf("HasPassiveEvents = %t, want %t", got, tc.want)
			}
		})
	}
}
