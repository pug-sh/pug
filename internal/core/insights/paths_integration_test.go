package insights_test

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// The paths below are asked for from 2 to 16 March 2026, on 20 March. Their times count from ten o'clock on 4 March, so
// the dates begin at -58h and end at 278h.
var pathsNow = utc(3, 20, 0, 0)

func start(after time.Duration) time.Time { return utc(3, 4, 10, 0).Add(after) }

type flowQuery = insightsv1.UserFlowQuery_builder

func pathsReq(flow flowQuery) *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec:      insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(), UserFlow: flow.Build()}.Build(),
		TimeRange: statsRange(utc(3, 2, 0, 0), utc(3, 16, 0, 0)),
	}.Build()
}

func askPaths(t *testing.T, e *insights.Executor, project string, req *insightsv1.QueryRequest, now time.Time) *insightsv1.UserFlowResult {
	t.Helper()
	resp, err := insights.ExecuteQuery(t.Context(), e, project, req, now)
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetUserFlow()
}

// story reads what somebody did from a line such as "signed_up 0, viewed@home 5m, bought 1h10m", each with its time. What
// follows the @ is the event's page.
func story(user, line string) []action {
	var events []action
	id := uuid.NewSHA1(uuid.Nil, []byte(user+line))
	for i, text := range strings.Split(line, ", ") {
		what, after, _ := strings.Cut(text, " ")
		offset, err := time.ParseDuration(after)
		if err != nil {
			panic(err)
		}
		binary.BigEndian.PutUint64(id[8:], uint64(i+1))
		event := action{user: user, at: start(offset), id: id.String()}
		if kind, page, ok := strings.Cut(what, "@"); ok {
			event.kind, event.props = kind, []string{"page", page}
		} else {
			event.kind = what
		}
		events = append(events, event)
	}
	return events
}

func kindIs(kind string, filters ...*commonv1.PropertyFilter) *commonv1.EventFilter {
	return funnelStep(kind, filters...).GetEvent()
}

// flowText writes an answer as its chart is read: the nodes of each column with how many people go through them, and in
// brackets how many of those did nothing else, then the bands.
func flowText(result *insightsv1.UserFlowResult) string {
	names, columns := map[string]string{}, map[int32][]string{}
	for _, node := range result.GetNodes() {
		names[node.GetId()] = fmt.Sprint(node.GetDepth(), " ", nodeText(node))
		text := fmt.Sprint(nodeText(node), " ", node.GetValue())
		if node.GetEnded() > 0 {
			text += fmt.Sprintf(" (%d)", node.GetEnded())
		}
		columns[node.GetDepth()] = append(columns[node.GetDepth()], text)
	}
	var lines []string
	for column := range int32(11) {
		if nodes := columns[column]; nodes != nil {
			lines = append(lines, fmt.Sprint(column, ": ", strings.Join(nodes, ", ")))
		}
	}
	for _, link := range result.GetLinks() {
		lines = append(lines, fmt.Sprint(names[link.GetSource()], " > ", names[link.GetTarget()], ": ", link.GetValue()))
	}
	return strings.Join(lines, "\n")
}

// nodeText is what a client can say of a node: its label, or what stands for it.
func nodeText(node *insightsv1.UserFlowNode) string {
	text := node.GetLabel()
	switch role := node.GetRole(); {
	case node.GetIsOthers():
		text = "(others)"
	case role != insightsv1.UserFlowNode_ROLE_UNSPECIFIED && role != insightsv1.UserFlowNode_ROLE_PICKED:
		text = "$" + strings.ToLower(strings.TrimPrefix(role.String(), "ROLE_"))
		if text != node.GetLabel() {
			text += " with the label " + node.GetLabel()
		}
	}
	return text
}

// pathText writes the path of the only person in an answer, such as "signed_up > viewed > bought." A dot is where they
// did nothing else, three dots where there is no column for more.
func pathText(result *insightsv1.UserFlowResult) string {
	nodes := result.GetNodes()
	if len(nodes) == 0 {
		return "nobody"
	}
	var steps []string
	for i, node := range nodes {
		if node.GetValue() != 1 || i > 0 && node.GetDepth() != nodes[i-1].GetDepth()+1 || len(result.GetLinks()) != len(nodes)-1 {
			return "more than one path:\n" + flowText(result)
		}
		steps = append(steps, nodeText(node))
	}
	path := strings.Join(steps, " > ")
	if len(nodes) > 1 && nodes[0].GetRole() != insightsv1.UserFlowNode_ROLE_PICKED && nodes[len(nodes)-1].GetRole() == insightsv1.UserFlowNode_ROLE_PICKED {
		if nodes[0].GetEnded() == 1 {
			return "." + path
		}
		return "..." + path
	}
	last := nodes[len(nodes)-1]
	switch {
	case last.GetEnded() == 1:
		return path + "."
	case last.GetRole() == insightsv1.UserFlowNode_ROLE_PICKED:
		return path
	}
	return path + "..."
}

func TestIntegration_PathsAfterAndBefore(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	signedUp, bought := kindIs("signed_up"), kindIs("bought")
	within := func(d time.Duration) *durationpb.Duration { return durationpb.New(d) }
	// pings keeps a visit going for as long as they last.
	pings := func(from, to time.Duration) string {
		var line []string
		for at := from; at < to; at += 25 * time.Minute {
			line = append(line, "ping "+at.String())
		}
		return strings.Join(line, ", ")
	}
	const day = 24 * time.Hour

	for i, tc := range []struct {
		name string
		flow flowQuery
		line string
		want string
	}{
		{"one after the other", flowQuery{After: signedUp}, "viewed -1m, signed_up 0, viewed 5m, bought 10m", "signed_up > viewed > bought."},
		{"nothing else", flowQuery{After: signedUp}, "viewed -1m, signed_up 0", "signed_up."},
		{"nobody did it", flowQuery{After: signedUp}, "viewed 0, bought 1m", "nobody"},
		{"the same in a row is one step", flowQuery{After: signedUp}, "signed_up 0, viewed 1m, viewed 2m, viewed 3m, bought 4m, viewed 5m", "signed_up > viewed > bought > viewed."},
		{"the event itself in a row", flowQuery{After: signedUp}, "signed_up 0, signed_up 1m, viewed 2m, signed_up 3m", "signed_up > viewed > signed_up."},
		{"the first of them", flowQuery{After: signedUp}, "signed_up 0, viewed 1m, signed_up 5h, bought 5h1m", "signed_up > viewed."},
		{"half an hour is the same visit", flowQuery{After: signedUp}, "signed_up 0, viewed 30m", "signed_up > viewed."},
		{"a moment longer isn't", flowQuery{After: signedUp}, "signed_up 0, viewed 30m0.001s", "signed_up."},
		{"what isn't shown keeps a visit going", flowQuery{After: signedUp, LeaveOut: []string{"ping"}}, "signed_up 0, ping 20m, viewed 45m", "signed_up > viewed."},
		{"what is out of scope too", flowQuery{After: signedUp, Scope: kindIs("", equals("page", "home"))}, "signed_up 0, viewed@faq 20m, viewed@home 45m", "signed_up > viewed."},
		{"left out between two of the same", flowQuery{After: signedUp, LeaveOut: []string{"ping"}}, "signed_up 0, viewed 1m, ping 2m, viewed 3m", "signed_up > viewed."},
		{"the event itself can't be left out", flowQuery{After: signedUp, LeaveOut: []string{"signed_up"}}, "signed_up 0, viewed 1m, signed_up 2m, bought 3m", "signed_up > viewed > bought."},
		{"a visit of a day", flowQuery{After: signedUp, LeaveOut: []string{"ping"}}, "signed_up 0, " + pings(0, day) + ", viewed 24h", "signed_up > viewed."},
		{"is as long as one gets", flowQuery{After: signedUp, LeaveOut: []string{"ping"}}, "signed_up 0, " + pings(0, day) + ", viewed 24h0m0.001s", "signed_up."},
		{"in the first moment of the dates", flowQuery{After: signedUp}, "signed_up -58h, viewed -57h59m", "signed_up > viewed."},
		{"a moment too early", flowQuery{After: signedUp}, "signed_up -58h0m0.001s, viewed -57h59m", "nobody"},
		{"in the last moment, with a step after it", flowQuery{After: signedUp}, "signed_up 277h59m59.999s, viewed 278h10m", "signed_up > viewed."},
		{"a moment too late", flowQuery{After: signedUp}, "signed_up 278h, viewed 278h10m", "nobody"},
		{"as many steps as there are columns", flowQuery{After: signedUp, MaxHops: proto.Int32(2)}, "signed_up 0, viewed 1m, bought 2m", "signed_up > viewed > bought."},
		{"more than that", flowQuery{After: signedUp, MaxHops: proto.Int32(2)}, "signed_up 0, viewed 1m, bought 2m, viewed 3m", "signed_up > viewed > bought..."},
		{"an event with a filter", flowQuery{After: kindIs("viewed", equals("page", "pricing"))}, "viewed@home 0, viewed@pricing 1m, bought 2m", "viewed > bought."},
		{"an event of any kind", flowQuery{After: kindIs("", equals("page", "pricing"))}, "viewed@home 0, clicked@pricing 1m, bought 2m", " > bought."},

		{"within an hour", flowQuery{After: signedUp, Within: within(time.Hour)}, "signed_up 0, viewed 20m, bought 1h, viewed 1h1m", "signed_up > viewed > $came_back_later > bought."},
		{"a moment longer", flowQuery{After: signedUp, Within: within(time.Hour)}, "signed_up 0, viewed 20m, bought 1h0m0.001s", "signed_up > viewed."},
		{"half an hour isn't coming back", flowQuery{After: signedUp, Within: within(day)}, "signed_up 0, viewed 30m, bought 1h0m0.001s", "signed_up > viewed > $came_back_later > bought."},
		{"back twice with nothing to show in between", flowQuery{After: signedUp, Within: within(day), LeaveOut: []string{"ping"}}, "signed_up 0, ping 2h, viewed 5h", "signed_up > $came_back_later > viewed."},
		{"back with nothing to show", flowQuery{After: signedUp, Within: within(day), LeaveOut: []string{"ping"}}, "signed_up 0, viewed 1m, ping 2h", "signed_up > viewed > $came_back_later."},
		{"back for the event itself", flowQuery{After: signedUp, Within: within(day)}, "signed_up 0, signed_up 1m, signed_up 2h", "signed_up > $came_back_later > signed_up."},
		{"back for the same step", flowQuery{After: signedUp, Within: within(day)}, "signed_up 0, viewed 1m, viewed 2h", "signed_up > viewed > $came_back_later > viewed."},
		{"past the last day", flowQuery{After: signedUp, Within: within(3 * day)}, "signed_up 277h, viewed 340h", "signed_up > $came_back_later > viewed."},

		{"what led to it", flowQuery{Before: bought}, "viewed 0, added 5m, bought 10m, viewed 11m", ".viewed > added > bought"},
		{"nothing before it", flowQuery{Before: bought}, "bought 0, viewed 1m", "bought."},
		{"up to the first of them", flowQuery{Before: bought}, "viewed 0, bought 1m, added 2m, bought 3m", ".viewed > bought"},
		{"the same in a row before it", flowQuery{Before: bought}, "viewed 0, viewed 1m, added 2m, bought 3m", ".viewed > added > bought"},
		{"up to one of two that count", flowQuery{Before: kindIs("bought", equals("page", "app"))}, "viewed 0, bought@web 1m, bought@app 2m", ".viewed > bought"},
		{"from the start of the visit", flowQuery{Before: bought}, "viewed 0, added 30m0.001s, bought 1h0m0.001s", ".added > bought"},
		{"before the first day", flowQuery{Before: bought}, "viewed -58h10m, bought -58h", ".viewed > bought"},
		{"but bought in the dates", flowQuery{Before: bought}, "viewed -58h10m, bought -58h1m", "nobody"},
		{"the last steps, not the first", flowQuery{Before: bought, MaxHops: proto.Int32(2)}, "viewed 0, added 1m, paid 2m, bought 3m", "...added > paid > bought"},
		{"as many steps before it as there are columns", flowQuery{Before: bought, MaxHops: proto.Int32(2)}, "added 1m, paid 2m, bought 3m", ".added > paid > bought"},
		{"within an hour before it", flowQuery{Before: bought, Within: within(time.Hour)}, "viewed -1m, viewed 0, added 40m, bought 1h", ".viewed > $came_back_later > added > bought"},
		{"no longer than that", flowQuery{Before: bought, Within: within(time.Hour)}, "viewed -0.001s, added 40m, bought 1h", ".added > bought"},

		// notification_received and payment_failed are passive, so they are on a path only where it is about them.
		{"a passive event", flowQuery{After: signedUp}, "signed_up 0, notification_received 1m, viewed 2m", "signed_up > viewed."},
		{"one doesn't keep a visit going", flowQuery{After: signedUp}, "signed_up 0, notification_received 20m, viewed 45m", "signed_up."},
		{"after one, without the others", flowQuery{After: kindIs("notification_received")}, "viewed 0, notification_received 1m, payment_failed 2m, viewed 3m, notification_received 4m, bought 5m", "notification_received > viewed > notification_received > bought."},
		{"what led to one", flowQuery{Before: kindIs("payment_failed")}, "viewed 0, notification_received 1m, bought 2m, payment_failed 3m", ".viewed > bought > payment_failed"},
		{"one in scope", flowQuery{After: signedUp, Scope: kindIs("notification_received")}, "signed_up 0, notification_received 1m, payment_failed 2m, viewed 3m", "signed_up > notification_received."},
		{"an active event of any kind", flowQuery{After: kindIs("", equals("page", "home"))}, "notification_received@home 0, viewed@home 1m, bought 2m", " > bought."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("acme-%d", i)
			insertActions(t, ch.Conn, project, story("ann", tc.line)...)
			result := askPaths(t, e, project, pathsReq(tc.flow), pathsNow)
			if got := pathText(result); got != tc.want {
				t.Errorf("did  %s\ngot  %s\nwant %s", tc.line, got, tc.want)
			}
			if want := int64(min(1, len(result.GetNodes()))); !result.HasTotal() || result.GetTotal() != want {
				t.Errorf("total is %d (set: %t), want %d", result.GetTotal(), result.HasTotal(), want)
			}
		})
	}
}

// Without an event to start or end at, a path is what one session began with.
func TestIntegration_PathsOfSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	byPage := insightsv1.UserFlowQuery_NODE_KIND_PROPERTY.Enum()
	for i, tc := range []struct {
		name string
		flow flowQuery
		line string
		want string
	}{
		{"one after the other", flowQuery{}, "viewed 0, added 5m, bought 10m", "viewed > added > bought."},
		{"nothing else", flowQuery{}, "viewed 0", "viewed."},
		{"the same in a row is one step", flowQuery{}, "viewed 0, viewed 1m, added 2m, viewed 3m", "viewed > added > viewed."},
		{"as many steps as there are columns", flowQuery{MaxHops: proto.Int32(2)}, "viewed 0, added 1m, bought 2m", "viewed > added > bought."},
		{"more than that", flowQuery{MaxHops: proto.Int32(2)}, "viewed 0, added 1m, bought 2m, viewed 3m", "viewed > added > bought..."},
		{"however long it takes", flowQuery{}, "viewed 0, bought 30h", "viewed > bought."},
		{"from the first day on", flowQuery{}, "viewed -58h0m0.001s, added -58h, bought -57h", "added > bought."},
		{"until the last one", flowQuery{}, "viewed 277h, added 277h59m59.999s, bought 278h", "viewed > added."},
		{"not all steps", flowQuery{LeaveOut: []string{"ping"}}, "ping 0, viewed 1m, ping 2m, viewed 3m, bought 4m", "viewed > bought."},
		{"none that is shown", flowQuery{LeaveOut: []string{"ping"}}, "ping 0, ping 1m", "nobody"},
		{"some events only", flowQuery{Scope: kindIs("", equals("page", "home"))}, "viewed@home 0, added@faq 1m, bought@home 2m", "viewed > bought."},
		{"by page", flowQuery{NodeKind: byPage, NodeProperty: proto.String("page")}, "viewed@home 0, added 1m, bought@home 2m, viewed@faq 3m", "home > faq."},
		{"passive events are no steps", flowQuery{}, "notification_received 0, viewed 1m, payment_failed 2m, bought 3m", "viewed > bought."},
		{"and no session of their own", flowQuery{}, "notification_received 0, payment_failed 1m", "nobody"},
		{"some passive events only", flowQuery{Scope: kindIs("notification_received")}, "viewed 0, notification_received 1m, payment_failed 2m", "notification_received."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("acme-%d", i)
			insertActions(t, ch.Conn, project, inSession("a", story("ann", tc.line))...)
			result := askPaths(t, e, project, pathsReq(tc.flow), pathsNow)
			if got := pathText(result); got != tc.want {
				t.Errorf("did  %s\ngot  %s\nwant %s", tc.line, got, tc.want)
			}
			if want := int64(min(1, len(result.GetNodes()))); !result.HasTotal() || result.GetTotal() != want {
				t.Errorf("total is %d (set: %t), want %d", result.GetTotal(), result.HasTotal(), want)
			}
			if result.HasArrived() || result.HasPending() || result.HasFinalTime() {
				t.Error("a session has nowhere to arrive and nothing to wait for")
			}
		})
	}

	// The chart's filters are about each event, not about the session or what it began with.
	insertActions(t, ch.Conn, "acme-filtered", inSession("a", story("ann", "asked 0, viewed@home 1m, added@faq 2m, bought@home 3m"))...)
	req := pathsReq(flowQuery{})
	req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{equals("page", "home")}}.Build()})
	if got, want := pathText(askPaths(t, e, "acme-filtered", req, pathsNow)), "viewed > bought."; got != want {
		t.Errorf("only events on the home page: got %s, want %s", got, want)
	}
}

// inSession puts events in the session of this name.
func inSession(name string, events []action) []action {
	for i := range events {
		events[i].session = name
	}
	return events
}

func TestIntegration_PathsCountSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	crawled := inSession("ivy's", story("ivy", "viewed 0, bought 2m"))
	crawled[1].props = []string{"$bot", "true"}
	insertActions(t, ch.Conn, "acme", slices.Concat(
		inSession("ann's first", story("ann", "viewed 0, viewed 1m, bought 2m")),
		inSession("ann's second", story("ann", "viewed 5h, asked 5h1m")),
		inSession("shared", story("bob", "viewed 0")), inSession("shared", story("cyd", "bought 1m")), // one session of two people
		inSession("dan's", story("dan", "viewed 0")),
		inSession("eve's", story("eve", "asked 0")),
		inSession("today's", story(cookieless.IDPrefix+"today", "viewed 0, bought 1m")),
		crawled,
	)...)
	for _, id := range []string{uuid.NewString(), uuid.NewString()} { // a server that names no session
		if err := insertSessionEvent(t.Context(), ch.Conn, "acme", id, "viewed", "ann", uuid.Nil.String(), start(0), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	result := askPaths(t, e, "acme", pathsReq(flowQuery{}), pathsNow)
	want := `0: viewed 4 (1), asked 1 (1)
1: bought 2 (2), asked 1 (1)
0 viewed > 1 bought: 2
0 viewed > 1 asked: 1`
	if got := flowText(result); got != want {
		t.Errorf("got\n%s\n\nwant\n%s", got, want)
	}
	if result.GetTotal() != 5 {
		t.Errorf("total is %d, want 5", result.GetTotal())
	}
}

// One event of a bot takes its session out, even one that is no step itself. What the chart isn't about doesn't.
func TestIntegration_PathsWithoutSessionsOfBots(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	crawled := inSession("ivy's", story("ivy", "viewed@home 0, ping 1m, bought@home 2m"))
	crawled[1].props = []string{"$bot", "true"}
	insertActions(t, ch.Conn, "acme", slices.Concat(inSession("ann's", story("ann", "viewed@home 0, bought@home 1m")), crawled)...)

	const bought = "0: viewed %[1]d\n1: bought %[1]d (%[1]d)\n0 viewed > 1 bought: %[1]d"
	atHome := []*commonv1.PropertyFilter{equals("page", "home")}
	for _, tc := range []struct {
		name     string
		flow     flowQuery
		filters  []*commonv1.PropertyFilter
		want     string
		sessions int
	}{
		{"without a name", flowQuery{NodeKind: insightsv1.UserFlowQuery_NODE_KIND_PROPERTY.Enum(), NodeProperty: proto.String("page")}, nil, "0: home %[1]d (%[1]d)", 1},
		{"left out", flowQuery{LeaveOut: []string{"ping"}}, nil, bought, 1},
		{"out of scope", flowQuery{Scope: kindIs("", atHome...)}, nil, bought, 2},
		{"filtered out", flowQuery{}, atHome, bought, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := pathsReq(tc.flow)
			if tc.filters != nil {
				req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: tc.filters}.Build()})
			}
			for _, bots := range []bool{false, true} {
				sessions := tc.sessions
				if bots {
					sessions = 2
				}
				req.GetSpec().SetIncludeBots(bots)
				result := askPaths(t, e, "acme", req, pathsNow)
				if got, want := flowText(result), fmt.Sprintf(tc.want, sessions); got != want || result.GetTotal() != int64(sessions) {
					t.Errorf("bots: %t\ngot %d sessions\n%s\n\nwant\n%s", bots, result.GetTotal(), got, want)
				}
			}
		})
	}

	// A passive event is no step, and still says that a bot is at work.
	crawled = inSession("zoe's", story("zoe", "viewed 0, notification_received 1m, bought 2m"))
	crawled[1].props = []string{"$bot", "true"}
	insertActions(t, ch.Conn, "acme-passive", slices.Concat(inSession("ann's", story("ann", "viewed 0, bought 1m")), crawled)...)
	for bots, sessions := range map[bool]int{false: 1, true: 2} {
		req := pathsReq(flowQuery{})
		req.GetSpec().SetIncludeBots(bots)
		if got, want := flowText(askPaths(t, e, "acme-passive", req, pathsNow)), fmt.Sprintf(bought, sessions); got != want {
			t.Errorf("a bot's passive event, bots: %t\ngot\n%s\n\nwant\n%s", bots, got, want)
		}
	}
}

func TestIntegration_PathsCountPeople(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	knowAs(t, ch, "acme", "eve", "visitor-1")
	insertActions(t, ch.Conn, "acme", slices.Concat(
		story("ann", "viewed 0, signed_up 1m, viewed 2m, bought 3m"),
		story("bob", "signed_up 0, viewed 1m, signed_up 5h, bought 5h1m"),
		story("cyd", "signed_up 0, asked 1m, bought 2m"),
		story("dan", "viewed 0, signed_up 1m"),
		story("visitor-1", "asked 0, signed_up 1m"), story("eve", "viewed 2m, bought 3m"), // one person
		story(cookieless.IDPrefix+"today", "signed_up 0, viewed 1m"),
	)...)
	for _, tc := range []struct {
		name  string
		flow  flowQuery
		total int64
		want  string
	}{
		{"after", flowQuery{After: kindIs("signed_up")}, 5, `
0: signed_up 5 (1)
1: viewed 3 (1), asked 1
2: bought 3 (3)
0 signed_up > 1 viewed: 3
1 viewed > 2 bought: 2
0 signed_up > 1 asked: 1
1 asked > 2 bought: 1`},
		{"before", flowQuery{Before: kindIs("bought"), MaxHops: proto.Int32(2)}, 4, `
0: signed_up 3 (1)
1: viewed 2, asked 1, signed_up 1 (1)
2: bought 4
1 viewed > 2 bought: 2
0 signed_up > 1 viewed: 2
1 asked > 2 bought: 1
1 signed_up > 2 bought: 1
0 signed_up > 1 asked: 1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := askPaths(t, e, "acme", pathsReq(tc.flow), pathsNow)
			if got, want := flowText(result), strings.TrimPrefix(tc.want, "\n"); got != want {
				t.Errorf("got\n%s\n\nwant\n%s", got, want)
			}
			if result.GetTotal() != tc.total {
				t.Errorf("total is %d, want %d", result.GetTotal(), tc.total)
			}
			if result.HasArrived() {
				t.Error("one event has nowhere to arrive")
			}
		})
	}
}

// The filters of the chart are about the event that paths start or end at. Bots and people of no name have no paths.
func TestIntegration_WhoseAndWhichPaths(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	with := func(events []action, props ...string) []action {
		for i := range events {
			events[i].props = append(events[i].props, props...)
		}
		return events
	}
	insertActions(t, ch.Conn, "acme", slices.Concat(
		with(story("ann", "signed_up 0"), "plan", "pro"), story("ann", "viewed 1m, bought 2m"),
		with(story("bob", "signed_up 0"), "plan", "free"), with(story("bob", "asked 1m"), "plan", "pro"),
		with(story("a crawler", "signed_up 0, crawled 1m"), "plan", "pro", "$bot", "true"),
		with(story(cookieless.IDPrefix+"today", "signed_up 0, read 1m"), "plan", "pro"),
	)...)
	ask := func(change func(*insightsv1.InsightQuerySpec)) string {
		req := pathsReq(flowQuery{After: kindIs("signed_up")})
		req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{equals("plan", "pro")}}.Build()})
		change(req.GetSpec())
		return pathText(askPaths(t, e, "acme", req, pathsNow))
	}
	if got, want := ask(func(*insightsv1.InsightQuerySpec) {}), "signed_up > viewed > bought."; got != want {
		t.Errorf("those who signed up for pro\ngot  %s\nwant %s", got, want)
	}
	onlyBots := func(s *insightsv1.InsightQuerySpec) {
		s.SetIncludeBots(true)
		s.GetFilterGroups()[0].SetFilters(append(s.GetFilterGroups()[0].GetFilters(), equals("$bot", "true")))
	}
	if got, want := ask(onlyBots), "signed_up > crawled."; got != want {
		t.Errorf("bots, when asked for\ngot  %s\nwant %s", got, want)
	}
}

// Between two events. Each case asks for the paths of those who got from one to the other and of those who didn't, and
// the person is in one of the two answers.
func TestIntegration_PathsBetween(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	signedUp, bought, viewed := kindIs("signed_up"), kindIs("bought"), kindIs("viewed")
	pricing := kindIs("viewed", equals("page", "pricing"))
	buying := flowQuery{After: signedUp, Before: bought}
	within := func(d time.Duration) flowQuery {
		return flowQuery{After: signedUp, Before: bought, Within: durationpb.New(d)}
	}
	const day = 24 * time.Hour

	for i, tc := range []struct {
		name    string
		flow    flowQuery // three moves long
		line    string
		arrived bool
		want    string
	}{
		{"nothing in between", buying, "signed_up 0, bought 1m, viewed 2m", true, "signed_up > $arrived > $arrived > bought"},
		{"a step", buying, "signed_up 0, viewed 1m, bought 2m", true, "signed_up > viewed > $arrived > bought"},
		{"as many as there are columns", buying, "signed_up 0, viewed 1m, asked 2m, bought 3m", true, "signed_up > viewed > asked > bought"},
		{"one more", buying, "signed_up 0, viewed 1m, asked 2m, viewed 3m, bought 4m", true, "signed_up > viewed > $more_steps > bought"},
		{"with room for one", flowQuery{After: signedUp, Before: bought, MaxHops: proto.Int32(2)}, "signed_up 0, viewed 1m, asked 2m, bought 3m", true, "signed_up > $more_steps > bought"},
		{"from the one that led there", buying, "signed_up 0, viewed 1m, signed_up 5h, asked 5h1m, bought 5h2m", true, "signed_up > asked > $arrived > bought"},
		{"the first that did", buying, "signed_up 0, viewed 1m, signed_up 2m, bought 3m", true, "signed_up > viewed > signed_up > bought"},
		{"to the next one", buying, "signed_up 0, bought 1m, viewed 2m, bought 3m", true, "signed_up > $arrived > $arrived > bought"},
		{"never", buying, "signed_up 0, viewed 1m, signed_up 5h, asked 5h1m", false, "signed_up > viewed."},
		{"the other way round", buying, "bought 0, signed_up 1m, viewed 2m", false, "signed_up > viewed."},
		{"on another visit", buying, "signed_up 0, viewed 20m, bought 50m0.001s", false, "signed_up > viewed."},
		{"left out in between", flowQuery{After: signedUp, Before: bought, LeaveOut: []string{"viewed", "bought"}}, "signed_up 0, viewed 1m, asked 2m, bought 3m", true, "signed_up > asked > $arrived > bought"},
		{"like the last one", flowQuery{After: signedUp, Before: kindIs("bought", equals("page", "app"))}, "signed_up 0, viewed 1m, bought@web 2m, bought@app 3m", true, "signed_up > viewed > $arrived > bought"},
		{"a number that some don't have", flowQuery{After: kindIs("viewed", moreThan("page", "10")), Before: kindIs("bought", moreThan("page", "10"))}, "viewed@home 0, viewed@12 1m, asked 2m, viewed@home 3m, bought@home 4m, bought@11 5m", true, "viewed > asked > viewed > bought"},

		{"one and the next", flowQuery{After: bought, Before: bought}, "bought 0, viewed 1m, bought 2m, asked 3m", true, "bought > viewed > $arrived > bought"},
		{"one isn't two", flowQuery{After: bought, Before: bought}, "bought 0, viewed 1m", false, "bought > viewed."},
		{"any page, then one of them", flowQuery{After: viewed, Before: pricing}, "viewed@pricing 0, asked 1m, viewed@pricing 2m", true, "viewed > asked > $arrived > viewed"},
		{"the only one that is both", flowQuery{After: viewed, Before: pricing}, "asked 0, viewed@pricing 1m, asked 2m", false, "viewed > asked."},

		{"in the same second", buying, "bought 0, signed_up 999ms, viewed 1m", true, "signed_up > $arrived > $arrived > bought"},
		{"in the second before", buying, "bought 999ms, signed_up 1s, viewed 1m", false, "signed_up > viewed."},
		{"in the same second, but it could be either", flowQuery{After: viewed, Before: pricing}, "viewed@pricing 0, viewed@home 1ms, asked 1m", false, "viewed > asked."},
		{"at the same moment", flowQuery{After: viewed, Before: pricing}, "viewed@pricing 0, viewed@home 0", true, "viewed > $arrived > $arrived > viewed"},

		{"within an hour", within(time.Hour), "signed_up 0, bought 1h", true, "signed_up > $came_back_later > $arrived > bought"},
		{"in the last second", within(time.Hour), "signed_up 1ms, viewed 1m, bought 1h0m0.999s", true, "signed_up > viewed > $came_back_later > bought"},
		{"a second too late", within(time.Hour), "signed_up 999ms, viewed 1m, bought 1h0m1s", false, "signed_up > viewed."},
		{"past the last day", within(3 * day), "signed_up 277h, viewed 277h5m, bought 340h", true, "signed_up > viewed > $came_back_later > bought"},
		{"started past the last day", within(3 * day), "signed_up 277h, viewed 277h5m, signed_up 340h, bought 350h", false, "signed_up > viewed > $came_back_later > signed_up."},

		{"past a passive event", buying, "signed_up 0, notification_received 1m, bought 2m", true, "signed_up > $arrived > $arrived > bought"},
		{"which doesn't keep a visit going", buying, "signed_up 0, notification_received 20m, bought 45m", false, "signed_up."},
		{"to a passive event", flowQuery{After: signedUp, Before: kindIs("payment_failed")}, "signed_up 0, notification_received 1m, bought 2m, payment_failed 3m", true, "signed_up > bought > $arrived > payment_failed"},
		{"from one", flowQuery{After: kindIs("notification_received"), Before: bought}, "notification_received 0, payment_failed 1m, viewed 2m, bought 3m", true, "notification_received > viewed > $arrived > bought"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("acme-%d", i)
			insertActions(t, ch.Conn, project, story("ann", tc.line)...)
			if tc.flow.MaxHops == nil {
				tc.flow.MaxHops = proto.Int32(3)
			}
			for _, didNot := range []bool{false, true} {
				tc.flow.DidNotArrive = proto.Bool(didNot)
				result := askPaths(t, e, project, pathsReq(tc.flow), pathsNow)
				want := tc.want
				if tc.arrived == didNot {
					want = "nobody"
				}
				if got := pathText(result); got != want {
					t.Errorf("did  %s (asked who didn't: %t)\ngot  %s\nwant %s", tc.line, didNot, got, want)
				}
				arrived := int64(0)
				if tc.arrived {
					arrived = 1
				}
				if result.GetTotal() != 1 || !result.HasArrived() || result.GetArrived() != arrived {
					t.Errorf("%d of %d arrived (set: %t), want %d of 1", result.GetArrived(), result.GetTotal(), result.HasArrived(), arrived)
				}
			}
		})
	}
}

// Until somebody's time is over, they can still change the answer.
func TestIntegration_PathsStillOpen(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	signedUp, bought := kindIs("signed_up"), kindIs("bought")
	second, week := durationpb.New(time.Second), durationpb.New(7*24*time.Hour)
	const end = 278 * time.Hour // of the dates
	for i, tc := range []struct {
		name  string
		flow  flowQuery
		line  string
		now   time.Duration
		open  int64
		final time.Duration // 0 for none
	}{
		{"time left", flowQuery{After: signedUp, Before: bought, Within: week}, "signed_up 277h, viewed 277h1m", 300 * time.Hour, 1, end + 7*24*time.Hour},
		{"time over", flowQuery{After: signedUp, Before: bought, Within: week}, "signed_up 100h, viewed 101h", 300 * time.Hour, 0, end + 7*24*time.Hour},
		{"from the last one", flowQuery{After: signedUp, Before: bought, Within: week}, "signed_up 100h, signed_up 277h", 300 * time.Hour, 1, end + 7*24*time.Hour},
		{"over for everybody", flowQuery{After: signedUp, Before: bought, Within: week}, "signed_up 277h59m59s, viewed 278h", end + 7*24*time.Hour, 0, 0},
		{"arrived", flowQuery{After: signedUp, Before: bought, Within: week}, "signed_up 277h, bought 277h1m", 300 * time.Hour, 0, end + 7*24*time.Hour},
		{"dates until now", flowQuery{After: signedUp, Before: bought, Within: week}, "signed_up 277h", end, 1, 0},
		{"bought ahead of the clock", flowQuery{After: signedUp, Before: bought, Within: week}, "signed_up 277h, bought 281h", 280 * time.Hour, 1, end + 7*24*time.Hour},
		// Two events go by whole seconds, so one more still counts until the last of them is over, and one event to the millisecond.
		{"the second that time ends in", flowQuery{After: signedUp, Before: bought, Within: second}, "signed_up 277h0.1s", 277*time.Hour + 1999*time.Millisecond, 1, 0},
		{"the second after it", flowQuery{After: signedUp, Before: bought, Within: second}, "signed_up 277h0.1s", 277*time.Hour + 2*time.Second, 0, 0},
		{"the last millisecond of it", flowQuery{After: signedUp, Before: signedUp, Within: second}, "signed_up 277h0.1s", 277*time.Hour + 1100*time.Millisecond, 1, 0},
		{"the millisecond after it", flowQuery{After: signedUp, Before: signedUp, Within: second}, "signed_up 277h0.1s", 277*time.Hour + 1101*time.Millisecond, 0, 0},
		{"on a visit", flowQuery{After: signedUp, Before: bought}, "signed_up 277h, viewed 277h20m", 277*time.Hour + 50*time.Minute, 1, 0},
		{"a visit that is over", flowQuery{After: signedUp, Before: bought}, "signed_up 277h, viewed 277h20m", 277*time.Hour + 50*time.Minute + time.Millisecond, 0, 0},
		{"on another visit", flowQuery{After: signedUp, Before: bought}, "signed_up 270h, viewed 277h45m", 277*time.Hour + 50*time.Minute, 0, 0},
		{"steps to come", flowQuery{After: signedUp, Within: week}, "signed_up 277h, viewed 277h1m", 300 * time.Hour, 1, end + 7*24*time.Hour},
		{"no column for them", flowQuery{After: signedUp, Within: week, MaxHops: proto.Int32(1)}, "signed_up 277h, viewed 277h1m, bought 277h2m", 300 * time.Hour, 0, end + 7*24*time.Hour},
		{"on a visit after it", flowQuery{After: signedUp}, "signed_up 277h, viewed 277h20m", 277*time.Hour + 50*time.Minute, 1, 0},
		{"after a visit that is over", flowQuery{After: signedUp}, "signed_up 277h, viewed 277h20m", 278 * time.Hour, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("acme-%d", i)
			insertActions(t, ch.Conn, project, story("ann", tc.line)...)
			result := askPaths(t, e, project, pathsReq(tc.flow), start(tc.now))
			if result.GetTotal() != 1 || result.GetPending() != tc.open || !result.HasPending() {
				t.Errorf("%d of %d can still change the answer (set: %t), want %d of 1", result.GetPending(), result.GetTotal(), result.HasPending(), tc.open)
			}
			if tc.final == 0 && result.HasFinalTime() || tc.final > 0 && !result.GetFinalTime().AsTime().Equal(start(tc.final)) {
				t.Errorf("final at %v (set: %t), want %v", result.GetFinalTime().AsTime(), result.HasFinalTime(), start(tc.final))
			}
		})
	}

	insertActions(t, ch.Conn, "acme", story("ann", "viewed 277h, bought 277h1m")...)
	if result := askPaths(t, e, "acme", pathsReq(flowQuery{Before: bought, Within: week}), start(277*time.Hour+2*time.Minute)); result.HasPending() || result.HasFinalTime() {
		t.Error("what led to something is over")
	}
}

// An event that was delivered twice is no second one.
func TestIntegration_PathsOfEventsDeliveredTwice(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	if err := ch.Conn.Exec(t.Context(), "SYSTEM STOP MERGES events"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		insertActions(t, ch.Conn, "acme", story("ann", "bought 0, viewed 1m")...)
	}
	bought := kindIs("bought")
	result := askPaths(t, e, "acme", pathsReq(flowQuery{After: bought, Before: bought, DidNotArrive: proto.Bool(true)}), pathsNow)
	if got, want := pathText(result), "bought > viewed."; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// Steps can have the name of a property's value. The picked events keep their kind.
func TestIntegration_PathsNamedByAProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	pricing := kindIs("viewed", equals("page", "pricing"))
	for i, tc := range []struct {
		name string
		flow flowQuery
		line string
		want string
	}{
		{"what has none is no step", flowQuery{After: kindIs("signed_up")}, "signed_up 0, viewed@home 1m, clicked 2m, viewed@faq 3m", "signed_up > home > faq."},
		{"one page, whatever was done on it", flowQuery{After: kindIs("signed_up")}, "signed_up 0, viewed@home 1m, clicked@home 2m, viewed@faq 3m", "signed_up > home > faq."},
		{"leaving out a page", flowQuery{After: kindIs("signed_up"), LeaveOut: []string{"home", "clicked"}}, "signed_up 0, viewed@home 1m, clicked@faq 2m", "signed_up > faq."},
		{"a purchase isn't its page", flowQuery{Before: kindIs("bought")}, "viewed@home 0, viewed@checkout 1m, bought@checkout 2m", ".home > checkout > bought"},
		{"the picked page twice", flowQuery{After: pricing}, "viewed@pricing 0, viewed@pricing 1m, viewed@home 2m", "viewed > home."},
		{"back to the picked page", flowQuery{After: pricing}, "viewed@pricing 0, viewed@home 1m, viewed@pricing 2m", "viewed > home > pricing."},
		{"the picked page just before", flowQuery{After: kindIs("signed_up"), Before: pricing, MaxHops: proto.Int32(3)}, "signed_up 0, viewed@home 1m, clicked@pricing 2m, viewed@pricing 3m", "signed_up > home > pricing > viewed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("acme-%d", i)
			insertActions(t, ch.Conn, project, story("ann", tc.line)...)
			tc.flow.NodeKind, tc.flow.NodeProperty = insightsv1.UserFlowQuery_NODE_KIND_PROPERTY.Enum(), proto.String("page")
			if got := pathText(askPaths(t, e, project, pathsReq(tc.flow), pathsNow)); got != tc.want {
				t.Errorf("did  %s\ngot  %s\nwant %s", tc.line, got, tc.want)
			}
		})
	}
}

func TestIntegration_PathsHaveTheMostCommonSteps(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	var events []action
	people := 0
	each := func(n int, line string) {
		for range n {
			people++
			events = append(events, story(fmt.Sprintf("person %d", people), line)...)
		}
	}
	each(4, "signed_up 0, viewed 1m, bought 2m")
	each(3, "signed_up 0, $others 1m, bought 2m") // a name like any other
	each(2, "signed_up 0, asked 1m, bought 2m")
	each(1, "signed_up 0, called 1m, viewed 2m")
	each(1, "signed_up 0, bought 2h")
	insertActions(t, ch.Conn, "acme", events...)

	for _, tc := range []struct {
		name string
		flow flowQuery
		want string
	}{
		{"two of each column", flowQuery{MaxNodes: proto.Int32(2)}, `
0: signed_up 11
1: viewed 4, $others 3, (others) 3, $came_back_later 1
2: bought 10 (10), viewed 1 (1)
0 signed_up > 1 viewed: 4
1 viewed > 2 bought: 4
0 signed_up > 1 $others: 3
0 signed_up > 1 (others): 3
1 $others > 2 bought: 3
1 (others) > 2 bought: 2
0 signed_up > 1 $came_back_later: 1
1 (others) > 2 viewed: 1
1 $came_back_later > 2 bought: 1`},
		{"three", flowQuery{MaxNodes: proto.Int32(3)}, `
0: signed_up 11
1: viewed 4, $others 3, asked 2, (others) 1, $came_back_later 1
2: bought 10 (10), viewed 1 (1)
0 signed_up > 1 viewed: 4
1 viewed > 2 bought: 4
0 signed_up > 1 $others: 3
1 $others > 2 bought: 3
0 signed_up > 1 asked: 2
1 asked > 2 bought: 2
0 signed_up > 1 (others): 1
0 signed_up > 1 $came_back_later: 1
1 (others) > 2 viewed: 1
1 $came_back_later > 2 bought: 1`},
		{"three bands", flowQuery{MaxLinks: proto.Int32(3)}, `
0: signed_up 11
1: viewed 4, $others 3
2: bought 10 (10)
0 signed_up > 1 viewed: 4
1 viewed > 2 bought: 4
0 signed_up > 1 $others: 3`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.flow.After, tc.flow.Within = kindIs("signed_up"), durationpb.New(24*time.Hour)
			result := askPaths(t, e, "acme", pathsReq(tc.flow), pathsNow)
			if got, want := flowText(result), strings.TrimPrefix(tc.want, "\n"); got != want {
				t.Errorf("got\n%s\n\nwant\n%s", got, want)
			}
			ids := map[string]bool{}
			for _, node := range result.GetNodes() {
				ids[node.GetId()] = true
			}
			if len(ids) != len(result.GetNodes()) {
				t.Errorf("%d nodes share %d ids", len(result.GetNodes()), len(ids))
			}
		})
	}
}
