package profiles_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// funnelDay is when the events of these tests happen, and the funnels are about its 24 hours.
var funnelDay = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

// funnelOf asks how far people got through events of these kinds on funnelDay.
func funnelOf(kinds ...string) *insightsv1.QueryRequest {
	steps := make([]*insightsv1.EventQuery, len(kinds))
	for i, kind := range kinds {
		steps[i] = insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()}.Build()
	}
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(), Events: steps,
		}.Build(),
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(funnelDay), To: timestamppb.New(funnelDay.AddDate(0, 0, 1)),
		}.Build(),
	}.Build()
}

// inFunnel lists the people of a funnel, each with how many of their tries are there and what these go by if it counts
// tries, and returns its counts too.
func inFunnel(ctx context.Context, t *testing.T, conn driver.Conn, projectID string, req *insightsv1.QueryRequest, at insights.FunnelAt, params profiles.ListParams) ([]string, profiles.InsightCounts) {
	t.Helper()
	people, err := insights.NewExecutor(conn).FunnelPeople(projectID, req, at, time.Now())
	if err != nil {
		t.Fatalf("FunnelPeople: %v", err)
	}
	service := eventLister(conn)
	params.ProjectID, params.Insight, params.PageSize = projectID, people, 2
	var got []string
	for _, p := range walkPages(ctx, t, service, params, 50) {
		line := p.ID
		if len(req.GetSpec().GetSameProperties()) > 0 {
			line = fmt.Sprintf("%s %d %v", p.ID, p.Funnel.Count, p.Funnel.Values)
		}
		got = append(got, line)
	}
	counts, err := service.CountInsight(ctx, projectID, people, params.IncludeBots)
	if err != nil {
		t.Fatalf("CountInsight: %v", err)
	}
	return got, counts
}

// TestProfilesList_Funnel pins who a list by funnel names: whoever got to one of the steps asked for and no further, once,
// whatever ids they used on the way. Cookieless visitors, crawlers and deleted people are never listed, and the counts say
// how many of them the funnel has there. The counts are the chart's own.
func TestProfilesList_Funnel(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj-funnel"
	seedProfile(ctx, t, ch, projectID, "p-b", "b@example.com", `{"plan":"pro"}`, funnelDay)
	seedAlias(ctx, t, ch, projectID, "anon-b", "p-b")
	seedDeletedProfile(ctx, t, ch, projectID, "p-gone", "gone@example.com", funnelDay)
	bot := map[string]string{"$bot": "true"}
	var events []testutil.Event
	did := func(projectID, distinctID, via string, auto map[string]string, kinds ...string) {
		for i, kind := range kinds {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID, Kind: kind, SessionID: uuid.NewString(),
				Auto: auto, Custom: map[string]string{"via": via}, OccurTime: funnelDay.Add(time.Duration(len(events)+i) * time.Minute),
			})
		}
	}
	did(projectID, "anon-looked", "ad", nil, "page_view")
	did(projectID, "anon-wrong-way", "ad", nil, "add_to_cart", "page_view")
	did(projectID, "anon-never", "ad", nil, "purchase")
	// One person: the second step under another id than the first.
	did(projectID, "anon-b", "", nil, "page_view")
	did(projectID, "b@example.com", "", nil, "add_to_cart")
	did(projectID, "anon-quote", "Bob's", nil, "page_view", "add_to_cart")
	did(projectID, "anon-paid", "ad", nil, "page_view", "add_to_cart", "purchase")
	did(projectID, "gone@example.com", "ad", nil, "page_view", "add_to_cart")
	did(projectID, "p-gone", "ad", nil, "page_view") // events can come under the profile id too
	did(projectID, "cookieless-c", "ad", nil, "page_view", "add_to_cart")
	did(projectID, "anon-bot", "ad", bot, "page_view", "add_to_cart")
	did(projectID, "crawler-x", "ad", bot, "page_view", "add_to_cart")
	did("proj-funnel-2", "anon-looked", "ad", nil, "page_view", "add_to_cart")
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	shop := func(set func(*insightsv1.InsightQuerySpec)) *insightsv1.QueryRequest {
		req := funnelOf("page_view", "add_to_cart", "purchase")
		if set != nil {
			set(req.GetSpec())
		}
		return req
	}
	byVia := shop(func(spec *insightsv1.InsightQuerySpec) {
		spec.SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("via")}.Build()})
	})
	byViaAtTheCart := proto.CloneOf(byVia)
	byViaAtTheCart.GetSpec().SetBreakdownStep(2)
	everybody := shop(func(spec *insightsv1.InsightQuerySpec) {
		spec.SetIncludeCookieless(true)
		spec.SetIncludeBots(true)
	})
	pro := chq.Eq("p.external_id", "b@example.com")
	for _, tc := range []struct {
		name   string
		conn   driver.Conn
		req    *insightsv1.QueryRequest
		at     insights.FunnelAt
		params profiles.ListParams
		want   []string
		counts profiles.InsightCounts
	}{
		{name: "everybody who began", req: shop(nil),
			want:   []string{"anon-looked", "anon-paid", "anon-quote", "anon-wrong-way", "p-b"},
			counts: profiles.InsightCounts{Count: 7, People: 7, Deleted: 2}},
		{name: "who dropped off before step 2", req: shop(nil), at: insights.FunnelAt{Min: 1, Max: 1},
			want: []string{"anon-looked", "anon-wrong-way"}, counts: profiles.InsightCounts{Count: 3, People: 3, Deleted: 1}},
		{name: "who completed step 2", req: shop(nil), at: insights.FunnelAt{Min: 2},
			want: []string{"anon-paid", "anon-quote", "p-b"}, counts: profiles.InsightCounts{Count: 4, People: 4, Deleted: 1}},
		{name: "who dropped off before step 3", req: shop(nil), at: insights.FunnelAt{Min: 2, Max: 2},
			want: []string{"anon-quote", "p-b"}, counts: profiles.InsightCounts{Count: 3, People: 3, Deleted: 1}},
		{name: "who completed step 3", req: shop(nil), at: insights.FunnelAt{Min: 3},
			want: []string{"anon-paid"}, counts: profiles.InsightCounts{Count: 1, People: 1}},
		{name: "who never got to step 3", req: shop(nil), at: insights.FunnelAt{Max: 2},
			want: []string{"anon-looked", "anon-quote", "anon-wrong-way", "p-b"}, counts: profiles.InsightCounts{Count: 6, People: 6, Deleted: 2}},
		{name: "a step nobody got to", req: funnelOf("page_view", "refund"), at: insights.FunnelAt{Min: 2}},
		{name: "a part", req: byVia, at: insights.FunnelAt{Min: 2, Breakdown: map[string]string{"via": "ad"}},
			want: []string{"anon-paid"}, counts: profiles.InsightCounts{Count: 2, People: 2, Deleted: 1}},
		{name: "a part without a value", req: byVia, at: insights.FunnelAt{Breakdown: map[string]string{"via": ""}},
			want: []string{"p-b"}, counts: profiles.InsightCounts{Count: 1, People: 1}},
		{name: "a part with a quote", req: byVia, at: insights.FunnelAt{Breakdown: map[string]string{"via": "Bob's"}},
			want: []string{"anon-quote"}, counts: profiles.InsightCounts{Count: 1, People: 1}},
		// Whoever never got to the step that the values come from has none either.
		{name: "a part of a later step without a value", req: byViaAtTheCart, at: insights.FunnelAt{Breakdown: map[string]string{"via": ""}},
			want: []string{"p-b"}, counts: profiles.InsightCounts{Count: 1, People: 1}},
		{name: "who never got to that step", req: byViaAtTheCart, at: insights.FunnelAt{Max: 1},
			want: []string{"anon-looked", "anon-wrong-way"}, counts: profiles.InsightCounts{Count: 3, People: 3, Deleted: 1}},
		{name: "every part", req: byVia, at: insights.FunnelAt{Min: 2, Max: 2},
			want: []string{"anon-quote", "p-b"}, counts: profiles.InsightCounts{Count: 3, People: 3, Deleted: 1}},
		{name: "with bots and cookieless visitors", req: everybody, at: insights.FunnelAt{Min: 2, Max: 2}, params: profiles.ListParams{IncludeBots: true},
			want:   []string{"anon-bot", "anon-quote", "p-b"},
			counts: profiles.InsightCounts{Count: 6, People: 6, Cookieless: 1, Crawlers: 1, Deleted: 1}},
		{name: "a filter on the person", req: shop(nil), at: insights.FunnelAt{Min: 2, Max: 2}, params: profiles.ListParams{Filter: pro},
			want: []string{"p-b"}, counts: profiles.InsightCounts{Count: 3, People: 3, Deleted: 1}},
		{name: "join_use_nulls", conn: nullsConn{ch.Conn}, req: shop(nil), at: insights.FunnelAt{Min: 2, Max: 2},
			want: []string{"anon-quote", "p-b"}, counts: profiles.InsightCounts{Count: 3, People: 3, Deleted: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := tc.conn
			if conn == nil {
				conn = ch.Conn
			}
			got, counts := inFunnel(ctx, t, conn, projectID, tc.req, tc.at, tc.params)
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("listed %v, want %v", got, tc.want)
			}
			if counts != tc.counts {
				t.Errorf("counts = %+v, want %+v", counts, tc.counts)
			}
			if n := int64(len(got)) + counts.Cookieless + counts.Crawlers + counts.Deleted; tc.params.Filter.IsZero() && n != counts.People {
				t.Errorf("%d people are listed or counted as missing, of %d", n, counts.People)
			}
		})
	}
}

// TestProfilesList_FunnelByTry pins a list by a funnel that counts tries. Somebody with several of them is there once, with
// how many are at the steps asked for and the first ones they began, and is in both lists if one went on and another didn't.
func TestProfilesList_FunnelByTry(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj-tries"
	seedProfile(ctx, t, ch, projectID, "p-b", "b@example.com", `{}`, funnelDay)
	seedAlias(ctx, t, ch, projectID, "anon-b", "p-b")
	var events []testutil.Event
	did := func(distinctID, order string, minute int, kinds ...string) {
		for i, kind := range kinds {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID, Kind: kind, SessionID: uuid.NewString(),
				Custom: map[string]string{"order_id": order}, OccurTime: funnelDay.Add(time.Duration(minute)*time.Minute + time.Duration(i)*time.Second),
			})
		}
	}
	// Begun in this order, which isn't that of the ids.
	did("anon-a", "A-7", 1, "checkout")
	did("anon-a", "A-1", 2, "checkout")
	did("anon-a", "A-4", 3, "checkout", "purchase")
	did("anon-b", "B-1", 4, "checkout")
	did("b@example.com", "B-1", 5, "purchase")
	did("anon-c", "", 6, "checkout", "purchase") // no try
	did("cookieless-d", "D-1", 7, "checkout")
	did("cookieless-d", "D-2", 8, "checkout")
	for i := range 300 {
		did("anon-many", fmt.Sprintf("M-%03d", 299-i), 10+i, "checkout")
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	req := funnelOf("checkout", "purchase")
	req.GetSpec().SetSameProperties([]string{"order_id"})
	req.GetSpec().SetIncludeCookieless(true)
	first := make([]string, 10)
	for i := range first {
		first[i] = fmt.Sprintf("M-%03d", 299-i)
	}
	for _, tc := range []struct {
		name   string
		at     insights.FunnelAt
		want   []string
		counts profiles.InsightCounts
	}{
		{"who left one", insights.FunnelAt{Min: 1, Max: 1}, []string{"anon-a 2 [A-7 A-1]", "anon-many 300 [" + strings.Join(first, " ") + "]"},
			profiles.InsightCounts{Count: 304, People: 3, Cookieless: 1}},
		{"who paid for one", insights.FunnelAt{Min: 2}, []string{"anon-a 1 [A-4]", "p-b 1 [B-1]"}, profiles.InsightCounts{Count: 2, People: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, counts := inFunnel(ctx, t, ch.Conn, projectID, req, tc.at, profiles.ListParams{})
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("listed %v, want %v", got, tc.want)
			}
			if counts != tc.counts {
				t.Errorf("counts = %+v, want %+v", counts, tc.counts)
			}
		})
	}
}
