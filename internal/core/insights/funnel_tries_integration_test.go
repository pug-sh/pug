package insights_test

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// byTry has req count each try, which property names.
func byTry(req *insightsv1.QueryRequest, property string) *insightsv1.QueryRequest {
	req.GetSpec().SetSameProperties([]string{property})
	return req
}

// splitFunnel splits req by the properties and keeps limit of their values.
func splitFunnel(req *insightsv1.QueryRequest, limit int32, properties ...string) *insightsv1.QueryRequest {
	req.GetSpec().SetBreakdowns(splitBy(properties...))
	req.GetSpec().SetBreakdownLimit(limit)
	return req
}

// stepEvents writes how many events each step has, and how many of them were left out.
func stepEvents(result *insightsv1.FunnelResult) string {
	var steps []string
	for _, s := range result.GetStepEvents() {
		steps = append(steps, fmt.Sprintf("%d without %d", s.GetEventCount(), s.GetSkippedEventCount()))
	}
	return strings.Join(steps, ", ")
}

func TestIntegration_FunnelByTry(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	at := utc(3, 4, 10, 0)
	const minute, hour = time.Minute, time.Hour
	// did is kind done by user some time after ten o'clock, in the try that attempt names if it isn't empty.
	did := func(kind, user, attempt string, after time.Duration) action {
		a := action{kind: kind, user: user, at: at.Add(after)}
		if attempt != "" {
			a.props = []string{"attempt_id", attempt}
		}
		return a
	}
	start, pay := funnelStep("checkout"), funnelStep("purchase")

	for i, tc := range []struct {
		name       string
		property   string // attempt_id if empty
		window     time.Duration
		steps      []*insightsv1.EventQuery
		events     []action
		want       string
		wantEvents string
	}{
		{"somebody's second try counts too", "", 0, []*insightsv1.EventQuery{start, pay}, []action{
			did("checkout", "ann", "1", 0), did("checkout", "ann", "2", 10*minute), did("purchase", "ann", "2", 12*minute),
		}, "2, 1 [120]", "2 without 0, 1 without 0"},
		{"the steps of two tries don't add up", "", 0, []*insightsv1.EventQuery{start, pay}, []action{
			did("checkout", "ann", "1", 0), did("purchase", "ann", "2", minute),
		}, "1, 0 []", "1 without 0, 1 without 0"},
		{"two people with the same value have a try each", "", 0, []*insightsv1.EventQuery{start, pay}, []action{
			did("checkout", "ann", "1", 0), did("purchase", "bob", "1", minute),
			did("checkout", "cat", "1", 0), did("purchase", "cat", "1", 2*minute),
		}, "2, 1 [120]", "2 without 0, 2 without 0"},
		{"a value that is sent twice is one try", "", 0, []*insightsv1.EventQuery{start, pay}, []action{
			did("checkout", "ann", "1", 0), did("checkout", "ann", "1", minute), did("purchase", "ann", "1", 3*minute),
		}, "1, 1 [180]", "2 without 0, 1 without 0"},
		{"such a try is over a time limit after each start", "", hour, []*insightsv1.EventQuery{start, pay}, []action{
			did("checkout", "ann", "1", 0), did("checkout", "ann", "1", 2*hour), did("purchase", "ann", "1", 2*hour+10*minute),
			did("checkout", "bob", "1", 0), did("purchase", "bob", "1", hour+minute),
		}, "2, 1 [600]", "3 without 0, 2 without 0"},
		{"an event without a value is left out", "", 0, []*insightsv1.EventQuery{start, pay}, []action{
			did("checkout", "ann", "", 0), did("purchase", "ann", "", minute),
			did("checkout", "ann", "1", 2*minute), did("purchase", "ann", "1", 3*minute),
			did("purchase", "bob", "", 0), did("sign_up", "bob", "", 0),
		}, "1, 1 [60]", "2 without 1, 3 without 2"},
		{"no event has a value", "", 0, []*insightsv1.EventQuery{start, pay}, []action{
			did("checkout", "ann", "", 0), did("purchase", "ann", "", minute),
		}, "", "1 without 1, 1 without 1"},
		{"no event at all", "", 0, []*insightsv1.EventQuery{start, pay}, nil, "", "0 without 0, 0 without 0"},
		{"only a later step has a value", "", 0, []*insightsv1.EventQuery{start, pay}, []action{
			did("checkout", "ann", "", 0), did("purchase", "ann", "1", minute),
		}, "0, 0 []", "1 without 1, 1 without 0"},
		{"the same step twice within a try", "", 0, []*insightsv1.EventQuery{pay, pay}, []action{
			did("purchase", "ann", "1", 0), did("purchase", "ann", "1", minute), did("purchase", "ann", "2", 2*minute),
			did("purchase", "ann", "", 3*minute), did("purchase", "ann", "", 4*minute),
		}, "2, 1 [60]", "5 without 2, 5 without 2"},
		{"a number and the same text", "amount", 0, []*insightsv1.EventQuery{start, pay}, []action{
			{kind: "checkout", user: "ann", at: at, amount: int64(42)}, {kind: "purchase", user: "ann", at: at.Add(minute), amount: "42"},
		}, "1, 1 [60]", "1 without 0, 1 without 0"},
		{"one of pug's own properties", "$pathname", 0, []*insightsv1.EventQuery{start, pay}, []action{
			{kind: "checkout", user: "ann", at: at, props: []string{"$pathname", "/red"}},
			{kind: "checkout", user: "ann", at: at, props: []string{"$pathname", "/blue"}},
			{kind: "purchase", user: "ann", at: at.Add(minute), props: []string{"$pathname", "/red"}},
		}, "2, 1 [60]", "2 without 0, 1 without 0"},
		{"bots and visitors without consent count nowhere", "", 0, []*insightsv1.EventQuery{start, pay}, []action{
			did("checkout", "ann", "1", 0), did("checkout", "cookieless-1", "2", 0), did("checkout", "cookieless-1", "", 0),
			{kind: "checkout", user: "bot", at: at, props: []string{"$bot", "", "attempt_id", "3"}}, {kind: "checkout", user: "bot", at: at, props: []string{"$bot", ""}},
		}, "1, 0 []", "1 without 0, 0 without 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := fmt.Sprintf("project-%d", i)
			insertActions(t, ch.Conn, project, tc.events...)
			property := cmp.Or(tc.property, "attempt_id")
			result := askFunnel(t, e, project, byTry(funnelReq(tc.window, tc.steps...), property))
			if got := funnelText(result); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
			if got := stepEvents(result); got != tc.wantEvents {
				t.Errorf("the steps have %s events, want %s", got, tc.wantEvents)
			}
			if got := result.GetSameProperties(); !slices.Equal(got, []string{property}) {
				t.Errorf("same_properties are %q, want %s", got, property)
			}
		})
	}
}

// A try is under the value that its first step had, and one that didn't begin is under none.
func TestIntegration_FunnelByTryInABreakdown(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	did := func(kind, user, attempt, via string, after time.Duration) action {
		return action{kind: kind, user: user, at: utc(3, 4, 10, 0).Add(after), props: []string{"attempt_id", attempt, "via", via}}
	}
	insertActions(t, ch.Conn, "acme",
		did("checkout", "ann", "1", "ad", 0), did("purchase", "ann", "1", "email", time.Minute),
		did("checkout", "ann", "2", "email", time.Hour), did("purchase", "ann", "2", "ad", time.Hour+2*time.Minute),
		did("purchase", "bob", "1", "ad", 0), did("checkout", "bob", "1", "email", time.Minute), // the wrong way round
		did("purchase", "cat", "1", "post", 0), // never began
		did("checkout", "cat", "2", "search", 0),
		action{kind: "checkout", user: "dan", at: utc(3, 4, 10, 0), props: []string{"via", "ad"}}, // left out
	)
	e := insights.NewExecutor(ch.Conn)
	for _, tc := range []struct {
		limit int32
		want  string
	}{
		{0, "ad: 1, 1 [60]; email: 2, 1 [120]; search: 1, 0 []"},
		{2, "$others: 1, 0 []; ad: 1, 1 [60]; email: 2, 1 [120]"},
		{1, "$others: 2, 1 []; email: 2, 1 [120]"},
	} {
		req := splitFunnel(byTry(funnelReq(0, funnelStep("checkout"), funnelStep("purchase")), "attempt_id"), tc.limit, "via")
		result := askFunnel(t, e, "acme", req)
		if got := funnelText(result); got != tc.want {
			t.Errorf("with %d values:\ngot  %s\nwant %s", tc.limit, got, tc.want)
		}
		if got, want := stepEvents(result), "5 without 1, 4 without 0"; got != want {
			t.Errorf("with %d values, the steps have %s events, want %s", tc.limit, got, want)
		}
		for _, s := range result.GetSeries() {
			via := s.GetBreakdown()["via"]
			if got, want := s.GetSteps()[1].HasTiming(), via == "ad" || via == "email"; got != want {
				t.Errorf("with %d values, the second step of %q has times: %v, want %v", tc.limit, via, got, want)
			}
		}
	}
}

// Beyond a number of tries, the times are those of a part of them.
func TestIntegration_FunnelTimesAPartOfTheTries(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	var events []action
	for i := range 60 {
		did := func(kind string, after time.Duration) {
			events = append(events, action{kind: kind, user: "ann", at: utc(3, 4, 10, 0).Add(after), props: []string{"attempt_id", strconv.Itoa(i)}})
		}
		did("request", 0)
		if i < 50 {
			did("answer", time.Duration(1+i)*time.Second)
		}
		if i < 25 {
			did("view", time.Duration(2+i)*time.Second)
		}
	}
	insertActions(t, ch.Conn, "acme", events...)
	e := insights.NewExecutor(ch.Conn)
	req := byTry(funnelReq(0, funnelStep("request"), funnelStep("answer"), funnelStep("view")), "attempt_id")

	all := askFunnel(t, e, "acme", req)
	insights.SetMaxTimedTries(t, 20)
	part := askFunnel(t, e, "acme", req)

	// Always those with the smallest hashes. Asking twice wouldn't show it, since ClickHouse keeps the first answer.
	var seconds []int64
	if err := ch.Conn.QueryRow(t.Context(), `SELECT arraySort(groupArray(toInt64(i + 1))) FROM
		(SELECT number AS i FROM numbers(50) ORDER BY cityHash64('ann', toString(i)) LIMIT 20)`).Scan(&seconds); err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(part.GetSeries()[0].GetSteps()[1].GetTiming().GetSampleSeconds()), fmt.Sprint(seconds); got != want {
		t.Errorf("the timed tries took %s seconds, want %s", got, want)
	}
	for i, want := range []struct{ total, timed int }{{60, 0}, {50, 20}, {25, 0}} {
		step, whole := part.GetSeries()[0].GetSteps()[i], all.GetSeries()[0].GetSteps()[i]
		if step.GetTotal() != float64(want.total) || whole.GetTotal() != step.GetTotal() {
			t.Errorf("step %d has %v tries, and %v with all of them timed, want %d", i, step.GetTotal(), whole.GetTotal(), want.total)
		}
		if i == 0 {
			continue
		}
		timed := len(step.GetTiming().GetSampleSeconds())
		if len(whole.GetTiming().GetSampleSeconds()) != want.total || (want.timed > 0 && timed != want.timed) || timed == 0 || timed > 20 {
			t.Errorf("step %d has the times of %d tries of %d", i, timed, want.total)
		}
		var counted int64
		for _, bucket := range step.GetTiming().GetDistribution() {
			counted += bucket.GetCount()
		}
		if counted != int64(want.total) {
			t.Errorf("the times of step %d are spread over %d tries, want all %d", i, counted, want.total)
		}
	}
}

// A person's try can go on under another of their ids.
func TestIntegration_FunnelByTryOfAPersonWithTwoIDs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	knowAs(t, ch, "acme", "ann", "visitor-1")
	did := func(kind, user, attempt string, after time.Duration) action {
		return action{kind: kind, user: user, at: utc(3, 4, 10, 0).Add(after), props: []string{"attempt_id", attempt}}
	}
	insertActions(t, ch.Conn, "acme",
		did("checkout", "visitor-1", "1", 0), did("purchase", "ann", "1", time.Minute), did("checkout", "ann", "2", time.Hour),
		did("checkout", "visitor-2", "1", 0), did("purchase", "bob", "1", time.Minute), // two people
	)
	req := byTry(funnelReq(0, funnelStep("checkout"), funnelStep("purchase")), "attempt_id")
	if got, want := funnel(t, insights.NewExecutor(ch.Conn), "acme", req), "3, 1 [60]"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// knowAs gives the person with the external id also the id that they had as a visitor.
func knowAs(t *testing.T, ch *testutil.TestClickHouse, project, externalID, visitor string) {
	t.Helper()
	at := utc(3, 1, 0, 0)
	if err := ch.Conn.Exec(t.Context(),
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time, insert_time) VALUES (?, ?, ?, '{}', 0, ?, ?, ?)`,
		"profile-"+externalID, project, externalID, at, at, at); err != nil {
		t.Fatal(err)
	}
	if err := ch.Conn.Exec(t.Context(),
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		visitor, "profile-"+externalID, externalID, project); err != nil {
		t.Fatal(err)
	}
}
