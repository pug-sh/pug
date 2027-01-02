package events_test

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pug-sh/pug/internal/core/events"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestGetActivityFeed(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	now := time.Now().Truncate(time.Second)
	sessionA := uuid.NewString()
	sessionB := uuid.NewString()

	seedEvents := []struct {
		kind      string
		offset    time.Duration
		sessionID string
	}{
		{"page_view", 0, sessionA},
		{"purchase", -1 * time.Minute, sessionA},
		{"signup", -2 * time.Minute, sessionA},
		{"page_view", -3 * time.Minute, sessionB},
		{"logout", -4 * time.Minute, sessionB},
	}
	for _, se := range seedEvents {
		eid := uuid.NewString()
		testutil.InsertEvent(ctx, t, ch.Conn, eid, "proj-1", "user-1", se.kind, se.sessionID,
			map[string]string{"$country": "US"},
			map[string]string{"plan": "pro"},
			now.Add(se.offset),
		)
	}

	err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"user-1", "proj-1", "ext-1", map[string]any{}, uint8(0), now, now,
	)
	if err != nil {
		t.Fatalf("seed profile user-1: %v", err)
	}

	err = ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		"anon-1", "user-1", "ext-1", "proj-1",
	)
	if err != nil {
		t.Fatalf("seed alias: %v", err)
	}

	anonEID := uuid.NewString()
	testutil.InsertEvent(ctx, t, ch.Conn, anonEID, "proj-1", "anon-1", "anon_action", sessionB,
		map[string]string{},
		map[string]string{},
		now.Add(-5*time.Minute),
	)

	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "ext-1", "identified_action", sessionB,
		map[string]string{},
		map[string]string{},
		now.Add(-6*time.Minute),
	)

	// Seed event for different project (should not appear in proj-1 queries).
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-2", "user-1", "other_project_event", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now,
	)

	reader := events.NewReader(ch.Conn)

	t.Run("returns all events with alias resolution", func(t *testing.T) {
		evts, cursor, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		if len(evts) != 7 {
			t.Fatalf("expected 7 events, got %d", len(evts))
		}
		if cursor != nil {
			t.Errorf("expected nil cursor, got %+v", cursor)
		}
	})

	t.Run("returns same events when queried by alias distinct id", func(t *testing.T) {
		evts, cursor, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "anon-1",
			PageSize:   100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		if len(evts) != 7 {
			t.Fatalf("expected 7 events, got %d", len(evts))
		}
		if cursor != nil {
			t.Errorf("expected nil cursor, got %+v", cursor)
		}
	})

	t.Run("returns same events when queried by external id", func(t *testing.T) {
		evts, cursor, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "ext-1",
			PageSize:   100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		if len(evts) != 7 {
			t.Fatalf("expected 7 events, got %d", len(evts))
		}
		if cursor != nil {
			t.Errorf("expected nil cursor, got %+v", cursor)
		}
	})

	t.Run("returns events for an alive profile with empty external id", func(t *testing.T) {
		if err := ch.Conn.Exec(ctx,
			`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			"anon-only", "proj-1", "", map[string]any{}, uint8(0), now, now,
		); err != nil {
			t.Fatalf("seed anon-only profile: %v", err)
		}

		anonOnlyEID := uuid.NewString()
		testutil.InsertEvent(ctx, t, ch.Conn, anonOnlyEID, "proj-1", "anon-only", "anon_only_event", uuid.NewString(),
			map[string]string{},
			map[string]string{},
			now.Add(-10*time.Minute),
		)

		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "anon-only",
			PageSize:   100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		if len(evts) != 1 {
			t.Fatalf("expected 1 event for alive anonymous profile, got %d", len(evts))
		}
		if evts[0].EventID != anonOnlyEID {
			t.Errorf("expected event %s, got %s", anonOnlyEID, evts[0].EventID)
		}
	})

	t.Run("dedups when profile id equals external id", func(t *testing.T) {
		if err := ch.Conn.Exec(ctx,
			`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			"u-shared", "proj-1", "u-shared", map[string]any{}, uint8(0), now, now,
		); err != nil {
			t.Fatalf("seed u-shared profile: %v", err)
		}

		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "u-shared", "shared_event", uuid.NewString(),
			map[string]string{},
			map[string]string{},
			now.Add(-11*time.Minute),
		)

		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "u-shared",
			PageSize:   100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		if len(evts) != 1 {
			t.Fatalf("expected 1 event for shared id/external-id profile, got %d", len(evts))
		}
	})

	t.Run("ordered by occur_time DESC", func(t *testing.T) {
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		for i := 1; i < len(evts); i++ {
			if evts[i].OccurTime.After(evts[i-1].OccurTime) {
				t.Errorf("not ordered DESC: [%d]=%v > [%d]=%v", i, evts[i].OccurTime, i-1, evts[i-1].OccurTime)
			}
		}
	})

	t.Run("filters by kind", func(t *testing.T) {
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:    "proj-1",
			DistinctID:   "user-1",
			EventFilters: []*commonv1.EventFilter{commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()},
			PageSize:     100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		if len(evts) != 2 {
			t.Fatalf("expected 2 page_view events, got %d", len(evts))
		}
	})

	t.Run("filters by session_id", func(t *testing.T) {
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			SessionID:  sessionA,
			PageSize:   100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		if len(evts) != 3 {
			t.Fatalf("expected 3 events for session A, got %d", len(evts))
		}
	})

	t.Run("pagination", func(t *testing.T) {
		evts1, cursor1, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   3,
		})
		if err != nil {
			t.Fatalf("page 1: %v", err)
		}
		if len(evts1) != 3 {
			t.Fatalf("page 1: expected 3, got %d", len(evts1))
		}
		if cursor1 == nil {
			t.Fatal("page 1: expected cursor")
		}

		evts2, cursor2, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   3,
			PageToken:  cursor1,
		})
		if err != nil {
			t.Fatalf("page 2: %v", err)
		}
		if len(evts2) != 3 {
			t.Fatalf("page 2: expected 3, got %d", len(evts2))
		}

		evts3, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   3,
			PageToken:  cursor2,
		})
		if err != nil {
			t.Fatalf("page 3: %v", err)
		}
		if len(evts3) != 1 {
			t.Fatalf("page 3: expected 1, got %d", len(evts3))
		}

		seen := make(map[string]bool)
		for _, e := range evts1 {
			seen[e.EventID] = true
		}
		for _, e := range evts2 {
			if seen[e.EventID] {
				t.Errorf("duplicate event %s across pages", e.EventID)
			}
		}
	})

	t.Run("default page size", func(t *testing.T) {
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		if len(evts) != 7 {
			t.Fatalf("expected 7 events with default page size, got %d", len(evts))
		}
	})

	t.Run("negative page size defaults to 100", func(t *testing.T) {
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   -5,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		// Default 100 is applied, we only have 7 events
		if len(evts) != 7 {
			t.Fatalf("expected 7 events with negative page size, got %d", len(evts))
		}
	})

	t.Run("page size capped at max", func(t *testing.T) {
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   5000,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		// Capped to 1000, we only have 7 events so all returned
		if len(evts) != 7 {
			t.Fatalf("expected 7 events with capped page size, got %d", len(evts))
		}
	})

	t.Run("empty for nonexistent profile", func(t *testing.T) {
		evts, cursor, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "nonexistent",
			PageSize:   100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		if len(evts) != 0 {
			t.Errorf("expected 0 events for nonexistent profile, got %d", len(evts))
		}
		if cursor != nil {
			t.Errorf("expected nil cursor for empty results, got %+v", cursor)
		}
	})

	t.Run("pagination ordering continuity", func(t *testing.T) {
		evts1, cursor1, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   3,
		})
		if err != nil {
			t.Fatalf("page 1: %v", err)
		}
		if cursor1 == nil {
			t.Fatal("page 1: expected cursor")
		}

		evts2, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   3,
			PageToken:  cursor1,
		})
		if err != nil {
			t.Fatalf("page 2: %v", err)
		}

		// Page 2's first event must not be after page 1's last event
		if len(evts1) > 0 && len(evts2) > 0 {
			lastP1 := evts1[len(evts1)-1]
			firstP2 := evts2[0]
			if firstP2.OccurTime.After(lastP1.OccurTime) {
				t.Errorf("page 2 starts after page 1 ends: p2[0]=%v > p1[last]=%v",
					firstP2.OccurTime, lastP1.OccurTime)
			}
		}
	})

	t.Run("pagination via encoded token", func(t *testing.T) {
		// Test the full encode, string, decode round-trip as used by the RPC handler
		evts1, cursor1, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   3,
		})
		if err != nil {
			t.Fatalf("page 1: %v", err)
		}
		if cursor1 == nil {
			t.Fatal("page 1: expected cursor")
		}

		// Encode to string and decode back (simulates what the handler does)
		token, err := cursor1.Encode()
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		decoded, err := events.DecodeEventCursor(token)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}

		evts2, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   3,
			PageToken:  decoded,
		})
		if err != nil {
			t.Fatalf("page 2: %v", err)
		}
		if len(evts2) != 3 {
			t.Fatalf("page 2: expected 3, got %d", len(evts2))
		}

		// No overlap with page 1
		seen := make(map[string]bool)
		for _, e := range evts1 {
			seen[e.EventID] = true
		}
		for _, e := range evts2 {
			if seen[e.EventID] {
				t.Errorf("duplicate event %s across encode/decode pagination", e.EventID)
			}
		}
	})

	t.Run("filters by time_range", func(t *testing.T) {
		// Time range covers only the first 2 events (now and now-1min)
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   100,
			TimeRange: commonv1.TimeRange_builder{
				From: timestamppb.New(now.Add(-90 * time.Second)),
				To:   timestamppb.New(now.Add(time.Second)),
			}.Build(),
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		if len(evts) != 2 {
			t.Fatalf("expected 2 events in time range, got %d", len(evts))
		}
		for _, e := range evts {
			if e.OccurTime.Before(now.Add(-90*time.Second)) || !e.OccurTime.Before(now.Add(time.Second)) {
				t.Errorf("event %s occur_time %v outside time range", e.EventID, e.OccurTime)
			}
		}
	})

	t.Run("filters by property", func(t *testing.T) {
		// Filter for $country = US: only user-1 events have this, not anon-1
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   100,
			PropertyFilters: []*commonv1.PropertyFilter{
				commonv1.PropertyFilter_builder{
					Property: proto.String("$country"),
					Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
					Value:    proto.String("US"),
				}.Build(),
			},
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		// 5 user-1 events have $country=US, anon-1 does not
		if len(evts) != 5 {
			t.Fatalf("expected 5 events with $country=US, got %d", len(evts))
		}
	})

	t.Run("filters by custom property", func(t *testing.T) {
		// Filter for plan = pro: only user-1 events have this
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			PageSize:   100,
			PropertyFilters: []*commonv1.PropertyFilter{
				commonv1.PropertyFilter_builder{
					Property: proto.String("plan"),
					Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
					Value:    proto.String("pro"),
				}.Build(),
			},
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		if len(evts) != 5 {
			t.Fatalf("expected 5 events with plan=pro, got %d", len(evts))
		}
	})

	t.Run("scoped to project", func(t *testing.T) {
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-2",
			DistinctID: "user-1",
			PageSize:   100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed (proj-2): %v", err)
		}
		if len(evts) != 1 {
			t.Errorf("expected 1 event for proj-2/user-1, got %d", len(evts))
		}
	})

	t.Run("combined filters", func(t *testing.T) {
		// kind=page_view + sessionA + time range covering first 2 events + $country=US
		// Only the first page_view (now, sessionA) matches all criteria
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:    "proj-1",
			DistinctID:   "user-1",
			EventFilters: []*commonv1.EventFilter{commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()},
			SessionID:    sessionA,
			PageSize:     100,
			TimeRange: commonv1.TimeRange_builder{
				From: timestamppb.New(now.Add(-90 * time.Second)),
				To:   timestamppb.New(now.Add(time.Second)),
			}.Build(),
			PropertyFilters: []*commonv1.PropertyFilter{
				commonv1.PropertyFilter_builder{
					Property: proto.String("$country"),
					Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
					Value:    proto.String("US"),
				}.Build(),
			},
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		// page_view at now (sessionA, in time range, $country=US) = 1 match
		if len(evts) != 1 {
			t.Fatalf("expected 1 event with combined filters, got %d", len(evts))
		}
		if evts[0].Kind != "page_view" {
			t.Errorf("expected kind page_view, got %s", evts[0].Kind)
		}
	})

	t.Run("multi-event filters", func(t *testing.T) {
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			EventFilters: []*commonv1.EventFilter{
				commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
				commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build(),
			},
			PageSize: 100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		// 2 page_view + 1 purchase = 3
		if len(evts) != 3 {
			t.Fatalf("expected 3 events for multi-event filter, got %d", len(evts))
		}
		for _, e := range evts {
			if e.Kind != "page_view" && e.Kind != "purchase" {
				t.Errorf("unexpected kind %s", e.Kind)
			}
		}
	})

	t.Run("multi-event with per-event filters", func(t *testing.T) {
		evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			EventFilters: []*commonv1.EventFilter{
				commonv1.EventFilter_builder{
					Kind: proto.String("page_view"),
					Filters: []*commonv1.PropertyFilter{
						commonv1.PropertyFilter_builder{Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("US")}.Build(),
					},
				}.Build(),
				commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build(),
			},
			PageSize: 100,
		})
		if err != nil {
			t.Fatalf("GetActivityFeed: %v", err)
		}
		// 2 page_view (all have $country=US) + 1 signup = 3
		if len(evts) != 3 {
			t.Fatalf("expected 3 events, got %d", len(evts))
		}
	})
}

// TestActivityFeed_MergedAnonymousProfile lives in its own test function so
// the merged-profile seed data (a tombstoned anonymous profile aliased to a
// live profile) cannot leak into other subtests' identity spaces. It pins the
// is_deleted=0 guard on the direct-profile lookup: without it, the lookup
// would return the tombstone and skip the alias-resolution path.
func TestActivityFeed_MergedAnonymousProfile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"user-merged", "proj-1", "ext-merged", map[string]any{}, uint8(0), now, now,
	); err != nil {
		t.Fatalf("seed target profile: %v", err)
	}

	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"anon-merged", "proj-1", "", map[string]any{}, uint8(1), now.Add(-1*time.Minute), now.Add(-1*time.Minute),
	); err != nil {
		t.Fatalf("seed merged anonymous profile tombstone: %v", err)
	}

	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		"anon-merged", "user-merged", "ext-merged", "proj-1",
	); err != nil {
		t.Fatalf("seed merged alias: %v", err)
	}

	for _, seed := range []struct {
		distinctID string
		kind       string
		offset     time.Duration
	}{
		{distinctID: "user-merged", kind: "merged_profile_direct", offset: -7 * time.Minute},
		{distinctID: "ext-merged", kind: "merged_profile_external", offset: -8 * time.Minute},
		{distinctID: "anon-merged", kind: "merged_profile_alias", offset: -9 * time.Minute},
	} {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", seed.distinctID, seed.kind, uuid.NewString(),
			map[string]string{},
			map[string]string{},
			now.Add(seed.offset),
		)
	}

	reader := events.NewReader(ch.Conn)
	evts, cursor, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
		ProjectID:  "proj-1",
		DistinctID: "anon-merged",
		PageSize:   100,
	})
	if err != nil {
		t.Fatalf("GetActivityFeed: %v", err)
	}
	if len(evts) != 3 {
		t.Fatalf("expected 3 events for merged anonymous query, got %d", len(evts))
	}
	if cursor != nil {
		t.Errorf("expected nil cursor, got %+v", cursor)
	}

	kinds := make(map[string]bool, len(evts))
	for _, evt := range evts {
		kinds[evt.Kind] = true
	}
	for _, kind := range []string{"merged_profile_direct", "merged_profile_external", "merged_profile_alias"} {
		if !kinds[kind] {
			t.Fatalf("expected merged anonymous query to include %s", kind)
		}
	}
}

// TestActivityFeed_AliasReassignment verifies that reassigning an alias from
// one profile to another correctly redirects events in both directions:
// querying the alias resolves to the new target, and querying the old target
// no longer surfaces the alias's events.
func TestActivityFeed_AliasReassignment(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	insertTimeOld := now.Add(-10 * time.Minute)
	insertTimeNew := now.Add(-9 * time.Minute)

	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"user-1", "proj-1", "ext-1", map[string]any{}, uint8(0), now, now,
	); err != nil {
		t.Fatalf("seed profile user-1: %v", err)
	}

	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"user-2", "proj-1", "ext-2", map[string]any{}, uint8(0), now, now,
	); err != nil {
		t.Fatalf("seed profile user-2: %v", err)
	}

	// Alias mapping is reassigned: moved-alias to user-1 (old), then to user-2 (new).
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id, insert_time) VALUES (?, ?, ?, ?, ?)`,
		"moved-alias", "user-1", "ext-1", "proj-1", insertTimeOld,
	); err != nil {
		t.Fatalf("seed stale alias mapping: %v", err)
	}

	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id, insert_time) VALUES (?, ?, ?, ?, ?)`,
		"moved-alias", "user-2", "ext-2", "proj-1", insertTimeNew,
	); err != nil {
		t.Fatalf("seed latest alias mapping: %v", err)
	}

	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-1", "user_1_direct", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-5*time.Minute),
	)

	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-2", "user_2_direct", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-6*time.Minute),
	)

	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "moved-alias", "moved_alias_event", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-7*time.Minute),
	)

	reader := events.NewReader(ch.Conn)

	// Forward direction: querying the moved alias resolves to user-2 and
	// returns user-2's direct event plus the alias's own event.
	evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
		ProjectID:  "proj-1",
		DistinctID: "moved-alias",
		PageSize:   100,
	})
	if err != nil {
		t.Fatalf("GetActivityFeed moved-alias: %v", err)
	}
	if len(evts) != 2 {
		t.Fatalf("expected 2 events for reassigned alias, got %d", len(evts))
	}

	foundDirect := false
	foundAlias := false
	for _, e := range evts {
		switch e.Kind {
		case "user_2_direct":
			if e.DistinctID != "user-2" {
				t.Fatalf("expected user-2 direct event, got distinct_id %q", e.DistinctID)
			}
			foundDirect = true
		case "moved_alias_event":
			if e.DistinctID != "moved-alias" {
				t.Fatalf("expected moved-alias event, got distinct_id %q", e.DistinctID)
			}
			foundAlias = true
		default:
			t.Fatalf("unexpected event kind for reassigned alias query: %s", e.Kind)
		}
	}
	if !foundDirect || !foundAlias {
		t.Fatalf("expected both direct and alias events for current profile, got direct=%v alias=%v", foundDirect, foundAlias)
	}

	// Reverse direction: querying user-1 must not surface moved_alias_event.
	// getAliasIDs must exclude moved-alias since its argMax row now points to
	// user-2. A regression to a non-argMax query would leak the alias event
	// here, which the forward direction alone cannot detect.
	evtsUser1, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
		ProjectID:  "proj-1",
		DistinctID: "user-1",
		PageSize:   100,
	})
	if err != nil {
		t.Fatalf("GetActivityFeed user-1: %v", err)
	}
	foundUser1 := false
	for _, e := range evtsUser1 {
		if e.Kind == "moved_alias_event" {
			t.Fatal("stale alias should not bleed events into user-1's feed after reassignment")
		}
		if e.Kind == "user_1_direct" {
			foundUser1 = true
		}
	}
	if !foundUser1 {
		t.Fatal("expected user-1's direct event in feed")
	}
	if len(evtsUser1) != 1 {
		t.Fatalf("expected exactly 1 event for user-1 after reassignment, got %d", len(evtsUser1))
	}
}

// TestActivityFeed_LookupPrecedence pins the direct-profile-id, then alias-id, then
// external-id resolution order in getProfileIDForIdentifier. The test seeds a
// value that is simultaneously profile-A's id AND alias-id for profile-B AND
// external-id for profile-C, then asserts the query for that value resolves
// to profile-A's events. A regression that swaps the lookup stages (e.g.
// alias-first) would resolve to profile-B and surface its events instead.
func TestActivityFeed_LookupPrecedence(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	// "shared" plays all three identifier roles.
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"shared", "proj-1", "ext-A", map[string]any{}, uint8(0), now, now,
	); err != nil {
		t.Fatalf("seed profile A: %v", err)
	}

	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"user-B", "proj-1", "ext-B", map[string]any{}, uint8(0), now, now,
	); err != nil {
		t.Fatalf("seed profile B: %v", err)
	}

	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"user-C", "proj-1", "shared", map[string]any{}, uint8(0), now, now,
	); err != nil {
		t.Fatalf("seed profile C: %v", err)
	}

	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		"shared", "user-B", "ext-B", "proj-1",
	); err != nil {
		t.Fatalf("seed alias: %v", err)
	}

	aEID := uuid.NewString()
	testutil.InsertEvent(ctx, t, ch.Conn, aEID, "proj-1", "shared", "profile_A_event", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-1*time.Minute),
	)

	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-B", "profile_B_event", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-2*time.Minute),
	)

	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-C", "profile_C_event", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-3*time.Minute),
	)

	reader := events.NewReader(ch.Conn)
	evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
		ProjectID:  "proj-1",
		DistinctID: "shared",
		PageSize:   100,
	})
	if err != nil {
		t.Fatalf("GetActivityFeed: %v", err)
	}

	// Direct-profile lookup wins: only profile A's events surface.
	// ext-A is profile A's external_id, but no events are keyed by "ext-A",
	// so the resolved IN (...) filter expands to ("shared", "ext-A") and
	// matches only the "shared"-keyed event.
	for _, e := range evts {
		if e.Kind == "profile_B_event" {
			t.Fatalf("alias-first regression: profile B event leaked into query for shared")
		}
		if e.Kind == "profile_C_event" {
			t.Fatalf("external-id-first regression: profile C event leaked into query for shared")
		}
	}
	if len(evts) != 1 {
		t.Fatalf("expected exactly 1 event (profile A direct), got %d", len(evts))
	}
	if evts[0].EventID != aEID {
		t.Fatalf("expected profile A event %s, got %s (kind %s)", aEID, evts[0].EventID, evts[0].Kind)
	}
}

// TestActivityFeed_AliasToTombstoneExternalIDGuard pins the is_deleted=0
// guard in getExternalIDForProfile. Setup: an alias points at a soft-deleted
// profile P (e.g., a race where P was tombstoned after the alias was
// recorded). Events keyed by P's stale external_id exist. The guard at
// reader.go's getExternalIDForProfile must exclude those events from the
// resolved IN (...) filter; without it, the stale external_id leaks through.
func TestActivityFeed_AliasToTombstoneExternalIDGuard(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	// Tombstoned profile with a non-empty external_id.
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"P", "proj-1", "ext-stale", map[string]any{}, uint8(1), now.Add(-1*time.Hour), now.Add(-1*time.Hour),
	); err != nil {
		t.Fatalf("seed tombstoned profile: %v", err)
	}

	// Alias still points at the tombstoned profile.
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		"alias-X", "P", "ext-stale", "proj-1",
	); err != nil {
		t.Fatalf("seed alias to tombstone: %v", err)
	}

	// Event keyed by the stale external_id. With the guard, this should NOT
	// surface because the soft-deleted profile's external_id is excluded.
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "ext-stale", "stale_external_event", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-30*time.Minute),
	)

	// Event keyed by the alias itself. This SHOULD surface: alias resolution
	// doesn't filter by profile-alive status (only the external-id lookup does).
	aliasEID := uuid.NewString()
	testutil.InsertEvent(ctx, t, ch.Conn, aliasEID, "proj-1", "alias-X", "alias_event", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-20*time.Minute),
	)

	reader := events.NewReader(ch.Conn)
	evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
		ProjectID:  "proj-1",
		DistinctID: "alias-X",
		PageSize:   100,
	})
	if err != nil {
		t.Fatalf("GetActivityFeed: %v", err)
	}

	for _, e := range evts {
		if e.Kind == "stale_external_event" {
			t.Fatal("getExternalIDForProfile leaked the soft-deleted profile's external_id into the IN filter")
		}
	}
	// Only the alias event should be present: the events for P (its id) and
	// ext-stale (its external_id) are filtered by the is_deleted=0 guard, and
	// there are no other aliases of P.
	if len(evts) != 1 {
		t.Fatalf("expected exactly 1 event (the alias-keyed event), got %d", len(evts))
	}
	if evts[0].EventID != aliasEID {
		t.Fatalf("expected alias event %s, got %s", aliasEID, evts[0].EventID)
	}
}

// TestActivityFeed_CrossProjectIdentifierCollision pins the project_id filter
// inside latestProfilesQuery. Setup: proj-1 has profile "proj1-user" with
// alias "shared-id" and external_id "proj1-ext". proj-2 has a different
// profile whose id is also "shared-id" with external_id "proj2-ext". Without
// the project_id filter on the latestProfilesQuery CTE, a proj-1 query for
// "shared-id" would resolve via direct-id lookup to proj-2's identity space
// (returning "proj2-ext" as the external_id), causing a proj-1 event keyed
// by "proj2-ext" to leak into the result and the legitimate proj1-user-keyed
// event to be missed.
func TestActivityFeed_CrossProjectIdentifierCollision(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	// proj-1: profile + alias mapping shared-id to proj1-user.
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"proj1-user", "proj-1", "proj1-ext", map[string]any{}, uint8(0), now, now,
	); err != nil {
		t.Fatalf("seed proj-1 profile: %v", err)
	}
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		"shared-id", "proj1-user", "proj1-ext", "proj-1",
	); err != nil {
		t.Fatalf("seed proj-1 alias: %v", err)
	}

	// proj-2: a profile whose id collides with proj-1's alias text. With the
	// project filter removed, the direct lookup for "shared-id" would short-
	// circuit on this proj-2 row and never reach proj-1's alias.
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"shared-id", "proj-2", "proj2-ext", map[string]any{}, uint8(0), now, now,
	); err != nil {
		t.Fatalf("seed proj-2 colliding profile: %v", err)
	}

	// Three proj-1 events that distinguish correct vs regression resolution.
	// Correct path: ids resolved to ("proj1-user", "proj1-ext", "shared-id")
	// matches all three direct/external/alias events.
	// Regression path: ids resolved to ("shared-id", "proj2-ext") misses the
	// proj1-user and proj1-ext events, and surfaces the unrelated proj2-ext
	// event that doesn't belong to proj1-user.
	directEID := uuid.NewString()
	testutil.InsertEvent(ctx, t, ch.Conn, directEID, "proj-1", "proj1-user", "proj1_direct_event", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-1*time.Minute),
	)

	externalEID := uuid.NewString()
	testutil.InsertEvent(ctx, t, ch.Conn, externalEID, "proj-1", "proj1-ext", "proj1_external_event", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-2*time.Minute),
	)

	aliasEID := uuid.NewString()
	testutil.InsertEvent(ctx, t, ch.Conn, aliasEID, "proj-1", "shared-id", "proj1_alias_event", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-3*time.Minute),
	)

	// Unrelated proj-1 event keyed by proj-2's external_id. Belongs to some
	// other proj-1 user; must not surface in proj1-user's feed.
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "proj2-ext", "unrelated_proj1_event", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.Add(-4*time.Minute),
	)

	reader := events.NewReader(ch.Conn)
	evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
		ProjectID:  "proj-1",
		DistinctID: "shared-id",
		PageSize:   100,
	})
	if err != nil {
		t.Fatalf("GetActivityFeed: %v", err)
	}

	for _, e := range evts {
		if e.Kind == "unrelated_proj1_event" {
			t.Fatal("cross-project leak: regression resolved through proj-2's profile, surfacing an unrelated event keyed by proj-2's external_id")
		}
	}

	gotKinds := make(map[string]string, len(evts))
	for _, e := range evts {
		gotKinds[e.Kind] = e.EventID
	}
	for _, want := range []string{"proj1_direct_event", "proj1_external_event", "proj1_alias_event"} {
		if _, ok := gotKinds[want]; !ok {
			t.Fatalf("missing %s: alias resolution likely short-circuited through proj-2's profile", want)
		}
	}
	if len(evts) != 3 {
		t.Fatalf("expected exactly 3 events (direct + external + alias), got %d", len(evts))
	}
}

func TestGetEventExplorer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	now := time.Now().Truncate(time.Second)
	sessionA := uuid.NewString()
	sessionB := uuid.NewString()

	// Seed events for multiple users in proj-1.
	seedData := []struct {
		distinctID string
		kind       string
		offset     time.Duration
		sessionID  string
		country    string
	}{
		{"user-1", "page_view", 0, sessionA, "US"},
		{"user-1", "purchase", -1 * time.Minute, sessionA, "US"},
		{"user-2", "page_view", -2 * time.Minute, sessionB, "DE"},
		{"user-2", "signup", -3 * time.Minute, sessionB, "DE"},
		{"user-3", "page_view", -4 * time.Minute, sessionA, "US"},
	}
	for _, se := range seedData {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", se.distinctID, se.kind, se.sessionID,
			map[string]string{"$country": se.country},
			map[string]string{},
			now.Add(se.offset),
		)
	}

	// Seed alias: anon-1 to user-1 (should NOT be resolved by event explorer).
	err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		"anon-1", "user-1", "ext-1", "proj-1",
	)
	if err != nil {
		t.Fatalf("seed alias: %v", err)
	}

	// Seed event under anon-1.
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "anon-1", "anon_action", sessionB,
		map[string]string{},
		map[string]string{},
		now.Add(-5*time.Minute),
	)

	// Seed event for different project.
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-2", "user-1", "other_project", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now,
	)

	reader := events.NewReader(ch.Conn)

	t.Run("returns all project events without distinct_id", func(t *testing.T) {
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-1",
			PageSize:  100,
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		// 5 seeded + 1 anon = 6 events in proj-1
		if len(evts) != 6 {
			t.Fatalf("expected 6 events, got %d", len(evts))
		}
	})

	t.Run("filters by optional distinct_id", func(t *testing.T) {
		distinctID := "user-2"
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID:  "proj-1",
			DistinctID: distinctID,
			PageSize:   100,
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		if len(evts) != 2 {
			t.Fatalf("expected 2 events for user-2, got %d", len(evts))
		}
		for _, e := range evts {
			if e.DistinctID != "user-2" {
				t.Errorf("expected distinct_id user-2, got %s", e.DistinctID)
			}
		}
	})

	t.Run("does not resolve aliases", func(t *testing.T) {
		// Query for user-1: should NOT include anon-1 events
		distinctID := "user-1"
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID:  "proj-1",
			DistinctID: distinctID,
			PageSize:   100,
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		// Only 2 user-1 events (not 3 with alias)
		if len(evts) != 2 {
			t.Fatalf("expected 2 events for user-1 (no alias resolution), got %d", len(evts))
		}
		for _, e := range evts {
			if e.DistinctID != "user-1" {
				t.Errorf("expected distinct_id user-1, got %s", e.DistinctID)
			}
		}
	})

	t.Run("scoped to project", func(t *testing.T) {
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-2",
			PageSize:  100,
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		if len(evts) != 1 {
			t.Errorf("expected 1 event for proj-2, got %d", len(evts))
		}
	})

	t.Run("ordered by occur_time DESC", func(t *testing.T) {
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-1",
			PageSize:  100,
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		for i := 1; i < len(evts); i++ {
			if evts[i].OccurTime.After(evts[i-1].OccurTime) {
				t.Errorf("not ordered DESC: [%d]=%v > [%d]=%v", i, evts[i].OccurTime, i-1, evts[i-1].OccurTime)
			}
		}
	})

	t.Run("filters by kind", func(t *testing.T) {
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID:    "proj-1",
			EventFilters: []*commonv1.EventFilter{commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()},
			PageSize:     100,
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		// user-1, user-2, user-3 each have one page_view = 3
		if len(evts) != 3 {
			t.Fatalf("expected 3 page_view events, got %d", len(evts))
		}
	})

	t.Run("filters by session_id", func(t *testing.T) {
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-1",
			SessionID: sessionA,
			PageSize:  100,
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		// sessionA: user-1 page_view, user-1 purchase, user-3 page_view = 3
		if len(evts) != 3 {
			t.Fatalf("expected 3 events for session A, got %d", len(evts))
		}
	})

	t.Run("filters by time_range", func(t *testing.T) {
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-1",
			PageSize:  100,
			TimeRange: commonv1.TimeRange_builder{
				From: timestamppb.New(now.Add(-90 * time.Second)),
				To:   timestamppb.New(now.Add(time.Second)),
			}.Build(),
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		// now (user-1 page_view) and now-1min (user-1 purchase) = 2
		if len(evts) != 2 {
			t.Fatalf("expected 2 events in time range, got %d", len(evts))
		}
	})

	t.Run("filters by property", func(t *testing.T) {
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-1",
			PageSize:  100,
			PropertyFilters: []*commonv1.PropertyFilter{
				commonv1.PropertyFilter_builder{
					Property: proto.String("$country"),
					Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
					Value:    proto.String("DE"),
				}.Build(),
			},
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		// user-2 has 2 events with $country=DE
		if len(evts) != 2 {
			t.Fatalf("expected 2 events with $country=DE, got %d", len(evts))
		}
	})

	t.Run("filters by a person's property", func(t *testing.T) {
		for id, properties := range map[string]string{"user-1": `{"plan":"pro"}`, "user-2": `{"plan":"free"}`} {
			if err := ch.Conn.Exec(ctx,
				`INSERT INTO profiles (id, project_id, properties) VALUES (?, ?, ?)`,
				id, "proj-1", properties,
			); err != nil {
				t.Fatalf("seed profile: %v", err)
			}
		}
		// anon-1 is user-1. Nothing is known about user-3, who isn't on pro either.
		for operator, want := range map[commonv1.FilterOperator][]string{
			commonv1.FilterOperator_FILTER_OPERATOR_EQUALS:     {"user-1 page_view", "user-1 purchase", "anon-1 anon_action"},
			commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS: {"user-2 page_view", "user-2 signup", "user-3 page_view"},
		} {
			evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
				ProjectID: "proj-1",
				PageSize:  100,
				PropertyFilters: []*commonv1.PropertyFilter{
					commonv1.PropertyFilter_builder{
						Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
						Property: proto.String("plan"),
						Operator: operator.Enum(),
						Value:    proto.String("pro"),
					}.Build(),
				},
			})
			if err != nil {
				t.Fatalf("GetEventExplorer: %v", err)
			}
			var got []string
			for _, e := range evts {
				got = append(got, e.DistinctID+" "+e.Kind)
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s: got %v, want %v", operator, got, want)
			}
		}
	})

	t.Run("pagination", func(t *testing.T) {
		evts1, cursor1, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-1",
			PageSize:  3,
		})
		if err != nil {
			t.Fatalf("page 1: %v", err)
		}
		if len(evts1) != 3 {
			t.Fatalf("page 1: expected 3, got %d", len(evts1))
		}
		if cursor1 == nil {
			t.Fatal("page 1: expected cursor")
		}

		evts2, cursor2, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-1",
			PageSize:  3,
			PageToken: cursor1,
		})
		if err != nil {
			t.Fatalf("page 2: %v", err)
		}
		if len(evts2) != 3 {
			t.Fatalf("page 2: expected 3, got %d", len(evts2))
		}

		evts3, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-1",
			PageSize:  3,
			PageToken: cursor2,
		})
		if err != nil {
			t.Fatalf("page 3: %v", err)
		}
		if len(evts3) != 0 {
			t.Fatalf("page 3: expected 0, got %d", len(evts3))
		}

		// No overlap
		seen := make(map[string]bool)
		for _, e := range evts1 {
			seen[e.EventID] = true
		}
		for _, e := range evts2 {
			if seen[e.EventID] {
				t.Errorf("duplicate event %s across pages", e.EventID)
			}
		}
	})

	t.Run("combined filters", func(t *testing.T) {
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID:    "proj-1",
			EventFilters: []*commonv1.EventFilter{commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()},
			SessionID:    sessionA,
			PageSize:     100,
			TimeRange: commonv1.TimeRange_builder{
				From: timestamppb.New(now.Add(-90 * time.Second)),
				To:   timestamppb.New(now.Add(time.Second)),
			}.Build(),
			PropertyFilters: []*commonv1.PropertyFilter{
				commonv1.PropertyFilter_builder{
					Property: proto.String("$country"),
					Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
					Value:    proto.String("US"),
				}.Build(),
			},
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		// page_view + sessionA + time range (now to now-90s) + $country=US = user-1 page_view only
		if len(evts) != 1 {
			t.Fatalf("expected 1 event with combined filters, got %d", len(evts))
		}
	})

	t.Run("multi-event filters", func(t *testing.T) {
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-1",
			EventFilters: []*commonv1.EventFilter{
				commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
				commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build(),
			},
			PageSize: 100,
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		// 3 page_view (one per user) + 1 purchase = 4
		if len(evts) != 4 {
			t.Fatalf("expected 4 events for multi-event filter, got %d", len(evts))
		}
		for _, e := range evts {
			if e.Kind != "page_view" && e.Kind != "purchase" {
				t.Errorf("unexpected kind %s", e.Kind)
			}
		}
	})

	t.Run("multi-event with per-event filters", func(t *testing.T) {
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-1",
			EventFilters: []*commonv1.EventFilter{
				commonv1.EventFilter_builder{
					Kind: proto.String("page_view"),
					Filters: []*commonv1.PropertyFilter{
						commonv1.PropertyFilter_builder{Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("US")}.Build(),
					},
				}.Build(),
				commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build(),
			},
			PageSize: 100,
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		// page_view with $country=US: user-1 (US) + user-3 (US) = 2. user-2 has $country=DE, excluded.
		// signup: user-2 = 1. Total = 3.
		if len(evts) != 3 {
			t.Fatalf("expected 3 events, got %d", len(evts))
		}
	})
}

func TestEventCursor_RoundTrip(t *testing.T) {
	original := &events.EventCursor{
		OccurTime: time.Date(2026, 3, 26, 12, 0, 0, 0, time.UTC),
		EventID:   "evt-123",
	}

	token, err := original.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if token == "" {
		t.Fatal("Encode returned empty token")
	}

	decoded, err := events.DecodeEventCursor(token)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	if !decoded.OccurTime.Equal(original.OccurTime) {
		t.Errorf("OccurTime mismatch: got %v, want %v", decoded.OccurTime, original.OccurTime)
	}
	if decoded.EventID != original.EventID {
		t.Errorf("EventID mismatch: got %q, want %q", decoded.EventID, original.EventID)
	}
}

func TestDecodeEventCursor_Invalid(t *testing.T) {
	tests := []struct {
		name  string
		token string
	}{
		{"invalid base64", "!!!not-base64!!!"},
		{"invalid json", "bm90LWpzb24"},                                       // base64 of "not-json"
		{"empty event_id", "eyJ0IjoiMjAyNi0wMS0wMVQwMDowMDowMFoiLCJlIjoiIn0"}, // {"t":"2026-01-01T00:00:00Z","e":""}
		{"zero time", "eyJ0IjoiMDAwMS0wMS0wMVQwMDowMDowMFoiLCJlIjoiYWJjIn0"},  // {"t":"0001-01-01T00:00:00Z","e":"abc"}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := events.DecodeEventCursor(tt.token); err == nil {
				t.Error("expected error, got nil")
			}
		})
	}
}

func eventIDs(evts []events.Event) []string {
	ids := make([]string, len(evts))
	for i, e := range evts {
		ids[i] = e.EventID
	}
	return ids
}

// pageThrough reads every page of one event and returns the events in the
// order the pages gave them.
func pageThrough(t *testing.T, read func(token *events.EventCursor) ([]events.Event, *events.EventCursor, error)) []events.Event {
	t.Helper()
	var all []events.Event
	var token *events.EventCursor
	for page := 0; ; page++ {
		if page > 20 {
			t.Fatal("pagination did not terminate")
		}
		evts, next, err := read(token)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		all = append(all, evts...)
		if next == nil {
			return all
		}
		token = next
	}
}

// Both lists of events take a filter by where an event's session began or ended, and then list all that those sessions did:
// the events that the chart counts which they are opened from. Here one person comes four times, once before midnight.
func TestEventLists_BySessionsPages(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	midnight := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)
	for name, visit := range map[string]struct {
		start time.Duration // from midnight
		pages []string      // those that begin with "shop" are on a site of their own
	}{
		"1st": {-10 * time.Minute, []string{"/ad", "/pricing", "/bye"}},
		"2nd": {10 * time.Hour, []string{"/home", "/ad"}},
		"3rd": {12 * time.Hour, []string{"/ad", "/bye"}},
		"4th": {14 * time.Hour, []string{"/ad", "/home"}},
		"5th": {58 * time.Hour, []string{"/home", "shop/ad", "shop/paid"}},
		"6th": {60 * time.Hour, []string{"/ad", "shop/home"}},
	} {
		session := uuid.NewString()
		insert := func(kind, page string, after time.Duration) {
			site, path, _ := strings.Cut(page, "/")
			testutil.InsertEvents(ctx, t, ch.Conn, testutil.Event{
				EventID: uuid.NewString(), ProjectID: "proj-1", DistinctID: "user-1", Kind: kind, SessionID: session,
				Auto:      map[string]string{"$hostname": cmp.Or(site, "www") + ".example.com", "$pathname": "/" + path},
				Custom:    map[string]string{"what": name + " " + kind + " " + page},
				OccurTime: midnight.Add(visit.start + after),
			})
		}
		for i, page := range visit.pages {
			insert("page_view", page, time.Duration(i)*10*time.Minute)
		}
		insert("purchase", "/checkout", 25*time.Minute)
	}

	by := func(source commonv1.PropertySource, op commonv1.FilterOperator, path string) *commonv1.PropertyFilter {
		return commonv1.PropertyFilter_builder{
			Property: proto.String("$pathname"), Operator: op.Enum(), Value: proto.String(path), Source: source.Enum(),
		}.Build()
	}
	const (
		auto  = commonv1.PropertySource_PROPERTY_SOURCE_AUTO
		entry = commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY
		exit  = commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT
		is    = commonv1.FilterOperator_FILTER_OPERATOR_EQUALS
		isNot = commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS
	)
	purchases := []*commonv1.EventFilter{commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build()}
	inShop := commonv1.PropertyFilter_builder{Property: proto.String("$hostname"), Operator: is.Enum(), Value: proto.String("shop.example.com")}.Build()
	day := commonv1.TimeRange_builder{From: timestamppb.New(midnight), To: timestamppb.New(midnight.AddDate(0, 0, 1))}.Build()
	twoDaysOn := commonv1.TimeRange_builder{From: timestamppb.New(midnight.AddDate(0, 0, 2)), To: timestamppb.New(midnight.AddDate(0, 0, 3))}.Build()
	reader := events.NewReader(ch.Conn)
	type question struct {
		dates   *commonv1.TimeRange
		kinds   []*commonv1.EventFilter
		filters []*commonv1.PropertyFilter
	}
	for list, read := range map[string]func(question, *events.EventCursor) ([]events.Event, *events.EventCursor, error){
		"explorer": func(q question, token *events.EventCursor) ([]events.Event, *events.EventCursor, error) {
			return reader.GetEventExplorer(ctx, events.EventExplorerParams{
				ProjectID: "proj-1", TimeRange: q.dates, EventFilters: q.kinds, PropertyFilters: q.filters, PageSize: 2, PageToken: token,
			})
		},
		"feed": func(q question, token *events.EventCursor) ([]events.Event, *events.EventCursor, error) {
			return reader.GetActivityFeed(ctx, events.ActivityFeedParams{
				ProjectID: "proj-1", DistinctID: "user-1", TimeRange: q.dates, EventFilters: q.kinds, PropertyFilters: q.filters, PageSize: 2, PageToken: token,
			})
		},
	} {
		for _, tc := range []struct {
			name string
			question
			want []string
		}{
			{"all that sessions from a page did", question{day, nil, []*commonv1.PropertyFilter{by(entry, is, "/ad")}}, []string{
				"4th purchase /checkout", "4th page_view /home", "4th page_view /ad",
				"3rd purchase /checkout", "3rd page_view /bye", "3rd page_view /ad",
				"1st purchase /checkout", "1st page_view /bye", "1st page_view /pricing",
			}},
			{"what sessions bought that ended on a page", question{day, purchases, []*commonv1.PropertyFilter{by(exit, is, "/bye")}}, []string{
				"3rd purchase /checkout", "1st purchase /checkout",
			}},
			{"a page that sessions from elsewhere saw", question{day, nil, []*commonv1.PropertyFilter{by(auto, is, "/ad"), by(entry, isNot, "/ad")}}, []string{
				"2nd page_view /ad",
			}},
			{"what sessions did on a site, by their first page there", question{twoDaysOn, nil, []*commonv1.PropertyFilter{inShop, by(entry, is, "/ad")}}, []string{
				"5th page_view shop/paid", "5th page_view shop/ad",
			}},
		} {
			t.Run(list+"/"+tc.name, func(t *testing.T) {
				var got []string
				for _, e := range pageThrough(t, func(token *events.EventCursor) ([]events.Event, *events.EventCursor, error) {
					return read(tc.question, token)
				}) {
					got = append(got, fmt.Sprint(e.CustomProperties["what"]))
				}
				if !slices.Equal(got, tc.want) {
					t.Errorf("listed %q\nwant   %q", got, tc.want)
				}
			})
		}
		// A session can only be looked up in some dates, which the contract asks for too.
		t.Run(list+"/without dates", func(t *testing.T) {
			if _, _, err := read(question{filters: []*commonv1.PropertyFilter{by(entry, is, "/ad")}}, nil); !errors.Is(err, events.ErrInvalidFilter) {
				t.Errorf("got %v, want ErrInvalidFilter", err)
			}
		})
	}
}

// Events share a second, two of them a millisecond, across page boundaries.
// Paging one event at a time returns the events of one page holding them all,
// in the same order. A time.Time bound to a ? placeholder is formatted to
// whole seconds, so a seek from it skipped the rest of the cursor's second.
func TestEventPaging_WithinOneSecond(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID, distinctID = "proj-seek", "user-1"

	second := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	offsets := []time.Duration{-time.Second, 100 * time.Millisecond, 300 * time.Millisecond, 300 * time.Millisecond, 700 * time.Millisecond, time.Second}
	seed := make([]testutil.Event, len(offsets))
	for i, off := range offsets {
		seed[i] = testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID, Kind: "page_view",
			SessionID: uuid.NewString(), OccurTime: second.Add(off),
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, seed...)
	reader := events.NewReader(ch.Conn)

	checkPaging := func(t *testing.T, ascending bool, read func(pageSize int32, token *events.EventCursor) ([]events.Event, *events.EventCursor, error)) {
		t.Helper()
		want, next, err := read(0, nil)
		if err != nil {
			t.Fatalf("one page: %v", err)
		}
		if next != nil || len(want) != len(seed) {
			t.Fatalf("one page returned %d events and cursor %v, want all %d and none", len(want), next, len(seed))
		}
		for i := 1; i < len(want); i++ {
			prev, cur := want[i-1].OccurTime, want[i].OccurTime
			if (ascending && cur.Before(prev)) || (!ascending && cur.After(prev)) {
				t.Fatalf("event %d at %v follows one at %v, want ascending %v", i, cur, prev, ascending)
			}
		}
		got := pageThrough(t, func(token *events.EventCursor) ([]events.Event, *events.EventCursor, error) {
			return read(1, token)
		})
		if !slices.Equal(eventIDs(got), eventIDs(want)) {
			t.Fatalf("paged %q, want %q", eventIDs(got), eventIDs(want))
		}
	}

	for _, ascending := range []bool{false, true} {
		t.Run(fmt.Sprintf("explorer ascending %v", ascending), func(t *testing.T) {
			checkPaging(t, ascending, func(pageSize int32, token *events.EventCursor) ([]events.Event, *events.EventCursor, error) {
				return reader.GetEventExplorer(ctx, events.EventExplorerParams{
					ProjectID: projectID, PageSize: pageSize, PageToken: token,
					Order: events.ExplorerOrder{Ascending: ascending},
				})
			})
		})
	}
	t.Run("feed", func(t *testing.T) {
		checkPaging(t, false, func(pageSize int32, token *events.EventCursor) ([]events.Event, *events.EventCursor, error) {
			return reader.GetActivityFeed(ctx, events.ActivityFeedParams{ProjectID: projectID, DistinctID: distinctID, PageSize: pageSize, PageToken: token})
		})
	})
}

// toStartOfMinute wraps outside 1970 to 2106-02-07, which would put an event
// from a clock reset to 1970 in IST first in the time order and end paging
// after it. A read with no time range leaves such events out, as a range does.
func TestGetEventExplorer_AllTimeKeepsToTheMinuteKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	reader := events.NewReader(ch.Conn)

	const projectID = "proj-minute-key"
	recent := time.Now().UTC().Truncate(time.Second)
	times := []time.Time{
		time.Date(1969, 12, 31, 18, 30, 0, 0, time.UTC),
		recent.Add(-2 * time.Hour),
		recent.Add(-time.Hour),
		time.Date(2150, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	rows := make([]testutil.Event, len(times))
	for i, at := range times {
		rows[i] = testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "user-1", Kind: "page_view",
			SessionID: uuid.NewString(), OccurTime: at,
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, rows...)
	oldestFirst := []string{rows[1].EventID, rows[2].EventID}
	newestFirst := []string{rows[2].EventID, rows[1].EventID}

	for _, ascending := range []bool{false, true} {
		t.Run(fmt.Sprintf("time ascending %v", ascending), func(t *testing.T) {
			got := pageThrough(t, func(token *events.EventCursor) ([]events.Event, *events.EventCursor, error) {
				return reader.GetEventExplorer(ctx, events.EventExplorerParams{
					ProjectID: projectID, PageSize: 1, PageToken: token,
					Order: events.ExplorerOrder{Ascending: ascending},
				})
			})
			want := newestFirst
			if ascending {
				want = oldestFirst
			}
			if !slices.Equal(eventIDs(got), want) {
				t.Fatalf("paged %q, want %q", eventIDs(got), want)
			}
		})
	}
	t.Run("kind", func(t *testing.T) {
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: projectID, Order: events.ExplorerOrder{Sort: events.ExplorerSortKind},
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		if got := eventIDs(evts); !slices.Equal(got, newestFirst) {
			t.Fatalf("got %q, want %q", got, newestFirst)
		}
	})
}

// A newest-first token encodes exactly as it did before the explorer took a
// direction, so a token in flight across a deploy keeps paging.
func TestEventCursor_NewestFirstTokenKeepsItsFormat(t *testing.T) {
	c := &events.EventCursor{OccurTime: time.Date(2026, 3, 26, 12, 0, 0, 700_000_000, time.UTC), EventID: "evt-123"}
	token, err := c.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("decode base64: %v", err)
	}
	if want := `{"t":"2026-03-26T12:00:00.7Z","e":"evt-123"}`; string(raw) != want {
		t.Fatalf("token holds %s, want %s", raw, want)
	}
}

// A token minted before the explorer took a direction has no "a" field. Read
// after the deploy, it decodes as newest first and keeps paging, in the
// explorer and the feed.
func TestEventPaging_LegacyTokenPagesNewestFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	reader := events.NewReader(ch.Conn)

	const projectID = "proj-legacy-token"
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	rows := make([]testutil.Event, 3)
	for i := range rows {
		rows[i] = testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "user-1", Kind: "page_view",
			SessionID: uuid.NewString(), OccurTime: base.Add(time.Duration(i) * 100 * time.Millisecond),
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, rows...)

	// The token the old server issued after the newest event, byte for byte.
	newest := rows[2]
	legacy := base64.RawURLEncoding.EncodeToString(
		fmt.Appendf(nil, `{"t":%q,"e":%q}`, newest.OccurTime.Format(time.RFC3339Nano), newest.EventID))
	cursor, err := events.DecodeEventCursor(legacy)
	if err != nil {
		t.Fatalf("decode a legacy token: %v", err)
	}
	if cursor.Ascending {
		t.Fatal("a token without a direction decoded as oldest first")
	}

	want := []string{rows[1].EventID, rows[0].EventID}
	explored, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{ProjectID: projectID, PageToken: cursor})
	if err != nil {
		t.Fatalf("GetEventExplorer: %v", err)
	}
	if got := eventIDs(explored); !slices.Equal(got, want) {
		t.Errorf("explorer paged %q from a legacy token, want %q", got, want)
	}
	fed, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{ProjectID: projectID, DistinctID: "user-1", PageToken: cursor})
	if err != nil {
		t.Fatalf("GetActivityFeed: %v", err)
	}
	if got := eventIDs(fed); !slices.Equal(got, want) {
		t.Errorf("feed paged %q from a legacy token, want %q", got, want)
	}
}

func TestEventCursor_AscendingRoundTrip(t *testing.T) {
	c := &events.EventCursor{OccurTime: time.Date(2026, 3, 26, 12, 0, 0, 0, time.UTC), EventID: "evt-123", Ascending: true}
	token, err := c.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	decoded, err := events.DecodeEventCursor(token)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !decoded.Ascending {
		t.Fatal("decoded cursor lost its direction")
	}
}

// A token holds the direction it was issued under, since the seek is built
// from it. Replayed under the other one it is refused before any query runs,
// so the reader needs no connection here.
func TestEventPaging_TokenBoundToDirection(t *testing.T) {
	ctx := context.Background()
	reader := events.NewReader(nil)
	at := time.Date(2026, 3, 26, 12, 0, 0, 0, time.UTC)
	newestFirst := &events.EventCursor{OccurTime: at, EventID: "evt-1"}
	oldestFirst := &events.EventCursor{OccurTime: at, EventID: "evt-1", Ascending: true}

	for _, tc := range []struct {
		name  string
		order events.ExplorerOrder
		token *events.EventCursor
	}{
		{"newest-first token, oldest first", events.ExplorerOrder{Ascending: true}, newestFirst},
		{"oldest-first token, newest first", events.ExplorerOrder{}, oldestFirst},
	} {
		t.Run("explorer "+tc.name, func(t *testing.T) {
			_, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{ProjectID: "p", Order: tc.order, PageToken: tc.token})
			if !errors.Is(err, events.ErrPageTokenSortMismatch) {
				t.Fatalf("got %v, want ErrPageTokenSortMismatch", err)
			}
		})
	}
	t.Run("feed oldest-first token", func(t *testing.T) {
		_, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{ProjectID: "p", DistinctID: "u", PageToken: oldestFirst})
		if !errors.Is(err, events.ErrPageTokenSortMismatch) {
			t.Fatalf("got %v, want ErrPageTokenSortMismatch", err)
		}
	})
	for _, sort := range []events.ExplorerSort{events.ExplorerSortKind, events.ExplorerSortProperty} {
		t.Run("explorer token under the "+string(sort)+" order", func(t *testing.T) {
			order := events.ExplorerOrder{Sort: sort}
			if sort == events.ExplorerSortProperty {
				order.Property = "$country"
			}
			_, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{ProjectID: "p", Order: order, PageToken: newestFirst})
			if !errors.Is(err, events.ErrPageTokenSortMismatch) {
				t.Fatalf("got %v, want ErrPageTokenSortMismatch", err)
			}
		})
	}
}

// An order the explorer cannot serve is refused before any query runs.
func TestGetEventExplorer_InvalidOrder(t *testing.T) {
	reader := events.NewReader(nil)
	for _, tc := range []struct {
		name  string
		order events.ExplorerOrder
	}{
		{"time takes no property", events.ExplorerOrder{Property: "$country"}},
		{"kind takes no property", events.ExplorerOrder{Sort: events.ExplorerSortKind, Property: "$country"}},
		{"property needs one", events.ExplorerOrder{Sort: events.ExplorerSortProperty}},
		{"a property kept in the map", events.ExplorerOrder{Sort: events.ExplorerSortProperty, Property: "$timezone"}},
		{"a custom property", events.ExplorerOrder{Sort: events.ExplorerSortProperty, Property: "plan"}},
		{"an unknown sort", events.ExplorerOrder{Sort: "bogus"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := reader.GetEventExplorer(context.Background(), events.EventExplorerParams{ProjectID: "p", Order: tc.order})
			if !errors.Is(err, events.ErrInvalidExplorerOrder) {
				t.Fatalf("got %v, want ErrInvalidExplorerOrder", err)
			}
		})
	}
}

// sortCase is one event of a sorted-order test: the value it holds and the
// minutes before the base time it occurred.
type sortCase struct {
	label string
	value string
	ago   int
}

// TestGetEventExplorer_SortedOrders pins every order but time: one page, no
// cursor, the event name or property value in the order's direction, and the
// newest event first among equal values.
func TestGetEventExplorer_SortedOrders(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	reader := events.NewReader(ch.Conn)
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	// seed inserts one event per case, keyed in the returned map by its label.
	seed := func(t *testing.T, projectID string, cases []sortCase, event func(c sortCase) testutil.Event) map[string]string {
		t.Helper()
		ids := make(map[string]string, len(cases))
		rows := make([]testutil.Event, len(cases))
		for i, c := range cases {
			e := event(c)
			e.EventID, e.ProjectID, e.DistinctID, e.SessionID = uuid.NewString(), projectID, "user-1", uuid.NewString()
			e.OccurTime = base.Add(-time.Duration(c.ago) * time.Minute)
			rows[i] = e
			ids[e.EventID] = c.label
		}
		testutil.InsertEvents(ctx, t, ch.Conn, rows...)
		return ids
	}
	// labels reads one sorted page and returns its events' labels in order.
	labels := func(t *testing.T, projectID string, ids map[string]string, order events.ExplorerOrder) []string {
		t.Helper()
		evts, next, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{ProjectID: projectID, Order: order})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		if next != nil {
			t.Fatalf("a %q order returned a cursor", order.Sort)
		}
		out := make([]string, len(evts))
		for i, e := range evts {
			out[i] = ids[e.EventID]
		}
		return out
	}
	check := func(t *testing.T, projectID string, ids map[string]string, order events.ExplorerOrder, want []string) {
		t.Helper()
		if got := labels(t, projectID, ids, order); !slices.Equal(got, want) {
			t.Fatalf("ascending %v: got %q, want %q", order.Ascending, got, want)
		}
	}

	t.Run("kind", func(t *testing.T) {
		ids := seed(t, "proj-sort-kind", []sortCase{
			{"B", "B", 1}, {"A", "A", 2}, {"a new", "a", 3}, {"c", "c", 4}, {"a old", "a", 5},
		}, func(c sortCase) testutil.Event { return testutil.Event{Kind: c.value} })
		check(t, "proj-sort-kind", ids, events.ExplorerOrder{Sort: events.ExplorerSortKind, Ascending: true},
			[]string{"A", "a new", "a old", "B", "c"})
		check(t, "proj-sort-kind", ids, events.ExplorerOrder{Sort: events.ExplorerSortKind},
			[]string{"c", "B", "a new", "a old", "A"})
	})

	t.Run("text and numbers", func(t *testing.T) {
		ids := seed(t, "proj-sort-text", []sortCase{
			{"10", "10", 1}, {"9", "9", 2}, {"2.5", "2.5", 3}, {"abc", "abc", 4}, {"ABC", "ABC", 5},
			{"Abd", "Abd", 6}, {"nan", "nan", 7}, {"inf", "inf", 8}, {"none new", "", 9}, {"none old", "", 10},
		}, func(c sortCase) testutil.Event {
			return testutil.Event{Kind: "page_view", Auto: map[string]string{"$pathname": c.value}}
		})
		order := events.ExplorerOrder{Sort: events.ExplorerSortProperty, Property: "$pathname", Ascending: true}
		check(t, "proj-sort-text", ids, order,
			[]string{"2.5", "9", "10", "ABC", "abc", "Abd", "inf", "nan", "none new", "none old"})
		order.Ascending = false
		check(t, "proj-sort-text", ids, order,
			[]string{"nan", "inf", "Abd", "abc", "ABC", "10", "9", "2.5", "none new", "none old"})
	})

	t.Run("flags", func(t *testing.T) {
		ids := seed(t, "proj-sort-flags", []sortCase{
			{"true new", "true", 1}, {"false", "false", 2}, {"true old", "true", 3}, {"unset", "", 4},
		}, func(c sortCase) testutil.Event {
			auto := map[string]string{}
			if c.value != "" {
				auto["$mobile"], auto["$verified_bot"] = c.value, c.value
			}
			return testutil.Event{Kind: "page_view", Auto: auto}
		})
		// $mobile is a Bool column, so an unset flag reads false.
		mobile := events.ExplorerOrder{Sort: events.ExplorerSortProperty, Property: "$mobile", Ascending: true}
		check(t, "proj-sort-flags", ids, mobile, []string{"false", "unset", "true new", "true old"})
		mobile.Ascending = false
		check(t, "proj-sort-flags", ids, mobile, []string{"true new", "true old", "false", "unset"})
		// $verified_bot is Nullable, so an unset flag has no value.
		verified := events.ExplorerOrder{Sort: events.ExplorerSortProperty, Property: "$verified_bot", Ascending: true}
		check(t, "proj-sort-flags", ids, verified, []string{"false", "true new", "true old", "unset"})
		verified.Ascending = false
		check(t, "proj-sort-flags", ids, verified, []string{"true new", "true old", "false", "unset"})
	})

	t.Run("bot score", func(t *testing.T) {
		const projectID = "proj-sort-score"
		ids := map[string]string{}
		for _, c := range []struct {
			label string
			score *uint8
			ago   int
		}{{"5", new(uint8(5)), 1}, {"40", new(uint8(40)), 2}, {"unset", nil, 3}} {
			id := uuid.NewString()
			ids[id] = c.label
			// Ingestion sets a score as an integer, which the string-valued
			// helper cannot carry to the column.
			if err := ch.Conn.Exec(ctx,
				`INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, bot_score) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				id, projectID, "user-1", "page_view", uuid.NewString(), base.Add(-time.Duration(c.ago)*time.Minute), c.score,
			); err != nil {
				t.Fatalf("insert: %v", err)
			}
		}
		order := events.ExplorerOrder{Sort: events.ExplorerSortProperty, Property: "$bot_score", Ascending: true}
		check(t, projectID, ids, order, []string{"5", "40", "unset"})
		order.Ascending = false
		check(t, projectID, ids, order, []string{"40", "5", "unset"})
	})

	t.Run("no event has a value", func(t *testing.T) {
		ids := seed(t, "proj-sort-none", []sortCase{{"new", "", 1}, {"mid", "", 2}, {"old", "", 3}},
			func(sortCase) testutil.Event { return testutil.Event{Kind: "page_view"} })
		for _, asc := range []bool{true, false} {
			check(t, "proj-sort-none", ids, events.ExplorerOrder{Sort: events.ExplorerSortProperty, Property: "$utmTerm", Ascending: asc},
				[]string{"new", "mid", "old"})
			// Bots are excluded by default, so every $bot reads false.
			check(t, "proj-sort-none", ids, events.ExplorerOrder{Sort: events.ExplorerSortProperty, Property: "$bot", Ascending: asc},
				[]string{"new", "mid", "old"})
		}
	})

	// A redelivered event has a row per delivery until a merge folds them, and
	// they sort together. It is listed once, and with fewer copies than the
	// slack the page still holds page_size events.
	t.Run("a duplicated row is listed once", func(t *testing.T) {
		const projectID = "proj-sort-dup"
		if err := ch.Conn.Exec(ctx, "SYSTEM STOP MERGES events"); err != nil {
			t.Fatalf("stop merges: %v", err)
		}
		t.Cleanup(func() { _ = ch.Conn.Exec(context.Background(), "SYSTEM START MERGES events") })
		ids := seed(t, projectID, []sortCase{{"a", "a", 1}, {"b", "b", 2}, {"c", "c", 3}},
			func(c sortCase) testutil.Event { return testutil.Event{Kind: c.value} })
		var dup string
		for id, label := range ids {
			if label == "a" {
				dup = id
			}
		}
		testutil.InsertEvent(ctx, t, ch.Conn, dup, projectID, "user-1", "a", uuid.NewString(), nil, nil, base.Add(-time.Minute))
		var rows uint64
		if err := ch.Conn.QueryRow(ctx, "SELECT count() FROM events WHERE event_id = ?", dup).Scan(&rows); err != nil || rows != 2 {
			t.Fatalf("duplicate rows = %d (%v), want 2", rows, err)
		}
		evts, next, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: projectID, PageSize: 3, Order: events.ExplorerOrder{Sort: events.ExplorerSortKind, Ascending: true},
		})
		if err != nil || next != nil {
			t.Fatalf("GetEventExplorer: %v, cursor %v", err, next)
		}
		got := make([]string, len(evts))
		for i, e := range evts {
			got[i] = ids[e.EventID]
		}
		if want := []string{"a", "b", "c"}; !slices.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

// TestGetActivityHeatmapDaysAreUTCOnNonUTCServer reads the heatmap on a server in
// Asia/Kolkata, where a zone-less toDate would put an event at 20:00 UTC on the
// next day. The heatmap's days are UTC dates (HeatmapDay.Date).
func TestGetActivityHeatmapDaysAreUTCOnNonUTCServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouseIST(t)
	ctx := t.Context()

	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)
	evening := day.Add(20 * time.Hour) // 01:30 the next day in IST
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-1", "page_view", uuid.NewString(),
		map[string]string{}, map[string]string{}, evening)

	days, err := events.NewReader(ch.Conn).GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
		ProjectID:  "proj-1",
		DistinctID: "user-1",
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(day.AddDate(0, 0, -1)),
			To:   timestamppb.New(day.AddDate(0, 0, 3)),
		}.Build(),
	})
	if err != nil {
		t.Fatalf("GetActivityHeatmap: %v", err)
	}
	want := day.Format(time.DateOnly)
	if len(days) != 1 || days[0].Date != want || days[0].Count != 1 {
		t.Errorf("days = %+v, want one day %s with 1 event", days, want)
	}
}

func TestGetActivityHeatmap(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	now := time.Now().Truncate(24 * time.Hour) // Start of today (UTC)

	// Seed events across multiple days for user-1 in proj-1.
	// Day 0 (today): 3 events, Day -1: 2 events, Day -3: 1 event.
	seedEvents := []struct {
		kind  string
		day   time.Time
		count int
	}{
		{"page_view", now, 3},
		{"page_view", now.AddDate(0, 0, -1), 2},
		{"signup", now.AddDate(0, 0, -3), 1},
	}
	for _, se := range seedEvents {
		for i := range se.count {
			testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-1", se.kind, uuid.NewString(),
				map[string]string{},
				map[string]string{},
				se.day.Add(time.Duration(i)*time.Hour),
			)
		}
	}

	// Seed alias: anon-1 to user-1.
	err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		"anon-1", "user-1", "ext-1", "proj-1",
	)
	if err != nil {
		t.Fatalf("seed alias: %v", err)
	}

	// Seed event under alias on day -1.
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "anon-1", "anon_action", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now.AddDate(0, 0, -1).Add(30*time.Minute),
	)

	// Seed event in different project (should not appear in proj-1 queries).
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-2", "user-1", "other_project", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now,
	)

	reader := events.NewReader(ch.Conn)

	fullRange := commonv1.TimeRange_builder{
		From: timestamppb.New(now.AddDate(0, 0, -7)),
		To:   timestamppb.New(now.AddDate(0, 0, 1)),
	}.Build()

	t.Run("aggregates per-day counts", func(t *testing.T) {
		days, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			TimeRange:  fullRange,
		})
		if err != nil {
			t.Fatalf("GetActivityHeatmap: %v", err)
		}
		// Day -3: 1, Day -1: 3 (2 user-1 + 1 anon-1), Day 0: 3
		if len(days) != 3 {
			t.Fatalf("expected 3 days, got %d: %+v", len(days), days)
		}
		if days[0].Count != 1 {
			t.Errorf("day -3: got count %d, want 1", days[0].Count)
		}
		if days[1].Count != 3 {
			t.Errorf("day -1: got count %d, want 3 (2 direct + 1 alias)", days[1].Count)
		}
		if days[2].Count != 3 {
			t.Errorf("day 0: got count %d, want 3", days[2].Count)
		}
	})

	t.Run("includes alias events", func(t *testing.T) {
		days, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			TimeRange: commonv1.TimeRange_builder{
				From: timestamppb.New(now.AddDate(0, 0, -2)),
				To:   timestamppb.New(now),
			}.Build(),
		})
		if err != nil {
			t.Fatalf("GetActivityHeatmap: %v", err)
		}
		// Day -1: 2 user-1 + 1 anon-1 = 3
		if len(days) != 1 {
			t.Fatalf("expected 1 day, got %d: %+v", len(days), days)
		}
		if days[0].Count != 3 {
			t.Errorf("expected count 3 (including alias), got %d", days[0].Count)
		}
	})

	t.Run("time range boundary is half-open", func(t *testing.T) {
		// [from, to): from inclusive, to exclusive
		days, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			TimeRange: commonv1.TimeRange_builder{
				From: timestamppb.New(now),
				To:   timestamppb.New(now.AddDate(0, 0, 1)),
			}.Build(),
		})
		if err != nil {
			t.Fatalf("GetActivityHeatmap: %v", err)
		}
		if len(days) != 1 {
			t.Fatalf("expected 1 day, got %d: %+v", len(days), days)
		}
		if days[0].Count != 3 {
			t.Errorf("expected 3 events on boundary day, got %d", days[0].Count)
		}
	})

	t.Run("project isolation", func(t *testing.T) {
		days, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
			ProjectID:  "proj-2",
			DistinctID: "user-1",
			TimeRange:  fullRange,
		})
		if err != nil {
			t.Fatalf("GetActivityHeatmap: %v", err)
		}
		if len(days) != 1 {
			t.Fatalf("expected 1 day for proj-2, got %d", len(days))
		}
		if days[0].Count != 1 {
			t.Errorf("expected 1 event for proj-2, got %d", days[0].Count)
		}
	})

	t.Run("empty for nonexistent profile", func(t *testing.T) {
		days, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
			ProjectID:  "proj-1",
			DistinctID: "nonexistent",
			TimeRange:  fullRange,
		})
		if err != nil {
			t.Fatalf("GetActivityHeatmap: %v", err)
		}
		if len(days) != 0 {
			t.Errorf("expected 0 days for nonexistent profile, got %d", len(days))
		}
	})

	t.Run("ordered by day ascending", func(t *testing.T) {
		days, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			TimeRange:  fullRange,
		})
		if err != nil {
			t.Fatalf("GetActivityHeatmap: %v", err)
		}
		for i := 1; i < len(days); i++ {
			if days[i].Date <= days[i-1].Date {
				t.Errorf("not ordered ASC: [%d]=%s <= [%d]=%s", i, days[i].Date, i-1, days[i-1].Date)
			}
		}
	})

	t.Run("multiple events same day bucketed correctly", func(t *testing.T) {
		days, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			TimeRange: commonv1.TimeRange_builder{
				From: timestamppb.New(now),
				To:   timestamppb.New(now.AddDate(0, 0, 1)),
			}.Build(),
		})
		if err != nil {
			t.Fatalf("GetActivityHeatmap: %v", err)
		}
		if len(days) != 1 {
			t.Fatalf("expected 1 day, got %d", len(days))
		}
		if days[0].Count != 3 {
			t.Errorf("expected 3 events bucketed on same day, got %d", days[0].Count)
		}
	})

	t.Run("nil time range returns all events", func(t *testing.T) {
		days, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
			ProjectID:  "proj-1",
			DistinctID: "user-1",
			TimeRange:  nil,
		})
		if err != nil {
			t.Fatalf("GetActivityHeatmap: %v", err)
		}
		// All seeded days should be present: day -3, day -1, day 0 (7 events total across 3 days).
		if len(days) != 3 {
			t.Fatalf("expected 3 days with nil time range, got %d: %+v", len(days), days)
		}
		var total int64
		for _, d := range days {
			total += d.Count
		}
		if total != 7 {
			t.Errorf("expected 7 total events across all days, got %d", total)
		}
	})

	t.Run("alias-only events with no direct events", func(t *testing.T) {
		// Create a profile with no direct events, only alias events.
		err := ch.Conn.Exec(ctx,
			`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
			"anon-alias-only", "alias-only-user", "ext-alias-only", "proj-1",
		)
		if err != nil {
			t.Fatalf("seed alias: %v", err)
		}
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "anon-alias-only", "page_view", uuid.NewString(),
			map[string]string{},
			map[string]string{},
			now,
		)

		days, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
			ProjectID:  "proj-1",
			DistinctID: "alias-only-user",
			TimeRange:  fullRange,
		})
		if err != nil {
			t.Fatalf("GetActivityHeatmap: %v", err)
		}
		if len(days) != 1 {
			t.Fatalf("expected 1 day from alias-only events, got %d: %+v", len(days), days)
		}
		if days[0].Count != 1 {
			t.Errorf("expected 1 event from alias, got %d", days[0].Count)
		}
	})
}

func TestGetProfileStats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	now := time.Now().Truncate(24 * time.Hour)

	// Seed events with auto_properties for user-1 in proj-1.
	// Oldest event (day -5): browser=Firefox.
	// Latest event (day 0): browser=Chrome, which argMax should pick.
	oldProps := map[string]string{
		"$browser":        "Firefox",
		"$browserVersion": "120",
		"$os":             "Linux",
		"$osVersion":      "6",
		"$country":        "Germany",
		"$city":           "Berlin",
	}
	latestProps := map[string]string{
		"$browser":        "Chrome",
		"$browserVersion": "124",
		"$os":             "Mac OS X",
		"$osVersion":      "14",
		"$device":         "MacBook",
		"$country":        "United States",
		"$city":           "San Francisco",
	}

	// Day -5: 1 event with old props.
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-1", "signup", uuid.NewString(),
		oldProps,
		map[string]string{},
		now.AddDate(0, 0, -5),
	)

	// Day 0: 2 events with latest props.
	for i := range 2 {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-1", "page_view", uuid.NewString(),
			latestProps,
			map[string]string{},
			now.Add(time.Duration(i)*time.Hour),
		)
	}

	// Seed alias: anon-1 to user-1.
	err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		"anon-1", "user-1", "ext-1", "proj-1",
	)
	if err != nil {
		t.Fatalf("seed alias: %v", err)
	}

	// Day -2: 1 event under alias.
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "anon-1", "anon_action", uuid.NewString(),
		map[string]string{"$browser": "Safari"},
		map[string]string{},
		now.AddDate(0, 0, -2),
	)

	// Seed event in different project (should not appear).
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-2", "user-1", "other_project", uuid.NewString(),
		map[string]string{},
		map[string]string{},
		now,
	)

	reader := events.NewReader(ch.Conn)

	t.Run("returns stats with auto_properties from latest event", func(t *testing.T) {
		stats, heatmap, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{ProjectID: "proj-1", DistinctID: "user-1"})
		if err != nil {
			t.Fatalf("GetProfileStats: %v", err)
		}
		if stats == nil {
			t.Fatal("expected non-nil stats")
		}

		// 3 direct + 1 alias = 4 total events.
		if stats.TotalEvents != 4 {
			t.Errorf("TotalEvents: got %d, want 4", stats.TotalEvents)
		}

		// FirstSeen should be day -5.
		wantFirst := now.AddDate(0, 0, -5)
		if !stats.FirstSeen.Truncate(24 * time.Hour).Equal(wantFirst) {
			t.Errorf("FirstSeen: got %v, want %v", stats.FirstSeen, wantFirst)
		}

		// LastSeen should be day 0.
		if !stats.LastSeen.Truncate(24 * time.Hour).Equal(now) {
			t.Errorf("LastSeen: got %v, want %v", stats.LastSeen, now)
		}

		// Auto-properties should come from the latest event (Chrome, not Firefox).
		if stats.Browser != "Chrome" {
			t.Errorf("Browser: got %q, want %q", stats.Browser, "Chrome")
		}
		if stats.BrowserVersion != "124" {
			t.Errorf("BrowserVersion: got %q, want %q", stats.BrowserVersion, "124")
		}
		if stats.OSVersion != "14" {
			t.Errorf("OSVersion: got %q, want %q", stats.OSVersion, "14")
		}
		if stats.OS != "Mac OS X" {
			t.Errorf("OS: got %q, want %q", stats.OS, "Mac OS X")
		}
		if stats.Country != "United States" {
			t.Errorf("Country: got %q, want %q", stats.Country, "United States")
		}

		// Heatmap should contain days within the last 60 days.
		if len(heatmap) == 0 {
			t.Fatal("expected non-empty heatmap")
		}
	})

	t.Run("includes alias events in aggregation", func(t *testing.T) {
		stats, _, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{ProjectID: "proj-1", DistinctID: "user-1"})
		if err != nil {
			t.Fatalf("GetProfileStats: %v", err)
		}
		if stats == nil {
			t.Fatal("expected non-nil stats")
		}
		// 3 direct (user-1) + 1 alias (anon-1) = 4.
		if stats.TotalEvents != 4 {
			t.Errorf("TotalEvents: got %d, want 4 (including alias)", stats.TotalEvents)
		}
	})

	t.Run("returns nil when no events exist", func(t *testing.T) {
		stats, heatmap, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{ProjectID: "proj-1", DistinctID: "nonexistent"})
		if err != nil {
			t.Fatalf("GetProfileStats: %v", err)
		}
		if stats != nil {
			t.Errorf("expected nil stats, got %+v", stats)
		}
		if heatmap != nil {
			t.Errorf("expected nil heatmap, got %+v", heatmap)
		}
	})

	t.Run("project isolation", func(t *testing.T) {
		stats, _, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{ProjectID: "proj-2", DistinctID: "user-1"})
		if err != nil {
			t.Fatalf("GetProfileStats: %v", err)
		}
		if stats == nil {
			t.Fatal("expected non-nil stats for proj-2")
		}
		if stats.TotalEvents != 1 {
			t.Errorf("TotalEvents: got %d, want 1 for proj-2", stats.TotalEvents)
		}
	})

	t.Run("heatmap covers last 60 days only", func(t *testing.T) {
		// Seed an event older than 60 days, which should appear in stats but not heatmap.
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-1", "old_event", uuid.NewString(),
			map[string]string{},
			map[string]string{},
			now.AddDate(0, 0, -90),
		)

		stats, heatmap, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{ProjectID: "proj-1", DistinctID: "user-1"})
		if err != nil {
			t.Fatalf("GetProfileStats: %v", err)
		}
		if stats == nil {
			t.Fatal("expected non-nil stats")
		}

		// Stats should include the old event (5 total now).
		if stats.TotalEvents != 5 {
			t.Errorf("TotalEvents: got %d, want 5 (including 90-day-old event)", stats.TotalEvents)
		}

		// Heatmap should NOT include the 90-day-old event.
		for _, d := range heatmap {
			dayTime, _ := time.Parse("2006-01-02", d.Date)
			if dayTime.Before(now.AddDate(0, 0, -60)) {
				t.Errorf("heatmap contains day %s which is older than 60 days", d.Date)
			}
		}
	})

	t.Run("a client comes from one event, whole", func(t *testing.T) {
		// Seed a newer event with only $os and $device: no $browser, $country, etc.
		sparseProps := map[string]string{
			"$os":     "Android",
			"$device": "Pixel 8",
		}
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-1", "sparse_event", uuid.NewString(),
			sparseProps,
			map[string]string{},
			now.Add(10*time.Hour), // latest event
		)

		stats, _, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{ProjectID: "proj-1", DistinctID: "user-1"})
		if err != nil {
			t.Fatalf("GetProfileStats: %v", err)
		}
		if stats == nil {
			t.Fatal("expected non-nil stats")
		}

		// Present keys should have values from the sparse event.
		if stats.OS != "Android" {
			t.Errorf("OS: got %q, want %q", stats.OS, "Android")
		}
		if stats.Device != "Pixel 8" {
			t.Errorf("Device: got %q, want %q", stats.Device, "Pixel 8")
		}

		// The browser belongs to another device, so it goes. The event says
		// nothing about a place, so the last known one stays.
		if stats.Browser != "" {
			t.Errorf("Browser: got %q, want empty string", stats.Browser)
		}
		if stats.Country != "United States" || stats.City != "San Francisco" {
			t.Errorf("place: got %q, %q, want United States, San Francisco", stats.Country, stats.City)
		}
	})

	t.Run("an event from a server changes neither place nor client", func(t *testing.T) {
		at := now.Add(12 * time.Hour)
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-1", "app_open", uuid.NewString(),
			map[string]string{"$os": "iOS", "$device": "iPhone", "$country": "France", "$city": "Lyon"}, map[string]string{}, at.Add(-time.Hour))
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-1", "subscription_renewed", uuid.NewString(),
			map[string]string{}, map[string]string{}, at)

		stats, _, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{ProjectID: "proj-1", DistinctID: "user-1"})
		if err != nil {
			t.Fatalf("GetProfileStats: %v", err)
		}
		if stats == nil {
			t.Fatal("expected non-nil stats")
		}
		// A renewal doesn't say that they were there either.
		if want := at.Add(-time.Hour); !stats.LastSeen.Equal(want) {
			t.Errorf("LastSeen: got %v, want %v", stats.LastSeen, want)
		}
		if stats.OS != "iOS" || stats.Device != "iPhone" || stats.Browser != "" {
			t.Errorf("client: got %q, %q, %q, want iOS, iPhone and no browser", stats.OS, stats.Device, stats.Browser)
		}
		if stats.Country != "France" || stats.City != "Lyon" {
			t.Errorf("place: got %q, %q, want France, Lyon", stats.Country, stats.City)
		}
	})
}

func TestGetActivityHeatmap_EmptyInputsReturnError(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	reader := events.NewReader(ch.Conn)
	ctx := context.Background()

	tests := []struct {
		name       string
		projectID  string
		distinctID string
	}{
		{name: "empty project_id", projectID: "", distinctID: "user-1"},
		{name: "empty distinct_id", projectID: "proj-1", distinctID: ""},
		{name: "both empty", projectID: "", distinctID: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
				ProjectID:  tc.projectID,
				DistinctID: tc.distinctID,
			})
			if err == nil {
				t.Fatal("expected error for empty input, got nil")
			}
		})
	}
}

func TestGetActivityHeatmap_PartialTimeRangeReturnError(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	reader := events.NewReader(ch.Conn)
	ctx := context.Background()
	now := time.Now().UTC()

	tests := []struct {
		name string
		tr   *commonv1.TimeRange
	}{
		{
			name: "zero From",
			tr:   commonv1.TimeRange_builder{To: timestamppb.New(now)}.Build(),
		},
		{
			name: "zero To",
			tr:   commonv1.TimeRange_builder{From: timestamppb.New(now)}.Build(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
				ProjectID:  "proj-1",
				DistinctID: "user-1",
				TimeRange:  tc.tr,
			})
			if err == nil {
				t.Fatal("expected error for partial time range, got nil")
			}
		})
	}
}

func TestGetProfileStats_EmptyInputsReturnError(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	reader := events.NewReader(ch.Conn)
	ctx := context.Background()

	tests := []struct {
		name       string
		projectID  string
		distinctID string
	}{
		{name: "empty project_id", projectID: "", distinctID: "user-1"},
		{name: "empty distinct_id", projectID: "proj-1", distinctID: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{ProjectID: tc.projectID, DistinctID: tc.distinctID})
			if err == nil {
				t.Fatal("expected error for empty input, got nil")
			}
		})
	}
}

func TestGetActivityFeed_EmptyInputsReturnError(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	reader := events.NewReader(ch.Conn)
	ctx := context.Background()

	tests := []struct {
		name       string
		projectID  string
		distinctID string
	}{
		{name: "empty project_id", projectID: "", distinctID: "user-1"},
		{name: "empty distinct_id", projectID: "proj-1", distinctID: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
				ProjectID:  tc.projectID,
				DistinctID: tc.distinctID,
			})
			if err == nil {
				t.Fatal("expected error for empty input, got nil")
			}
		})
	}
}

// TestBotExclusion pins the default across all four activity read paths at once: each filters in
// a different place, so a fix applied to one proves nothing about the others.
func TestBotExclusion(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	human := map[string]string{"$browser": "Chrome"}
	crawler := map[string]string{"$browser": "Chrome", "$bot": "true", "$bot_reason": "user_agent"}

	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-1", "page_view", uuid.NewString(),
		human, map[string]string{}, now.Add(-2*time.Hour))
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-1", "user-1", "page_view", uuid.NewString(),
		crawler, map[string]string{}, now.Add(-time.Hour))

	reader := events.NewReader(ch.Conn)
	timeRange := commonv1.TimeRange_builder{
		From: timestamppb.New(now.AddDate(0, 0, -1)),
		To:   timestamppb.New(now.Add(time.Hour)),
	}.Build()

	t.Run("event explorer", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			includeBots bool
			want        int
		}{
			{"excluded by default", false, 1},
			{"included when asked", true, 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
					ProjectID:   "proj-1",
					TimeRange:   timeRange,
					IncludeBots: tc.includeBots,
				})
				if err != nil {
					t.Fatalf("GetEventExplorer: %v", err)
				}
				if len(evts) != tc.want {
					t.Errorf("events: got %d, want %d", len(evts), tc.want)
				}
			})
		}
	})

	t.Run("activity feed", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			includeBots bool
			want        int
		}{
			{"excluded by default", false, 1},
			{"included when asked", true, 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
					ProjectID:   "proj-1",
					DistinctID:  "user-1",
					TimeRange:   timeRange,
					IncludeBots: tc.includeBots,
				})
				if err != nil {
					t.Fatalf("GetActivityFeed: %v", err)
				}
				if len(evts) != tc.want {
					t.Errorf("events: got %d, want %d", len(evts), tc.want)
				}
			})
		}
	})

	t.Run("activity heatmap", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			includeBots bool
			want        int64
		}{
			{"excluded by default", false, 1},
			{"included when asked", true, 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				days, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{
					ProjectID:   "proj-1",
					DistinctID:  "user-1",
					TimeRange:   timeRange,
					IncludeBots: tc.includeBots,
				})
				if err != nil {
					t.Fatalf("GetActivityHeatmap: %v", err)
				}
				var total int64
				for _, d := range days {
					total += d.Count
				}
				if total != tc.want {
					t.Errorf("heatmap total: got %d, want %d", total, tc.want)
				}
			})
		}
	})

	t.Run("profile stats", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			includeBots bool
			want        int64
		}{
			{"excluded by default", false, 1},
			{"included when asked", true, 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stats, heatmap, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{
					ProjectID:   "proj-1",
					DistinctID:  "user-1",
					IncludeBots: tc.includeBots,
				})
				if err != nil {
					t.Fatalf("GetProfileStats: %v", err)
				}
				if stats == nil {
					t.Fatal("expected non-nil stats")
				}
				if stats.TotalEvents != tc.want {
					t.Errorf("TotalEvents: got %d, want %d", stats.TotalEvents, tc.want)
				}
				// The heatmap runs its own query, so the flag has to reach it too.
				var days int64
				for _, d := range heatmap {
					days += d.Count
				}
				if days != tc.want {
					t.Errorf("heatmap total: got %d, want %d", days, tc.want)
				}
			})
		}
	})

	// The feed's callers read session facts off the first and last row they get back, so half a
	// session is worse than none: it renders a short duration and the wrong entry event, and looks
	// exactly like a real one.
	// All four reads are row-level, so a straddling session keeps its human half rather than
	// vanishing. Session *metrics* drop it whole; an event list is not a session judgement, and
	// the feed must agree with the explorer and the stats on the same profile page.
	// Its own project, so the counts above stay independent of subtest order.
	t.Run("a straddling session keeps its human half", func(t *testing.T) {
		straddle := uuid.NewString()
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-straddle", "user-2", "page_view", straddle,
			human, map[string]string{}, now.Add(-90*time.Minute))
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-straddle", "user-2", "page_view", straddle,
			crawler, map[string]string{}, now.Add(-80*time.Minute))

		feed := func(includeBots bool) int {
			t.Helper()
			evts, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
				ProjectID:   "proj-straddle",
				DistinctID:  "user-2",
				TimeRange:   timeRange,
				IncludeBots: includeBots,
			})
			if err != nil {
				t.Fatalf("GetActivityFeed: %v", err)
			}
			return len(evts)
		}
		if got := feed(false); got != 1 {
			t.Errorf("feed: got %d events, want 1 (the human half survives)", got)
		}
		if got := feed(true); got != 2 {
			t.Errorf("feed with bots included: got %d events, want 2", got)
		}

		// The same session through the explorer must agree with the feed.
		evts, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: "proj-straddle",
			SessionID: straddle,
			TimeRange: timeRange,
		})
		if err != nil {
			t.Fatalf("GetEventExplorer: %v", err)
		}
		if len(evts) != 1 {
			t.Errorf("explorer scoped to the session: got %d events, want 1 (same as the feed)", len(evts))
		}

		// And so must the stats, which back the same profile page.
		stats, _, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{
			ProjectID:  "proj-straddle",
			DistinctID: "user-2",
		})
		if err != nil {
			t.Fatalf("GetProfileStats: %v", err)
		}
		if stats == nil || stats.TotalEvents != 1 {
			t.Errorf("stats: got %+v, want TotalEvents 1 to match the feed", stats)
		}
	})

	// A profile with nothing but bot traffic reads as one with no events, so the page has to
	// offer the toggle to recover it.
	t.Run("all-bot profile reads as empty until bots are included", func(t *testing.T) {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj-bots", "crawler-1", "page_view", uuid.NewString(),
			crawler, map[string]string{}, now.Add(-time.Hour))

		stats, _, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{
			ProjectID:  "proj-bots",
			DistinctID: "crawler-1",
		})
		if err != nil {
			t.Fatalf("GetProfileStats: %v", err)
		}
		if stats != nil {
			t.Errorf("expected nil stats for an all-bot profile, got TotalEvents=%d", stats.TotalEvents)
		}

		stats, _, err = reader.GetProfileStats(ctx, events.ProfileStatsParams{
			ProjectID:   "proj-bots",
			DistinctID:  "crawler-1",
			IncludeBots: true,
		})
		if err != nil {
			t.Fatalf("GetProfileStats: %v", err)
		}
		if stats == nil || stats.TotalEvents != 1 {
			t.Errorf("expected 1 event with bots included, got %+v", stats)
		}
	})
}
