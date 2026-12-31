package profiles

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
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
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func flowOf(flow insightsv1.UserFlowQuery_builder) *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(), UserFlow: flow.Build()}.Build()
}

func stepAt(depth int32, label string) *profilesv1.ProfileListPathCondition_Node {
	return profilesv1.ProfileListPathCondition_Node_builder{Depth: proto.Int32(depth), Label: proto.String(label)}.Build()
}

func roleAt(depth int32, role insightsv1.UserFlowNode_Role) *profilesv1.ProfileListPathCondition_Node {
	return profilesv1.ProfileListPathCondition_Node_builder{Depth: proto.Int32(depth), Role: role.Enum()}.Build()
}

// calledOthers is a step whose name really is that of the rarer steps together.
func calledOthers(depth int32) *profilesv1.ProfileListPathCondition_Node {
	node := stepAt(depth, "$others")
	node.SetIsOthers(false)
	return node
}

// onPathOf asks for the people at c's place on a flow's chart, on eventDay.
func onPathOf(spec *insightsv1.InsightQuerySpec, c profilesv1.ProfileListPathCondition_builder) *profilesv1.ListRequest {
	c.Spec = spec
	c.TimeRange = commonv1.TimeRange_builder{From: timestamppb.New(eventDay), To: timestamppb.New(eventDay.AddDate(0, 0, 1))}.Build()
	return profilesv1.ListRequest_builder{PathCondition: c.Build()}.Build()
}

// TestList_ByPath pins a list by path through the endpoint. The first message says how many people the chart has there, also
// when there is nobody to list, or a client couldn't tell this answer from an old server's. The others don't.
func TestList_ByPath(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()
	var events []testutil.Event
	did := func(distinctID string, bot map[string]string, kinds ...string) {
		for _, kind := range kinds {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID, Kind: kind, SessionID: uuid.NewString(),
				Auto: bot, OccurTime: eventDay.Add(time.Duration(len(events)) * time.Minute),
			})
		}
	}
	did("anon-a", nil, "checkout", "coupon", "purchase")
	did("anon-b", nil, "checkout", "coupon")
	did("anon-c", nil, "checkout")
	did("anon-d", nil, "checkout", "purchase")
	did("cookieless-e", nil, "checkout", "help")
	did("anon-bot", map[string]string{"$bot": "true"}, "checkout", "coupon")
	did("anon-f", nil, "signup", "$others", "trial")
	did("anon-g", nil, "visit", "signup", "$others", "trial")
	did("anon-h", nil, "signup", "help", "trial")
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	executor := insights.NewExecutor(ch.Conn)
	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn).WithLimitedReader(executor),
		insights.NewService(executor, insightstest.NoRedis())), projectID)

	kind := func(name string) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String(name)}.Build()
	}
	after := flowOf(insightsv1.UserFlowQuery_builder{After: kind("checkout")})
	before := flowOf(insightsv1.UserFlowQuery_builder{Before: kind("purchase"), MaxHops: proto.Int32(3)})
	toTrial := flowOf(insightsv1.UserFlowQuery_builder{Before: kind("trial"), MaxHops: proto.Int32(3)})
	gotThere := flowOf(insightsv1.UserFlowQuery_builder{After: kind("checkout"), Before: kind("purchase")})
	didNot := flowOf(insightsv1.UserFlowQuery_builder{After: kind("checkout"), Before: kind("purchase"), DidNotArrive: proto.Bool(true)})
	cookieless, bots := proto.CloneOf(after), proto.CloneOf(after)
	cookieless.SetIncludeCookieless(true)
	bots.SetIncludeBots(true)
	picked := insightsv1.UserFlowNode_ROLE_PICKED
	type at = profilesv1.ProfileListPathCondition_builder
	inPages := onPathOf(after, at{Node: roleAt(0, picked)})
	inPages.SetPageSize(3)
	for _, tc := range []struct {
		name string
		req  *profilesv1.ListRequest
		want []string
	}{
		{"everybody, in pages", inPages, []string{"4 without 0 0 0, anon-d, anon-c, anon-b", "-, anon-a"}},
		{"a step", onPathOf(after, at{Node: stepAt(1, "coupon")}), []string{"2 without 0 0 0, anon-b, anon-a"}},
		{"and the next one", onPathOf(after, at{Node: stepAt(1, "coupon"), NextNode: stepAt(2, "purchase")}), []string{"1 without 0 0 0, anon-a"}},
		{"nothing after it", onPathOf(after, at{Node: stepAt(1, "coupon"), Ended: proto.Bool(true)}), []string{"1 without 0 0 0, anon-b"}},
		{"before an event", onPathOf(before, at{Node: stepAt(2, "coupon"), NextNode: roleAt(3, picked)}), []string{"1 without 0 0 0, anon-a"}},
		{"a step called $others", onPathOf(toTrial, at{Node: calledOthers(2)}), []string{"2 without 0 0 0, anon-g, anon-f"}},
		{"began there and went on", onPathOf(toTrial, at{Node: stepAt(1, "signup"), NextNode: calledOthers(2), Ended: proto.Bool(true)}), []string{"1 without 0 0 0, anon-f"}},
		{"who got there", onPathOf(gotThere, at{Node: roleAt(0, picked)}), []string{"2 without 0 0 0, anon-d, anon-a"}},
		{"who didn't", onPathOf(didNot, at{Node: roleAt(0, picked)}), []string{"2 without 0 0 0, anon-c, anon-b"}},
		{"nobody to list", onPathOf(cookieless, at{Node: stepAt(1, "help")}), []string{"1 without 1 0 0"}},
		{"nobody at all", onPathOf(after, at{Node: stepAt(1, "refund")}), []string{"0 without 0 0 0"}},
		{"the flow's bots", onPathOf(bots, at{Node: stepAt(1, "coupon")}), []string{"3 without 0 0 0, anon-bot, anon-b, anon-a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := protovalidate.Validate(tc.req); err != nil {
				t.Fatalf("the server takes no such request: %v", err)
			}
			var got []string
			for {
				pages := receiveListPages(t, ctx, client, tc.req)
				if len(pages) == 0 {
					t.Fatalf("sent %q and then nothing, want %q", got, tc.want)
				}
				for _, page := range pages {
					says := []string{"-"}
					if c := page.GetPathCounts(); c != nil {
						says[0] = fmt.Sprintf("%d without %d %d %d", c.GetPersonCount(), c.GetCookielessPersonCount(), c.GetCrawlerPersonCount(), c.GetDeletedPersonCount())
					}
					for _, p := range page.GetProfiles() {
						says = append(says, p.GetId())
					}
					if page.HasFunnelCounts() {
						says = append(says, "and a funnel's counts")
					}
					got = append(got, strings.Join(says, ", "))
				}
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
}

// A token goes on in one list of a path's people, and is refused for any other.
func TestList_RejectsTokenFromAnotherPath(t *testing.T) {
	signup := commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()
	after := flowOf(insightsv1.UserFlowQuery_builder{After: signup})
	type at = profilesv1.ProfileListPathCondition_builder
	issued := onPathOf(after, at{Node: stepAt(1, "refund")})
	otherDates := proto.CloneOf(issued)
	otherDates.GetPathCondition().GetTimeRange().SetTo(timestamppb.New(eventDay.AddDate(0, 0, 2)))
	for name, sent := range map[string]*profilesv1.ListRequest{
		"another step":     onPathOf(after, at{Node: stepAt(1, "coupon")}),
		"another column":   onPathOf(after, at{Node: stepAt(2, "refund")}),
		"a band":           onPathOf(after, at{Node: stepAt(1, "refund"), NextNode: stepAt(2, "coupon")}),
		"nothing after it": onPathOf(after, at{Node: stepAt(1, "refund"), Ended: proto.Bool(true)}),
		"other dates":      otherDates,
		"another flow":     onPathOf(flowOf(insightsv1.UserFlowQuery_builder{Before: signup}), at{Node: stepAt(1, "refund")}),
		"a funnel":         profilesv1.ListRequest_builder{FunnelCondition: inFunnelOn(1, 1, nil)}.Build(),
		"no path any more": {},
	} {
		t.Run(name, func(t *testing.T) {
			digest, err := conditionDigest(issued)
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
			sent = proto.CloneOf(sent)
			sent.SetPageToken(token)
			err = NewServer(coreprofiles.NewService(nil, nil), nil).List(authCtx("proj_1"), connect.NewRequest(sent), nil)
			wantRefused(t, err, connect.CodeInvalidArgument, apperr.ReasonInvalidPageToken)
		})
	}
}

// A list by path has the limits of a list by event. A filter that no chart takes, and a column that the chart doesn't have,
// are refused.
func TestList_PathRefused(t *testing.T) {
	tooSlow := &insights.LimitError{Reason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW, Message: "It ran too long."}
	signup := func(filters ...*commonv1.PropertyFilter) *insightsv1.InsightQuerySpec {
		return flowOf(insightsv1.UserFlowQuery_builder{After: commonv1.EventFilter_builder{Kind: proto.String("signup"), Filters: filters}.Build()})
	}
	oversized := insightstest.OverMaxSize().GetEvents()[0].GetEvent().GetFilters()[0]
	for _, tc := range []struct {
		name   string
		spec   *insightsv1.InsightQuerySpec
		depth  int32
		code   connect.Code
		reason apperr.Reason
		says   string
	}{
		{"past its limit", signup(), 1, connect.CodeResourceExhausted, "QUERY_TOO_SLOW", tooSlow.Message},
		{"larger than ClickHouse parses", signup(oversized), 1, connect.CodeInvalidArgument, apperr.ReasonInvalidProfileFilter, "256 KiB"},
		{"a number compared with text", signup(commonv1.PropertyFilter_builder{
			Property: proto.String("amount"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_GT.Enum(), Value: proto.String("many"),
		}.Build()), 1, connect.CodeInvalidArgument, apperr.ReasonInvalidProfileFilter, "invalid path_condition"},
		{"a column past the chart", signup(), 6, connect.CodeInvalidArgument, apperr.ReasonInvalidProfileFilter, "invalid path_condition"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := coreprofiles.NewService(nil, &countingConn{}).WithLimitedReader(failingReader{tooSlow})
			req := onPathOf(tc.spec, profilesv1.ProfileListPathCondition_builder{Node: stepAt(tc.depth, "refund")})
			server := NewServer(service, insights.NewService(insights.NewExecutor(&countingConn{}), insightstest.NoRedis()))
			err := server.List(authCtx("proj_1"), connect.NewRequest(req), nil)
			if got := wantRefused(t, err, tc.code, tc.reason); !strings.Contains(got, tc.says) {
				t.Errorf("message = %q, want %q in it", got, tc.says)
			}
		})
	}
}
