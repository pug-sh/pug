package profiles

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// eventDay is the day the events of these tests happened on.
var eventDay = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

// didOn is the condition that a person did kind on the days from eventDay, with
// a measure or nil.
func didOn(kind string, days int, measure *profilesv1.ProfileListEventMeasure) *profilesv1.ProfileListEventCondition {
	return profilesv1.ProfileListEventCondition_builder{
		Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build(),
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(eventDay), To: timestamppb.New(eventDay.AddDate(0, 0, days)),
		}.Build(),
		Measure: measure,
	}.Build()
}

func sumOf(property string) *profilesv1.ProfileListEventMeasure {
	return profilesv1.ProfileListEventMeasure_builder{
		Aggregation: profilesv1.ProfileListEventAggregation_PROFILE_LIST_EVENT_AGGREGATION_SUM.Enum(),
		Property:    proto.String(property),
	}.Build()
}

// TestList_ByEvent pins a list by event through the endpoint. Each person comes
// with how often they did it and with the measure over their events, unset for
// someone whose events hold no number. The token of the first page brings the
// rest, and a list without an event has no summaries.
func TestList_ByEvent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()
	var events []testutil.Event
	for _, e := range []struct{ distinctID, kind, amount string }{
		{"anon-a", "purchase", "10"}, {"anon-a", "purchase", "2.5"},
		{"anon-b", "purchase", "40"},
		{"anon-c", "purchase", ""},
		{"anon-d", "page_view", "99"},
	} {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: e.distinctID, Kind: e.kind,
			SessionID: uuid.NewString(), Custom: map[string]string{"amount": e.amount}, OccurTime: eventDay.Add(time.Hour),
		})
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	service := coreprofiles.NewService(nil, ch.Conn).WithLimitedReader(insights.NewExecutor(ch.Conn))
	client := newProfilesTestClient(t, NewServer(service, nil), projectID)

	req := profilesv1.ListRequest_builder{
		Sort:           profilesv1.ProfileListSort_PROFILE_LIST_SORT_EVENT.Enum(),
		PageSize:       proto.Int32(2),
		EventCondition: didOn("purchase", 1, sumOf("amount")),
	}.Build()
	var got []string
	for _, people := range []int{2, 1} {
		pages := receiveListPages(t, ctx, client, req)
		if len(pages) != 1 || len(pages[0].GetProfiles()) != people {
			t.Fatalf("pages = %v, want one of %d people", pages, people)
		}
		for _, p := range pages[0].GetProfiles() {
			value := "-"
			if p.GetEventSummary().HasValue() {
				value = fmt.Sprint(p.GetEventSummary().GetValue())
			}
			got = append(got, fmt.Sprintf("%s %d %s", p.GetId(), p.GetEventSummary().GetCount(), value))
		}
		req.SetPageToken(pages[0].GetNextPageToken())
	}
	if want := []string{"anon-b 1 40", "anon-a 2 12.5", "anon-c 1 -"}; !slices.Equal(got, want) {
		t.Errorf("listed %v, want %v", got, want)
	}
	if token := req.GetPageToken(); token != "" {
		t.Errorf("the last page has a token: %q", token)
	}

	for _, page := range receiveListPages(t, ctx, client, &profilesv1.ListRequest{}) {
		if len(page.GetProfiles()) != 4 {
			t.Errorf("listed %d people without an event, want 4", len(page.GetProfiles()))
		}
		for _, p := range page.GetProfiles() {
			if p.HasEventSummary() {
				t.Errorf("%s has an event summary without an event", p.GetId())
			}
		}
	}
}

// A filter on a trait keeps the same people on the event, where it is the one
// insights has, as in filter_groups, where it reads the person. Somebody without
// a profile has no traits, so "is not" matches them, and a sort by a trait puts
// them last. Each list still says how often its people did the event.
func TestList_ByEventAndTrait(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()
	seedCHProfileWithID(t, ctx, ch, projectID, "p-free", "free@example.com", map[string]any{"plan": "free"})
	seedCHProfileWithID(t, ctx, ch, projectID, "p-pro", "pro@example.com", map[string]any{"plan": "pro"})
	var events []testutil.Event
	for _, id := range []string{"free@example.com", "free@example.com", "pro@example.com", "anon-a"} {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: id, Kind: "purchase",
			SessionID: uuid.NewString(), OccurTime: eventDay.Add(time.Hour),
		})
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	service := coreprofiles.NewService(nil, ch.Conn).WithLimitedReader(insights.NewExecutor(ch.Conn))
	client := newProfilesTestClient(t, NewServer(service, nil), projectID)

	notPro := []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
		Property: proto.String("plan"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS.Enum(),
		Value:    proto.String("pro"),
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
	}.Build()}
	sentByNotPro := didOn("purchase", 1, nil)
	sentByNotPro.GetEvent().SetFilters(notPro)
	mostFirst := profilesv1.ProfileListSort_PROFILE_LIST_SORT_EVENT.Enum()
	for _, tc := range []struct {
		name string
		req  *profilesv1.ListRequest
		want []string
	}{
		{"a filter on the event", profilesv1.ListRequest_builder{
			EventCondition: sentByNotPro, Sort: mostFirst,
		}.Build(), []string{"p-free 2", "anon-a 1"}},
		{"a filter on the person", profilesv1.ListRequest_builder{
			EventCondition: didOn("purchase", 1, nil), Sort: mostFirst,
			FilterGroups: []*profilesv1.FilterGroup{profilesv1.FilterGroup_builder{Filters: notPro}.Build()},
		}.Build(), []string{"p-free 2", "anon-a 1"}},
		{"sorted by the trait", profilesv1.ListRequest_builder{
			EventCondition: didOn("purchase", 1, nil),
			Sort:           profilesv1.ProfileListSort_PROFILE_LIST_SORT_PROPERTY.Enum(),
			SortProperty:   sortProperty("plan", commonv1.PropertySource_PROPERTY_SOURCE_PROFILE),
		}.Build(), []string{"p-pro 1", "p-free 2", "anon-a 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, page := range receiveListPages(t, ctx, client, tc.req) {
				for _, p := range page.GetProfiles() {
					got = append(got, fmt.Sprintf("%s %d", p.GetId(), p.GetEventSummary().GetCount()))
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("listed %v, want %v", got, tc.want)
			}
		})
	}
}

// The people behind a chart that is filtered by where sessions began are those who did its event in such a session. Their
// other sessions don't count, and a filter on the event itself stands beside it.
func TestList_ByEventOfSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()
	var events []testutil.Event
	for _, visit := range []struct {
		person     string
		start      time.Duration // from the start of eventDay
		from, last string
		amounts    []string
	}{
		{"anon-a", -10 * time.Minute, "/ad", "/bye", []string{"10", "20"}}, // from the evening before
		{"anon-a", 10 * time.Hour, "/home", "/bye", []string{"5"}},
		{"anon-b", 11 * time.Hour, "/home", "/ad", []string{"40"}},
		{"anon-c", 12 * time.Hour, "/ad", "/home", []string{"20"}},
	} {
		session := uuid.NewString()
		add := func(kind, path, amount string, after time.Duration) {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: visit.person, Kind: kind, SessionID: session,
				Auto: map[string]string{"$pathname": path}, Custom: map[string]string{"amount": amount}, OccurTime: eventDay.Add(visit.start + after),
			})
		}
		add("page_view", visit.from, "", 0)
		for i, amount := range visit.amounts {
			add("purchase", "/checkout", amount, time.Duration(20+i)*time.Minute)
		}
		add("page_view", visit.last, "", 30*time.Minute)
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	service := coreprofiles.NewService(nil, ch.Conn).WithLimitedReader(insights.NewExecutor(ch.Conn))
	client := newProfilesTestClient(t, NewServer(service, nil), projectID)

	by := func(source commonv1.PropertySource, property, value string) *commonv1.PropertyFilter {
		return commonv1.PropertyFilter_builder{
			Property: proto.String(property), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(value), Source: source.Enum(),
		}.Build()
	}
	twenty := by(commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM, "amount", "20")
	fromAd := by(commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY, "$pathname", "/ad")
	endedOnBye := by(commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT, "$pathname", "/bye")
	for _, tc := range []struct {
		name   string
		own    []*commonv1.PropertyFilter
		beside []*commonv1.PropertyFilter
		want   []string
	}{
		{"all", nil, nil, []string{"anon-a 3", "anon-b 1", "anon-c 1"}},
		{"from a page", nil, []*commonv1.PropertyFilter{fromAd}, []string{"anon-a 2", "anon-c 1"}},
		{"to a page", nil, []*commonv1.PropertyFilter{endedOnBye}, []string{"anon-a 3"}},
		{"from one page to another", nil, []*commonv1.PropertyFilter{fromAd, endedOnBye}, []string{"anon-a 2"}},
		{"by the event beside it", nil, []*commonv1.PropertyFilter{twenty}, []string{"anon-a 1", "anon-c 1"}},
		{"from a page, by the event's own filter", []*commonv1.PropertyFilter{twenty}, []*commonv1.PropertyFilter{fromAd}, []string{"anon-a 1", "anon-c 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			did := didOn("purchase", 1, nil)
			did.GetEvent().SetFilters(tc.own)
			did.SetPropertyFilters(tc.beside)
			var got []string
			for _, page := range receiveListPages(t, ctx, client, profilesv1.ListRequest_builder{EventCondition: did}.Build()) {
				for _, p := range page.GetProfiles() {
					got = append(got, fmt.Sprintf("%s %d", p.GetId(), p.GetEventSummary().GetCount()))
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("listed %v, want %v", got, tc.want)
			}
		})
	}
}

// A token goes on in one list of people by event. Another event, other dates or
// another measure make another list, in which it would skip or repeat people,
// so the handler refuses it under every sort, before it reads anything.
func TestList_RejectsTokenFromAnotherEvent(t *testing.T) {
	purchases := didOn("purchase", 7, nil)
	ofSessionsFrom := func(path string) *profilesv1.ProfileListEventCondition {
		did := didOn("purchase", 7, nil)
		did.SetPropertyFilters([]*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("$pathname"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(path),
			Source: commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY.Enum(),
		}.Build()})
		return did
	}
	for _, tc := range []struct {
		name         string
		issued, sent *profilesv1.ProfileListEventCondition
	}{
		{"another event", purchases, didOn("refund", 7, nil)},
		{"other dates", purchases, didOn("purchase", 8, nil)},
		{"a measure", purchases, didOn("purchase", 7, sumOf("amount"))},
		{"another measure", didOn("purchase", 7, sumOf("amount")), didOn("purchase", 7, sumOf("tax"))},
		{"another page that sessions began on", ofSessionsFrom("/ad"), ofSessionsFrom("/home")},
		{"any page that sessions began on", ofSessionsFrom("/ad"), purchases},
		{"no event any more", purchases, nil},
		{"no event before", nil, purchases},
	} {
		t.Run(tc.name, func(t *testing.T) {
			digest, err := conditionDigest(profilesv1.ListRequest_builder{EventCondition: tc.issued}.Build())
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

			s := NewServer(coreprofiles.NewService(nil, nil), nil)
			err = s.List(authCtx("proj_1"), connect.NewRequest(profilesv1.ListRequest_builder{
				PageToken: proto.String(token), EventCondition: tc.sent,
			}.Build()), nil)
			wantRefused(t, err, connect.CodeInvalidArgument, apperr.ReasonInvalidPageToken)
		})
	}
}

// failingReader is a reader whose queries all fail with err.
type failingReader struct{ err error }

func (r failingReader) EachRow(context.Context, string, string, string, []any, func(driver.Rows) error) error {
	return r.err
}

// A list by event is as heavy as an insight, so it runs through the limited
// reader, and says which limit it hit.
func TestList_EventPastItsLimit(t *testing.T) {
	tooSlow := &insights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW, Message: "It ran too long."}
	s := NewServer(coreprofiles.NewService(nil, &countingConn{}).WithLimitedReader(failingReader{tooSlow}), nil)
	err := s.List(authCtx("proj_1"), connect.NewRequest(profilesv1.ListRequest_builder{
		EventCondition: didOn("purchase", 7, nil),
	}.Build()), nil)
	if got := wantRefused(t, err, connect.CodeResourceExhausted, "QUERY_TOO_SLOW"); got != tooSlow.Message {
		t.Errorf("message = %q, want %q", got, tooSlow.Message)
	}
}

// The proto rules refuse a number compared with text before the handler runs. A
// caller without them gets the reason a filter on the person has, and no list.
func TestList_RejectsEventFilter(t *testing.T) {
	did := didOn("purchase", 7, nil)
	did.GetEvent().SetFilters([]*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
		Property: proto.String("amount"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_GT.Enum(),
		Value:    proto.String("many"),
	}.Build()})
	s := NewServer(coreprofiles.NewService(nil, nil), nil)
	err := s.List(authCtx("proj_1"), connect.NewRequest(profilesv1.ListRequest_builder{EventCondition: did}.Build()), nil)
	wantRefused(t, err, connect.CodeInvalidArgument, apperr.ReasonInvalidProfileFilter)
}

// ClickHouse parses no query over 256 KiB, and a query holds its filters' values.
// So a list by event larger than that is refused as an insight's spec is, whether
// the values are the event's or the people's.
func TestList_RejectsOversizedEventList(t *testing.T) {
	oversized := insightstest.OverMaxSize().GetEvents()[0].GetEvent()
	onEvent := didOn("view", 7, nil)
	onEvent.SetEvent(oversized)
	for name, req := range map[string]*profilesv1.ListRequest{
		"on the event": profilesv1.ListRequest_builder{EventCondition: onEvent}.Build(),
		"on the people": profilesv1.ListRequest_builder{
			EventCondition: didOn("view", 7, nil),
			FilterGroups:   []*profilesv1.FilterGroup{profilesv1.FilterGroup_builder{Filters: oversized.GetFilters()}.Build()},
		}.Build(),
	} {
		t.Run(name, func(t *testing.T) {
			s := NewServer(coreprofiles.NewService(nil, nil), nil)
			err := s.List(authCtx("proj_1"), connect.NewRequest(req), nil)
			got := wantRefused(t, err, connect.CodeInvalidArgument, apperr.ReasonInvalidProfileFilter)
			if !strings.Contains(got, "256 KiB") {
				t.Errorf("message = %q, want the size named", got)
			}
		})
	}
}

// wantRefused checks the code and the reason a call was refused with, and
// returns the refusal's message.
func wantRefused(t *testing.T, err error, code connect.Code, reason apperr.Reason) string {
	t.Helper()
	refused, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		t.Errorf("err = %v (%T), want %s", err, err, reason)
		return ""
	}
	if refused.Code() != code || refused.Reason() != reason {
		t.Errorf("refused with %v %s, want %v %s", refused.Code(), refused.Reason(), code, reason)
	}
	return refused.Message()
}
