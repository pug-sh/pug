package profiles

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// inFunnelOn asks for the people whose furthest step from checkout to purchase, on eventDay, is from minStep to maxStep.
// A 0 leaves that end open.
func inFunnelOn(minStep, maxStep int32, set func(*insightsv1.InsightQuerySpec)) *profilesv1.ProfileListFunnelCondition {
	spec := insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum()}.Build()
	for _, kind := range []string{"checkout", "purchase"} {
		spec.SetEvents(append(spec.GetEvents(), insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build(),
		}.Build()))
	}
	if set != nil {
		set(spec)
	}
	condition := profilesv1.ProfileListFunnelCondition_builder{
		Spec: spec,
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(eventDay), To: timestamppb.New(eventDay.AddDate(0, 0, 1)),
		}.Build(),
	}.Build()
	if minStep > 0 {
		condition.SetMinStep(minStep)
	}
	if maxStep > 0 {
		condition.SetMaxStep(maxStep)
	}
	return condition
}

// funnelMessages says what a list by funnel sent: the counts a message has, or "-", and its people, with their tries if
// they have a summary.
func funnelMessages(pages []*profilesv1.ListResponse) []string {
	var out []string
	for _, page := range pages {
		parts := []string{"-"}
		if c := page.GetFunnelCounts(); c != nil {
			parts[0] = fmt.Sprintf("%d by %d without %d %d %d", c.GetCount(), c.GetPersonCount(),
				c.GetCookielessPersonCount(), c.GetCrawlerPersonCount(), c.GetDeletedPersonCount())
		}
		for _, p := range page.GetProfiles() {
			person := p.GetId()
			if s := p.GetFunnelSummary(); s != nil {
				person = fmt.Sprintf("%s %d %v", person, s.GetCount(), s.GetValues())
			}
			parts = append(parts, person)
		}
		out = append(out, strings.Join(parts, ", "))
	}
	return out
}

// TestList_ByFunnel pins a list by funnel through the endpoint. The first message says what the funnel counts, also when
// there is nobody to list, or a client couldn't tell this answer from an old server's. The others don't. People have a
// summary only in a funnel that counts tries.
func TestList_ByFunnel(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()
	var events []testutil.Event
	did := func(distinctID, order string, bot map[string]string, kinds ...string) {
		for _, kind := range kinds {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID, Kind: kind, SessionID: uuid.NewString(),
				Auto: bot, Custom: map[string]string{"order_id": order}, OccurTime: eventDay.Add(time.Duration(len(events)) * time.Minute),
			})
		}
	}
	did("anon-a", "", nil, "visit")
	did("anon-a", "A-1", nil, "checkout")
	did("anon-b", "", nil, "visit")
	did("anon-b", "B-1", nil, "checkout")
	did("anon-c", "C-2", nil, "checkout")
	did("anon-c", "C-1", nil, "checkout")
	did("anon-d", "D-1", nil, "checkout", "purchase")
	did("cookieless-e", "E-1", nil, "checkout")
	did("anon-bot", "F-1", map[string]string{"$bot": "true"}, "checkout")
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	checkoutOf := func(order string) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String("checkout"), Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("order_id"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(order),
		}.Build()}}.Build()
	}
	saved := insightstest.SavedEvents{{
		ID: "d5l0a1b2c3d4e5f6g7h8", DisplayName: "First orders", Events: []*commonv1.EventFilter{checkoutOf("A-1"), checkoutOf("B-1")},
	}}
	ofSaved := profilesv1.ListRequest_builder{PageSize: proto.Int32(1), FunnelCondition: inFunnelOn(1, 1, func(spec *insightsv1.InsightQuerySpec) {
		spec.GetEvents()[0].GetEvent().SetKind("@" + saved[0].ID)
	})}.Build()
	bySaved := inFunnelOn(2, 2, func(spec *insightsv1.InsightQuerySpec) {
		visit := insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("visit")}.Build()}.Build()
		spec.GetEvents()[0].GetEvent().SetKind("@" + saved[0].ID)
		spec.SetEvents(slices.Insert(spec.GetEvents(), 0, visit))
		spec.SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("order_id")}.Build()})
		spec.SetBreakdownStep(2)
	})
	bySaved.SetBreakdown(map[string]string{"order_id": "B-1"})
	executor := insights.NewExecutor(ch.Conn)
	server := NewServer(coreprofiles.NewService(nil, ch.Conn).WithLimitedReader(executor),
		insights.NewService(executor, insightstest.NoRedis(), insights.WithSavedEvents(saved)))
	client := newProfilesTestClient(t, server, projectID)

	cookieless := func(spec *insightsv1.InsightQuerySpec) { spec.SetIncludeCookieless(true) }
	for _, tc := range []struct {
		name string
		req  *profilesv1.ListRequest
		want []string
	}{
		{"in pages", profilesv1.ListRequest_builder{PageSize: proto.Int32(2), FunnelCondition: inFunnelOn(1, 1, nil)}.Build(),
			[]string{"3 by 3 without 0 0 0, anon-c, anon-b", "-, anon-a"}},
		{"who completed it", profilesv1.ListRequest_builder{FunnelCondition: inFunnelOn(2, 0, nil)}.Build(),
			[]string{"1 by 1 without 0 0 0, anon-d"}},
		{"by try", profilesv1.ListRequest_builder{FunnelCondition: inFunnelOn(1, 1, func(spec *insightsv1.InsightQuerySpec) {
			spec.SetSameProperties([]string{"order_id"})
		})}.Build(), []string{"4 by 3 without 0 0 0, anon-c 2 [C-2 C-1], anon-b 1 [B-1], anon-a 1 [A-1]"}},
		{"nobody to list", profilesv1.ListRequest_builder{
			FunnelCondition: inFunnelOn(1, 1, func(spec *insightsv1.InsightQuerySpec) {
				spec.SetIncludeCookieless(true)
				spec.GetEvents()[0].SetEvent(checkoutOf("E-1"))
			}),
		}.Build(), []string{"1 by 1 without 1 0 0"}},
		{"nobody at all", profilesv1.ListRequest_builder{FunnelCondition: inFunnelOn(1, 1, func(spec *insightsv1.InsightQuerySpec) {
			spec.GetEvents()[0].GetEvent().SetKind("refund")
		})}.Build(), []string{"0 by 0 without 0 0 0"}},
		{"a filter leaves the counts", profilesv1.ListRequest_builder{
			FunnelCondition: inFunnelOn(1, 1, cookieless),
			FilterGroups: []*profilesv1.FilterGroup{profilesv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("plan"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(),
				Source: commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
			}.Build()}}.Build()},
		}.Build(), []string{"4 by 4 without 1 0 0"}},
		{"the funnel's bots", profilesv1.ListRequest_builder{FunnelCondition: inFunnelOn(1, 1, func(spec *insightsv1.InsightQuerySpec) {
			spec.SetIncludeBots(true)
		})}.Build(), []string{"4 by 4 without 0 0 0, anon-bot, anon-c, anon-b, anon-a"}},
		{"from a saved event", ofSaved, []string{"2 by 2 without 0 0 0, anon-b", "-, anon-a"}},
		{"of one value of a saved event", profilesv1.ListRequest_builder{FunnelCondition: bySaved}.Build(), []string{"1 by 1 without 0 0 0, anon-b"}},
		{"bots for a funnel without them", profilesv1.ListRequest_builder{IncludeBots: proto.Bool(true), FunnelCondition: inFunnelOn(1, 1, nil)}.Build(),
			[]string{"3 by 3 without 0 0 0, anon-c, anon-b, anon-a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for {
				pages := receiveListPages(t, ctx, client, tc.req)
				got = append(got, funnelMessages(pages)...)
				token := pages[len(pages)-1].GetNextPageToken()
				if token == "" || len(got) > 5 {
					break
				}
				tc.req.SetPageToken(token)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("sent %q, want %q", got, tc.want)
			}
		})
	}

	// ofSaved has the token of its second page. The saved event stands for something else by then, so that is another list.
	saved[0].Events = saved[0].Events[:1]
	wantRefused(t, server.List(authCtx(projectID), connect.NewRequest(ofSaved), nil), connect.CodeInvalidArgument, apperr.ReasonInvalidPageToken)

	for _, page := range receiveListPages(t, ctx, client, &profilesv1.ListRequest{}) {
		if page.HasFunnelCounts() || page.GetProfiles()[0].HasFunnelSummary() {
			t.Errorf("a list without a funnel says %q", funnelMessages([]*profilesv1.ListResponse{page}))
		}
	}
}

// The app sends 23:59:59.999 as the end of a day. A chart that reads the 30-minute rollup takes that millisecond in too,
// for all its queries, so the list has to have whoever acted in it. Without the rollup both leave them out.
func TestList_FunnelEndsWithItsChart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()
	endOfDay := eventDay.AddDate(0, 0, 1).Add(-time.Millisecond)
	testutil.InsertEvents(ctx, t, ch.Conn, testutil.Event{
		EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "anon-late", Kind: "checkout",
		SessionID: uuid.NewString(), OccurTime: endOfDay,
	})
	condition := inFunnelOn(1, 0, nil)
	condition.GetTimeRange().SetTo(timestamppb.New(endOfDay))
	for _, tc := range []struct {
		name     string
		executor *insights.Executor
		want     string
	}{
		{"by the rollup", insights.NewExecutor(ch.Conn, insights.WithRollup30m(true)), "1 by 1 without 0 0 0, anon-late"},
		{"without it", insights.NewExecutor(ch.Conn), "0 by 0 without 0 0 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chart, err := insights.ExecuteQuery(ctx, tc.executor, projectID, insightsv1.QueryRequest_builder{
				Spec: condition.GetSpec(), TimeRange: condition.GetTimeRange(),
			}.Build(), time.Now())
			if err != nil {
				t.Fatalf("ExecuteQuery: %v", err)
			}
			client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn).WithLimitedReader(tc.executor),
				insights.NewService(tc.executor, insightstest.NoRedis())), projectID)
			pages := receiveListPages(t, ctx, client, profilesv1.ListRequest_builder{FunnelCondition: condition}.Build())
			if got := funnelMessages(pages); !slices.Equal(got, []string{tc.want}) {
				t.Errorf("sent %q, want %q", got, tc.want)
			}
			var began float64 // a chart that nobody is in has no series
			for _, series := range chart.GetFunnel().GetSeries() {
				began += series.GetSteps()[0].GetTotal()
			}
			if got := float64(pages[0].GetFunnelCounts().GetCount()); got != began {
				t.Errorf("the list counts %v and the chart %v", got, began)
			}
		})
	}
}

// Whoever starts within the dates has the whole time limit to finish, in the list as in the chart. Whoever finishes later
// than that dropped off, and whoever starts after the dates isn't in the funnel.
func TestList_FunnelHasWhoFinishesAfterTheDates(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()
	end := eventDay.AddDate(0, 0, 1)
	var events []testutil.Event
	buys := func(distinctID string, checkout time.Time, after time.Duration) {
		for kind, at := range map[string]time.Time{"checkout": checkout, "purchase": checkout.Add(after)} {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID, Kind: kind, SessionID: uuid.NewString(), OccurTime: at,
			})
		}
	}
	buys("anon-in-time", end.Add(-30*time.Minute), 59*time.Minute)
	buys("anon-too-late", end.Add(-30*time.Minute), 61*time.Minute)
	buys("anon-next-day", end, time.Minute)
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	executor := insights.NewExecutor(ch.Conn)
	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn).WithLimitedReader(executor),
		insights.NewService(executor, insightstest.NoRedis())), projectID)

	withinAnHour := func(spec *insightsv1.InsightQuerySpec) { spec.SetConversionWindow(durationpb.New(time.Hour)) }
	for _, tc := range []struct {
		name string
		at   *profilesv1.ProfileListFunnelCondition
		want string
	}{
		{"who completed it", inFunnelOn(2, 0, withinAnHour), "1 by 1 without 0 0 0, anon-in-time"},
		{"who dropped off", inFunnelOn(1, 1, withinAnHour), "1 by 1 without 0 0 0, anon-too-late"},
	} {
		pages := receiveListPages(t, ctx, client, profilesv1.ListRequest_builder{FunnelCondition: tc.at}.Build())
		if got := funnelMessages(pages); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%s: sent %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A token goes on in one list of a funnel's people, and is refused for any other.
func TestList_RejectsTokenFromAnotherFunnel(t *testing.T) {
	split := func(spec *insightsv1.InsightQuerySpec) {
		spec.SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("via")}.Build()})
	}
	part := func(value string) *profilesv1.ProfileListFunnelCondition {
		condition := inFunnelOn(1, 1, split)
		condition.SetBreakdown(map[string]string{"via": value})
		return condition
	}
	otherDates := inFunnelOn(1, 1, nil)
	otherDates.GetTimeRange().SetTo(timestamppb.New(eventDay.AddDate(0, 0, 2)))
	left := profilesv1.ListRequest_builder{FunnelCondition: inFunnelOn(1, 1, nil)}.Build()
	for _, tc := range []struct {
		name         string
		issued, sent *profilesv1.ListRequest
	}{
		{"the other side of the step", left, profilesv1.ListRequest_builder{FunnelCondition: inFunnelOn(2, 0, nil)}.Build()},
		{"other dates", left, profilesv1.ListRequest_builder{FunnelCondition: otherDates}.Build()},
		{"another funnel", left, profilesv1.ListRequest_builder{FunnelCondition: inFunnelOn(1, 1, func(spec *insightsv1.InsightQuerySpec) {
			spec.SetIncludeCookieless(true)
		})}.Build()},
		{"another part", profilesv1.ListRequest_builder{FunnelCondition: part("ad")}.Build(), profilesv1.ListRequest_builder{FunnelCondition: part("post")}.Build()},
		{"no funnel any more", left, &profilesv1.ListRequest{}},
		{"no funnel before", &profilesv1.ListRequest{}, left},
		{"an event before", profilesv1.ListRequest_builder{EventCondition: didOn("checkout", 1, nil)}.Build(), left},
	} {
		t.Run(tc.name, func(t *testing.T) {
			digest, err := conditionDigest(tc.issued)
			if err != nil {
				t.Fatalf("conditionDigest: %v", err)
			}
			token, err := profileListCursor{
				Order:     coreprofiles.ListOrder{Sort: coreprofiles.ListSortCreateTime},
				Condition: digest,
				Key:       coreprofiles.ListKey{ID: "anon-1", HasValue: true},
			}.encode()
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			sent := proto.CloneOf(tc.sent)
			sent.SetPageToken(token)
			err = NewServer(coreprofiles.NewService(nil, nil), nil).List(authCtx("proj_1"), connect.NewRequest(sent), nil)
			wantRefused(t, err, connect.CodeInvalidArgument, apperr.ReasonInvalidPageToken)
		})
	}
}

// A list by funnel has the limits of a list by event: the ones an insight query runs within, and the size of its filters,
// those of its saved events included. A filter that no chart takes is refused as one on the person is, and a saved event that
// is gone as it is in a chart.
func TestList_FunnelRefused(t *testing.T) {
	tooSlow := &insights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW, Message: "It ran too long."}
	filtered := func(f *commonv1.PropertyFilter) func(*insightsv1.InsightQuerySpec) {
		return func(spec *insightsv1.InsightQuerySpec) {
			spec.GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{f})
		}
	}
	of := func(kind string) func(*insightsv1.InsightQuerySpec) {
		return func(spec *insightsv1.InsightQuerySpec) { spec.GetEvents()[0].GetEvent().SetKind(kind) }
	}
	oversized := insightstest.OverMaxSize().GetEvents()[0].GetEvent().GetFilters()[0]
	saved := insights.WithSavedEvents(insightstest.SavedEvents{
		{ID: "d5l0a1b2c3d4e5f6g7h8", DisplayName: "Signed up", DeleteTime: time.Now()},
		{ID: "d5l0a1b2c3d4e5f6g7h9", DisplayName: "Paid", Events: []*commonv1.EventFilter{commonv1.EventFilter_builder{
			Kind: proto.String("purchase"), Filters: []*commonv1.PropertyFilter{oversized},
		}.Build()}},
	})
	for _, tc := range []struct {
		name   string
		set    func(*insightsv1.InsightQuerySpec)
		code   connect.Code
		reason apperr.Reason
		says   string
	}{
		{"past its limit", nil, connect.CodeResourceExhausted, "QUERY_TOO_SLOW", tooSlow.Message},
		{"larger than ClickHouse parses", filtered(oversized), connect.CodeInvalidArgument, apperr.ReasonInvalidProfileFilter, "256 KiB"},
		{"larger with its saved event", of("@d5l0a1b2c3d4e5f6g7h9"), connect.CodeInvalidArgument, apperr.ReasonInvalidProfileFilter, "256 KiB"},
		{"a deleted saved event", of("@d5l0a1b2c3d4e5f6g7h8"), connect.CodeFailedPrecondition, apperr.ReasonSavedEventDeleted, `"Signed up" was deleted`},
		{"a saved event of no project", of("@d5l0a1b2c3d4e5f6g7ha"), connect.CodeNotFound, apperr.ReasonSavedEventNotFound, "no saved event"},
		{"a number compared with text", filtered(commonv1.PropertyFilter_builder{
			Property: proto.String("amount"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_GT.Enum(), Value: proto.String("many"),
		}.Build()), connect.CodeInvalidArgument, apperr.ReasonInvalidProfileFilter, "invalid funnel_condition"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := coreprofiles.NewService(nil, &countingConn{}).WithLimitedReader(failingReader{tooSlow})
			err := NewServer(service, insights.NewService(insights.NewExecutor(&countingConn{}), insightstest.NoRedis(), saved)).List(authCtx("proj_1"),
				connect.NewRequest(profilesv1.ListRequest_builder{FunnelCondition: inFunnelOn(1, 1, tc.set)}.Build()), nil)
			if got := wantRefused(t, err, tc.code, tc.reason); !strings.Contains(got, tc.says) {
				t.Errorf("message = %q, want %q in it", got, tc.says)
			}
		})
	}
}
