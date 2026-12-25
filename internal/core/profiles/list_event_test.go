package profiles_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// nullsConn runs every query with join_use_nulls on, which a server profile can
// set. The missing side of an outer join then reads as NULL.
type nullsConn struct{ driver.Conn }

func (c nullsConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	return c.Conn.Query(clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"join_use_nulls": 1})), query, args...)
}

// eventLister is a service that can list by event on conn, with the reader the
// server gives it.
func eventLister(conn driver.Conn) *profiles.Service {
	return profiles.NewService(nil, conn).WithLimitedReader(insights.NewExecutor(conn))
}

// TestProfilesList_Event pins who a list by event names, and how often each did
// it: everyone with a matching event in the range, once, with the events of all
// their ids added up. The range includes its start and not its end. Cookieless
// visitors, crawlers and deleted people are never listed, and a bot only when
// bots are included, as in insights' ranking of users.
func TestProfilesList_Event(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj-event"
	from := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	noon, to := from.Add(12*time.Hour), from.AddDate(0, 0, 1)

	seedProfile(ctx, t, ch, projectID, "p-b", "b@example.com", `{}`, from)
	seedAlias(ctx, t, ch, projectID, "anon-b", "p-b")
	seedDeletedProfile(ctx, t, ch, projectID, "p-gone", "gone@example.com", from)
	india, bot := map[string]string{"$country": "IN"}, map[string]string{"$bot": "true"}
	var events []testutil.Event
	for _, e := range []struct {
		projectID, distinctID, kind string
		at                          time.Time
		auto                        map[string]string
	}{
		{projectID, "anon-a", "purchase", noon, india},
		{projectID, "anon-a", "purchase", noon, india},
		{projectID, "anon-a", "purchase", noon, nil},
		{projectID, "anon-b", "purchase", noon, nil},
		{projectID, "b@example.com", "purchase", noon, nil},
		{projectID, "anon-edge", "purchase", from.Add(-time.Millisecond), nil},
		{projectID, "anon-edge", "purchase", from, nil},
		{projectID, "anon-edge", "purchase", to, nil},
		{projectID, "anon-out", "purchase", to, nil},
		{projectID, "anon-other", "page_view", noon, nil},
		{projectID, "cookieless-c", "purchase", noon, nil},
		{projectID, "anon-bot", "purchase", noon, bot},
		{projectID, "crawler-x", "purchase", noon, bot},
		{projectID, "gone@example.com", "purchase", noon, nil},
		{"proj-event-2", "anon-a", "purchase", noon, nil},
	} {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: e.projectID, DistinctID: e.distinctID, Kind: e.kind,
			SessionID: uuid.NewString(), Auto: e.auto, OccurTime: e.at,
		})
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	purchase := commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build()
	inIndia := commonv1.EventFilter_builder{
		Kind: proto.String("purchase"),
		Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("$country"),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
			Value:    proto.String("IN"),
		}.Build()},
	}.Build()
	buyers := []string{"anon-a 3", "anon-edge 1", "p-b 2"}
	for _, tc := range []struct {
		name   string
		conn   driver.Conn
		event  *commonv1.EventFilter
		filter chq.Condition
		bots   bool
		want   []string
	}{
		{name: "an event", conn: ch.Conn, event: purchase, want: buyers},
		{name: "an event nobody did", conn: ch.Conn, event: commonv1.EventFilter_builder{Kind: proto.String("refund")}.Build()},
		{name: "a filter on the event", conn: ch.Conn, event: inIndia, want: []string{"anon-a 2"}},
		{name: "any event", conn: ch.Conn, event: &commonv1.EventFilter{}, want: []string{"anon-a 3", "anon-edge 1", "anon-other 1", "p-b 2"}},
		{name: "a filter on the person", conn: ch.Conn, event: purchase, filter: chq.Eq("p.external_id", "b@example.com"), want: []string{"p-b 2"}},
		{name: "bots included", conn: ch.Conn, event: purchase, bots: true, want: []string{"anon-a 3", "anon-bot 1", "anon-edge 1", "p-b 2"}},
		{name: "join_use_nulls", conn: nullsConn{ch.Conn}, event: purchase, want: buyers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			where, err := chq.EventCondition([]*commonv1.EventFilter{tc.event}, projectID)
			if err != nil {
				t.Fatalf("EventCondition: %v", err)
			}
			listed, err := eventLister(tc.conn).List(ctx, profiles.ListParams{
				ProjectID: projectID, PageSize: 100, Filter: tc.filter, IncludeBots: tc.bots,
				Event: &profiles.ListEvent{Where: where, From: from, To: to},
			})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			var got []string
			for _, p := range listed {
				if p.Event == nil {
					t.Fatalf("%s has no event summary", p.ID)
				}
				got = append(got, fmt.Sprintf("%s %d", p.ID, p.Event.Count))
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("listed %v, want %v", got, tc.want)
			}
		})
	}
}
