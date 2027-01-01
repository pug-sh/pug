package events_test

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/events"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestReaderTellsPassiveEvents reads somebody who visited, and whom a push and an export reached the day after, while they
// may have been away. So only the visit says when they were last seen, and on which days they were there. Another push
// reached them as they looked, and its sender says so with $passive.
func TestReaderTellsPassiveEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	const projectID = "proj-passive"
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3)
	at := func(hour int) time.Time { return day.Add(time.Duration(hour) * time.Hour) }
	for _, e := range []struct {
		distinctID, kind string
		auto             map[string]string
		hour             int
	}{
		{"away", "payment_succeeded", nil, 9},
		{"visitor", "page_view", nil, 10},
		{"visitor", "notification_received", map[string]string{"$passive": "false"}, 11},
		{"visitor", "notification_received", nil, 34},
		{"visitor", "export_ready", map[string]string{"$passive": "true"}, 35},
	} {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, e.distinctID, e.kind, uuid.NewString(), e.auto, nil, at(e.hour))
	}
	reader := events.NewReader(ch.Conn)

	check := func(what string, got []events.Event, err error, want ...string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		var told []string
		for _, e := range got {
			s := e.Kind
			if e.Passive {
				s += ", passive"
			}
			told = append(told, s)
			// The mark is among the event's properties too, where the app lists them.
			if mark, ok := e.AutoProperties["$passive"]; ok != e.Passive || ok && mark != "true" {
				t.Errorf("%s: %s has $passive %v", what, s, mark)
			}
		}
		if !slices.Equal(told, want) {
			t.Errorf("%s: %q, want %q", what, told, want)
		}
	}

	feed, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{ProjectID: projectID, DistinctID: "visitor"})
	check("the feed", feed, err, "export_ready, passive", "notification_received, passive", "notification_received", "page_view")

	params := events.EventExplorerParams{ProjectID: projectID}
	all, _, err := reader.GetEventExplorer(ctx, params)
	check("every event", all, err, "export_ready, passive", "notification_received, passive", "notification_received", "page_view", "payment_succeeded, passive")
	params.Order = events.ExplorerOrder{Sort: events.ExplorerSortProperty, Property: "$passive"}
	sorted, _, err := reader.GetEventExplorer(ctx, params)
	check("by $passive", sorted, err, "export_ready, passive", "notification_received, passive", "payment_succeeded, passive", "notification_received", "page_view")

	// Those left out don't make a page shorter.
	active, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{ProjectID: projectID, ExcludePassive: true, PageSize: 2})
	check("without passive events", active, err, "notification_received", "page_view")

	for value, want := range map[string][]string{
		"true":  {"export_ready, passive", "notification_received, passive", "payment_succeeded, passive"},
		"false": {"notification_received", "page_view"},
	} {
		filtered, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{ProjectID: projectID, PropertyFilters: []*commonv1.PropertyFilter{
			commonv1.PropertyFilter_builder{
				Source: commonv1.PropertySource_PROPERTY_SOURCE_AUTO.Enum(), Property: proto.String("$passive"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(value),
			}.Build(),
		}})
		check("$passive is "+value, filtered, err, want...)
	}

	visits := []events.HeatmapDay{{Date: day.Format(time.DateOnly), Count: 2}}
	days, err := reader.GetActivityHeatmap(ctx, events.ActivityHeatmapParams{ProjectID: projectID, DistinctID: "visitor"})
	if err != nil {
		t.Fatalf("GetActivityHeatmap: %v", err)
	}
	if !slices.Equal(days, visits) {
		t.Errorf("the days they were there: %v, want %v", days, visits)
	}

	for _, tc := range []struct {
		distinctID          string
		firstSeen, lastSeen time.Time
		events              int64
		days                []events.HeatmapDay
	}{
		{"visitor", at(10), at(11), 4, visits},
		{"away", at(9), time.Time{}, 1, nil},
	} {
		stats, days, err := reader.GetProfileStats(ctx, events.ProfileStatsParams{ProjectID: projectID, DistinctID: tc.distinctID})
		if err != nil || stats == nil {
			t.Fatalf("GetProfileStats of %s: %v, %v", tc.distinctID, stats, err)
		}
		if !stats.FirstSeen.Equal(tc.firstSeen) || !stats.LastSeen.Equal(tc.lastSeen) || stats.TotalEvents != tc.events {
			t.Errorf("%s: first seen %v, last seen %v, %d events, want %v, %v, %d",
				tc.distinctID, stats.FirstSeen, stats.LastSeen, stats.TotalEvents, tc.firstSeen, tc.lastSeen, tc.events)
		}
		if !slices.Equal(days, tc.days) {
			t.Errorf("the last 60 days of %s: %v, want %v", tc.distinctID, days, tc.days)
		}
	}
}
