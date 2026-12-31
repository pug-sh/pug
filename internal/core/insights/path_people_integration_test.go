package insights_test

import (
	"cmp"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	"github.com/pug-sh/pug/internal/core/profiles"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// places has who is at each node of the chart, on each of its bands, and at a node where their walk ends. Before an event a
// walk can end at a node and be on a band from there.
func (w walker) places(people map[string][]action) map[insights.PathAt][]string {
	roles := []insightsv1.UserFlowNode_Role{
		0, 0, insightsv1.UserFlowNode_ROLE_PICKED, insightsv1.UserFlowNode_ROLE_CAME_BACK_LATER,
		insightsv1.UserFlowNode_ROLE_MORE_STEPS, insightsv1.UserFlowNode_ROLE_ARRIVED,
	}
	places := map[insights.PathAt][]string{}
	for user, way := range w.walks(people) {
		if !w.drawn(way) {
			continue
		}
		nodes := make([]insights.PathNode, len(way.nodes))
		for column, text := range way.nodes {
			nodes[column] = insights.PathNode{Depth: int32(column), Label: text[2:], Role: roles[text[0]-'0']}
			if !w.flow.HasAfter() {
				nodes[column].Depth = cmp.Or(w.flow.GetMaxHops(), 4) - int32(column)
			}
		}
		if way.ended {
			at := insights.PathAt{Node: nodes[len(nodes)-1], Ended: true}
			places[at] = append(places[at], user)
		}
		slices.SortFunc(nodes, func(a, b insights.PathNode) int { return cmp.Compare(a.Depth, b.Depth) })
		for i, node := range nodes {
			places[insights.PathAt{Node: node}] = append(places[insights.PathAt{Node: node}], user)
			if i > 0 {
				at := insights.PathAt{Node: nodes[i-1], Next: node}
				places[at] = append(places[at], user)
			}
		}
		if way.ended && !w.flow.HasAfter() && len(nodes) > 1 {
			at := insights.PathAt{Node: nodes[0], Next: nodes[1], Ended: true}
			places[at] = append(places[at], user)
		}
	}
	return places
}

// kindOfPlace says what a question about at has to tell apart.
func (w walker) kindOfPlace(places map[insights.PathAt][]string, at insights.PathAt) string {
	last := cmp.Or(w.flow.GetMaxHops(), 4)
	if !w.flow.HasAfter() {
		last = 0
	}
	switch {
	case at.Ended && at.Next != insights.PathNode{}:
		if n := len(places[at]); n < len(places[insights.PathAt{Node: at.Node, Ended: true}]) && n < len(places[insights.PathAt{Node: at.Node, Next: at.Next}]) {
			return "ended, and one band of several"
		}
		return "ended, and the only band"
	// Those who go on have as many nodes there as those who don't.
	case at.Ended && at.Node.Depth == last && len(places[at]) < len(places[insights.PathAt{Node: at.Node}]):
		return "ended in the last column, where others go on"
	case at.Ended:
		return "ended"
	case at.Next != insights.PathNode{}:
		return "band"
	}
	return at.Node.Role.String()
}

// Whoever is listed for a place on a chart is whose walk goes there, by name. The chart's numbers are compared with the
// same walks, so the two can't be about different people.
func TestIntegration_PathPeopleAreWhoseWalkGoesThere(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	service := profiles.NewService(nil, ch.Conn).WithLimitedReader(e)

	random := rand.New(rand.NewPCG(2026, 6))
	people := madeUpPeople(random, 200)
	insertActions(t, ch.Conn, "acme", slices.Concat(slices.Collect(maps.Values(people))...)...)
	hashes := clickHouseHashes(t, ch.Conn, people)
	kinds := map[string]int{} // of places that were asked for
	for range 12 {
		flow := madeUpFlow(random)
		now := start([]time.Duration{278 * time.Hour, 500 * time.Hour}[random.IntN(2)])
		req := pathsReq(flowQuery{})
		req.GetSpec().SetUserFlow(flow)
		w := walker{flow: flow, from: req.GetTimeRange().GetFrom().AsTime(), to: req.GetTimeRange().GetTo().AsTime(), now: now, hashes: hashes}
		places := w.places(people)
		all := slices.SortedFunc(maps.Keys(places), func(a, b insights.PathAt) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
		random.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
		kindOf := func(at insights.PathAt) string { return w.kindOfPlace(places, at) }
		for range min(len(all), 6) {
			// Of the kind that was asked for least, so that none is left out.
			at := slices.MinFunc(all, func(a, b insights.PathAt) int { return cmp.Compare(kinds[kindOf(a)], kinds[kindOf(b)]) })
			all = slices.DeleteFunc(all, func(other insights.PathAt) bool { return other == at })
			kinds[kindOf(at)]++
			list, err := e.PathPeople("acme", req, at, now)
			if err != nil {
				t.Fatalf("%v at %+v: %v", flow, at, err)
			}
			page, err := service.List(t.Context(), profiles.ListParams{ProjectID: "acme", PageSize: 1000, Insight: list})
			if err != nil {
				t.Fatalf("%v at %+v: %v", flow, at, err)
			}
			var got []string
			for _, p := range page {
				got = append(got, p.ID)
			}
			slices.Sort(got)
			want := slices.Sorted(slices.Values(places[at]))
			if !slices.Equal(got, want) {
				t.Errorf("%v, people at %+v, asked at %v:\ngot  %q\nwant %q", flow, at, now, got, want)
			}
			counts, err := service.CountInsight(t.Context(), "acme", list, false)
			if n := int64(len(want)); err != nil || counts != (profiles.InsightCounts{Count: n, People: n}) {
				t.Errorf("%v at %+v: counts = %+v, %v, want %d people", flow, at, counts, err, n)
			}
		}
	}
	for _, kind := range []string{
		"ended", "ended in the last column, where others go on", "band", "ended, and one band of several",
		"ROLE_UNSPECIFIED", "ROLE_PICKED", "ROLE_CAME_BACK_LATER", "ROLE_MORE_STEPS", "ROLE_ARRIVED",
	} {
		if kinds[kind] == 0 {
			t.Errorf("no place of the kind %s was asked for: take another seed (%v)", kind, kinds)
		}
	}
}

// ClickHouse counts a place below 1 from the end, so a column that the chart doesn't have would be another one.
func TestPathPeople_RefusesAColumnTheChartDoesNotHave(t *testing.T) {
	step := func(depth int32) insights.PathNode { return insights.PathNode{Depth: depth, Label: "viewed"} }
	for name, flow := range map[string]flowQuery{
		"after":  {After: kindIs("signed_up"), Within: durationpb.New(time.Hour)},
		"before": {Before: kindIs("signed_up")},
	} {
		for at, ok := range map[insights.PathAt]bool{
			{Node: step(0)}:                true,
			{Node: step(4)}:                true, // the last one
			{Node: step(5)}:                false,
			{Node: step(-1)}:               false,
			{Node: step(3), Next: step(4)}: true,
			{Node: step(4), Next: step(5)}: false,
		} {
			_, err := insights.NewExecutor(insightstest.Empty{}).PathPeople("acme", pathsReq(flow), at, start(0))
			if (err == nil) != ok {
				t.Errorf("%s, people at %+v: error %v, want one = %t", name, at, err, !ok)
			}
		}
	}
}
