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

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// walker works out the answer to a user flow from everybody's events, one after the other and by the rules in the
// contract. It has nothing from the query, so the two are only wrong together if the rules are.
type walker struct {
	flow          *insightsv1.UserFlowQuery
	from, to, now time.Time
	hashes        map[string]uint64 // see clickHouseHashes
	bots          bool              // whether bots count too
}

// clickHouseHashes has a number for each event's id and for each name. The rules leave open which of two events of one
// millisecond comes first, and which of two names with as many people is among a column's most common ones. The query
// goes by these numbers there, so the walk has to as well.
func clickHouseHashes(t *testing.T, conn driver.Conn, people map[string][]action) map[string]uint64 {
	t.Helper()
	var names []string
	for _, events := range people {
		for _, a := range events {
			names = append(names, a.kind, pageOf(a))
		}
	}
	slices.Sort(names)
	rows, err := conn.Query(t.Context(), `SELECT toString(event_id), cityHash64(event_id) % 4194304 FROM events
		UNION ALL SELECT arrayJoin(?) AS name, cityHash64(name)`, slices.Compact(names))
	if err != nil {
		t.Fatal(err)
	}
	hashes := map[string]uint64{}
	for rows.Next() {
		var of string
		var hash uint64
		if err := rows.Scan(&of, &hash); err != nil {
			t.Fatal(err)
		}
		hashes[of] = hash
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return hashes
}

const pause = 30 * time.Minute

func pageOf(a action) string {
	if i := slices.Index(a.props, "page"); i >= 0 {
		return a.props[i+1]
	}
	return ""
}

func isBot(a action) bool { return slices.Contains(a.props, "$bot") }

// fits knows filters on the page only.
func fits(filter *commonv1.EventFilter, a action) bool {
	return (filter.GetKind() == "" || filter.GetKind() == a.kind) &&
		!slices.ContainsFunc(filter.GetFilters(), func(f *commonv1.PropertyFilter) bool { return pageOf(a) != f.GetValue() })
}

func (w walker) name(a action) string {
	if w.flow.GetNodeKind() == insightsv1.UserFlowQuery_NODE_KIND_PROPERTY {
		return pageOf(a)
	}
	return a.kind
}

func (w walker) inScope(a action) bool { return !w.flow.HasScope() || fits(w.flow.GetScope(), a) }

func (w walker) shown(a action) bool {
	return w.name(a) != "" && !slices.Contains(w.flow.GetLeaveOut(), w.name(a)) && w.inScope(a)
}

func (w walker) inDates(a action) bool { return !a.at.Before(w.from) && a.at.Before(w.to) }

func (w walker) bySession() bool { return !w.flow.HasAfter() && !w.flow.HasBefore() }

func (w walker) backward() bool { return w.flow.HasBefore() && !w.flow.HasAfter() }

func (w walker) limit() time.Duration {
	if w.flow.HasWithin() {
		return w.flow.GetWithin().AsDuration()
	}
	return 24 * time.Hour
}

// together reports whether nothing but the time limit is between two of somebody's events: on a visit, no pause.
func (w walker) together(events []action, i, j int) bool {
	for ; i < j && !w.flow.HasWithin(); i++ {
		if events[i+1].at.Sub(events[i].at) > pause {
			return false
		}
	}
	return true
}

// clock is a time as two steps of a funnel are compared by it: whole seconds, unless one event could be both.
func (w walker) clock(at time.Time) time.Time {
	after, before := w.flow.GetAfter(), w.flow.GetBefore()
	if after.GetKind() != "" && before.GetKind() != "" && after.GetKind() != before.GetKind() ||
		len(after.GetFilters()) > 0 && len(before.GetFilters()) > 0 && after.GetFilters()[0].GetValue() != before.GetFilters()[0].GetValue() {
		return at.Truncate(time.Second)
	}
	return at
}

// leads reports whether event i led to event j.
func (w walker) leads(events []action, i, j int) bool {
	a, b := w.clock(events[i].at), w.clock(events[j].at)
	return i != j && fits(w.flow.GetAfter(), events[i]) && w.inDates(events[i]) && fits(w.flow.GetBefore(), events[j]) &&
		!b.Before(a) && b.Sub(a) <= w.limit() && w.together(events, i, j)
}

// steps writes what somebody did as they did it, or for the way back in the order from the picked event on: what follows
// first, up to last if that is an event of the path too. Steps are "0 name", what isn't one is "3 ".
func (w walker) steps(way []action, first, last *commonv1.EventFilter) []string {
	type mark struct {
		text string
		of   action
	}
	var marks []mark
	for i, a := range way[1:] {
		if a.at.Sub(way[i].at).Abs() > pause {
			marks = append(marks, mark{text: "3 "})
		}
		if w.shown(a) && (last == nil || i < len(way)-2) {
			marks = append(marks, mark{"0 " + w.name(a), a})
		}
	}
	like := func(m mark, filter *commonv1.EventFilter, picked action) bool {
		return m.text != "3 " && (filter.GetKind() == "" || filter.GetKind() == m.of.kind) && w.name(m.of) == w.name(picked)
	}
	for len(marks) > 0 && like(marks[0], first, way[0]) {
		marks = marks[1:]
	}
	for last != nil && len(marks) > 0 && like(marks[len(marks)-1], last, way[len(way)-1]) {
		marks = marks[:len(marks)-1]
	}
	var steps []string
	for _, m := range marks {
		if len(steps) == 0 || steps[len(steps)-1] != m.text {
			steps = append(steps, m.text)
		}
	}
	return steps
}

type walk struct {
	nodes                []string // from the picked event on, each its role and name
	ended, arrived, open bool
}

// walk is one person's or one session's, or false if it doesn't count.
func (w walker) walk(events []action) (walk, bool) {
	slices.SortFunc(events, func(a, b action) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(w.hashes[a.id], w.hashes[b.id])) })
	columns := int(cmp.Or(w.flow.GetMaxHops(), 4)) + 1
	last := events[len(events)-1].at
	open := func(i int) bool { // for whom time runs from event i, unless it is over for everybody
		return !w.clock(w.now).After(w.clock(events[i].at).Add(w.limit())) && w.now.Before(w.to.Add(w.limit())) &&
			(w.flow.HasWithin() || w.together(events, i, len(events)-1) && !last.Before(w.now.Add(-pause)))
	}
	cut := func(steps []string) walk {
		nodes := append([]string{"2 "}, steps...)
		return walk{nodes: nodes[:min(len(nodes), columns)], ended: len(nodes) <= columns}
	}
	after, before := w.flow.GetAfter(), w.flow.GetBefore()

	if w.bySession() {
		var steps []string
		for _, a := range events {
			if w.shown(a) && w.inDates(a) {
				steps = append(steps, "0 "+w.name(a))
			}
		}
		steps = slices.Compact(steps)
		return walk{nodes: steps[:min(len(steps), columns)], ended: len(steps) <= columns}, len(steps) > 0
	}
	if w.backward() {
		j := slices.IndexFunc(events, func(a action) bool { return fits(before, a) && w.inDates(a) })
		if j < 0 {
			return walk{}, false
		}
		var way []action
		for i := j; i >= 0 && events[j].at.Sub(events[i].at) <= w.limit() && w.together(events, i, j); i-- {
			way = append(way, events[i])
		}
		return cut(w.steps(way, before, nil)), true
	}

	first, newest := -1, -1
	for i, a := range events {
		if !fits(after, a) || !w.inDates(a) {
			continue
		}
		if first < 0 {
			first = i
		}
		newest = i
	}
	if first < 0 {
		return walk{}, false
	}
	if w.flow.HasBefore() {
		for i := range events {
			earlier := false
			for j := range events {
				if !w.leads(events, i, j) {
					continue
				}
				if j < i {
					earlier = true
					continue
				}
				steps := w.steps(events[i:j+1], after, before)
				if room := columns - 2; len(steps) > room {
					steps = append(steps[:room-1:room-1], "4 ")
				}
				for len(steps) < columns-2 {
					steps = append(steps, "5 ")
				}
				return walk{nodes: slices.Concat([]string{"2 "}, steps, []string{"2 "}), arrived: true}, true
			}
			if earlier {
				return walk{nodes: slices.Concat([]string{"2 "}, slices.Repeat([]string{"5 "}, columns-2), []string{"2 "}), arrived: true}, true
			}
		}
	}
	end := first
	for end+1 < len(events) && events[end+1].at.Sub(events[first].at) <= w.limit() && w.together(events, first, end+1) {
		end++
	}
	way := cut(w.steps(events[first:end+1], after, nil))
	if w.flow.HasBefore() {
		way.open = open(newest)
	} else {
		way.open = open(first) && way.ended
	}
	return way, true
}

// bySessions has everybody's events again, by session.
func bySessions(people map[string][]action) map[string][]action {
	sessions := map[string][]action{}
	for _, events := range people {
		for _, a := range events {
			sessions[a.session] = append(sessions[a.session], a)
		}
	}
	return sessions
}

// walks has the walk of everybody who did the event, or of each session.
func (w walker) walks(people map[string][]action) map[string]walk {
	if w.bySession() {
		people = bySessions(people)
	}
	walks := map[string]walk{}
	for user, events := range people {
		// What the clock hasn't reached yet can't have happened, unless the dates go on past it.
		events = slices.DeleteFunc(slices.Clone(events), func(a action) bool { return !a.at.Before(w.now) && !a.at.Before(w.to) })
		if !w.bots {
			// Among a person's events, one of a bot is as if it wasn't there. A session with one doesn't count at all.
			if w.bySession() && slices.ContainsFunc(events, func(a action) bool { return isBot(a) && w.inDates(a) && w.inScope(a) }) {
				continue
			}
			events = slices.DeleteFunc(events, isBot)
		}
		if len(events) == 0 {
			continue
		}
		if way, ok := w.walk(events); ok {
			walks[user] = way
		}
	}
	return walks
}

// drawn reports whether a walk is on the chart. Between two events, it has one of the two groups.
func (w walker) drawn(way walk) bool {
	return !w.flow.HasAfter() || !w.flow.HasBefore() || way.arrived != w.flow.GetDidNotArrive()
}

// answer writes everybody's walks as answerText writes an answer.
func (w walker) answer(people map[string][]action) string {
	var total, arrived, pending int
	through, ended := map[string]int{}, map[string]int{} // by column and node
	bands := map[[2]string]int{}
	var walks []walk
	for _, way := range w.walks(people) {
		total++
		if way.arrived {
			arrived++
		}
		if way.open {
			pending++
		}
		if w.drawn(way) {
			walks = append(walks, way)
			for column, node := range way.nodes {
				through[fmt.Sprint(column, " ", node)]++
			}
		}
	}

	// The most common names of each column.
	kept := map[string]bool{}
	for column := range 11 {
		step := fmt.Sprint(column, " 0 ")
		names := slices.DeleteFunc(slices.Collect(maps.Keys(through)), func(node string) bool { return !strings.HasPrefix(node, step) })
		slices.SortFunc(names, func(a, b string) int {
			return cmp.Or(cmp.Compare(through[b], through[a]), cmp.Compare(w.hashes[a[len(step):]], w.hashes[b[len(step):]]))
		})
		for _, name := range names[:min(len(names), int(cmp.Or(w.flow.GetMaxNodes(), 7)))] {
			kept[name] = true
		}
	}
	at := func(column int, node string) string {
		if place := fmt.Sprint(column, " ", node); !strings.HasPrefix(node, "0 ") || kept[place] {
			return place
		}
		return fmt.Sprint(column, " 1 ")
	}
	clear(through)
	for _, way := range walks {
		for column, node := range way.nodes {
			through[at(column, node)]++
			if column+1 < len(way.nodes) {
				bands[[2]string{at(column, node), at(column+1, way.nodes[column+1])}]++
			} else if way.ended {
				ended[at(column, node)]++
			}
		}
	}

	// text is a node's name, and its column from left to right.
	text := func(place string) (int, string) {
		var column, role int
		_, _ = fmt.Sscanf(place, "%d %d", &column, &role)
		filter := w.flow.GetAfter()
		if !w.flow.HasAfter() || column > 0 {
			filter = w.flow.GetBefore()
		}
		name := strings.SplitN(place, " ", 3)[2]
		if role > 0 {
			name = []string{"(others)", filter.GetKind(), "$came_back_later", "$more_steps", "$arrived"}[role-1]
		}
		if w.backward() {
			column = int(cmp.Or(w.flow.GetMaxHops(), 4)) - column
		}
		return column, name
	}
	var lines []string
	for place, people := range through {
		column, name := text(place)
		lines = append(lines, fmt.Sprintf("%d %s: %d (%d)", column, name, people, ended[place]))
	}
	for band, people := range bands {
		if w.backward() {
			band[0], band[1] = band[1], band[0]
		}
		a, from := text(band[0])
		b, to := text(band[1])
		lines = append(lines, fmt.Sprintf("%d %s > %d %s: %d", a, from, b, to, people))
	}
	slices.Sort(lines)
	return fmt.Sprintf("%d people, %d arrived, %d pending\n%s", total, arrived, pending, strings.Join(lines, "\n"))
}

func answerText(result *insightsv1.UserFlowResult) string {
	names := map[string]string{}
	var lines []string
	for _, node := range result.GetNodes() {
		names[node.GetId()] = fmt.Sprint(node.GetDepth(), " ", nodeText(node))
		lines = append(lines, fmt.Sprintf("%s: %d (%d)", names[node.GetId()], node.GetValue(), node.GetEnded()))
	}
	for _, link := range result.GetLinks() {
		lines = append(lines, fmt.Sprintf("%s > %s: %d", names[link.GetSource()], names[link.GetTarget()], link.GetValue()))
	}
	slices.Sort(lines)
	return fmt.Sprintf("%d people, %d arrived, %d pending\n%s", result.GetTotal(), result.GetArrived(), result.GetPending(), strings.Join(lines, "\n"))
}

// madeUpPeople did things at random from two days before the dates until two days after them, often within a second or
// around half an hour of each other. A session has five events of somebody, however long they took. Now and then one of
// them is tagged as a bot's.
func madeUpPeople(random *rand.Rand, n int) map[string][]action {
	kinds, pages := []string{"signed_up", "viewed", "asked", "bought", "ping"}, []string{"", "home", "pricing", "faq"}
	gaps := []func() time.Duration{
		func() time.Duration { return 0 },
		func() time.Duration { return time.Duration(random.IntN(1500)) * time.Millisecond },
		func() time.Duration { return time.Duration(random.IntN(600)) * time.Second },
		func() time.Duration { return pause + time.Duration(random.IntN(3)-1)*time.Millisecond },
		func() time.Duration { return time.Hour + time.Duration(random.IntN(3)-1)*time.Second },
		func() time.Duration { return time.Duration(random.IntN(72*3600)) * time.Second },
	}
	people := map[string][]action{}
	for i := range n {
		user := fmt.Sprintf("person %d", i)
		at := start(-106 * time.Hour).Add(time.Duration(random.IntN(18*24*3600)) * time.Second)
		for j := range 1 + random.IntN(14) {
			at = at.Add(gaps[random.IntN(len(gaps))]())
			event := action{
				user: user, kind: kinds[random.IntN(len(kinds))], at: at,
				id: fmt.Sprintf("00000000-0000-0000-0000-%06d%06d", i, j), session: fmt.Sprintf("%s, session %d", user, j/5),
			}
			if page := pages[random.IntN(len(pages))]; page != "" {
				event.props = []string{"page", page}
			}
			if random.IntN(20) == 0 {
				event.props = append(event.props, "$bot", "true")
			}
			people[user] = append(people[user], event)
		}
	}
	return people
}

func madeUpFlow(random *rand.Rand) *insightsv1.UserFlowQuery {
	event := func() *commonv1.EventFilter {
		filter := commonv1.EventFilter_builder{Kind: proto.String([]string{"signed_up", "viewed", "bought", ""}[random.IntN(4)])}.Build()
		if filter.GetKind() == "" || random.IntN(4) == 0 {
			filter.SetFilters([]*commonv1.PropertyFilter{equals("page", []string{"home", "pricing"}[random.IntN(2)])})
		}
		return filter
	}
	flow := &insightsv1.UserFlowQuery{}
	form := random.IntN(4) // half of them between two events
	if form != 1 {
		flow.SetAfter(event())
	}
	if form != 0 {
		flow.SetBefore(event())
	}
	if form > 1 {
		flow.SetDidNotArrive(random.IntN(2) == 0)
	}
	if within := []time.Duration{0, 0, time.Second, 10 * time.Minute, time.Hour, 24 * time.Hour, 72 * time.Hour}[random.IntN(7)]; within > 0 {
		flow.SetWithin(durationpb.New(within))
	}
	if random.IntN(3) == 0 {
		flow.SetNodeKind(insightsv1.UserFlowQuery_NODE_KIND_PROPERTY)
		flow.SetNodeProperty("page")
	}
	if random.IntN(3) == 0 {
		flow.SetLeaveOut([]string{"ping", "home", "viewed"}[:1+random.IntN(3)])
	}
	if random.IntN(5) == 0 {
		flow.SetScope(commonv1.EventFilter_builder{Filters: []*commonv1.PropertyFilter{equals("page", "home")}}.Build())
	}
	flow.SetMaxHops(int32(2 + random.IntN(4)))
	flow.SetMaxNodes(int32(1 + random.IntN(5)))
	return flow
}

func TestIntegration_PathsAreWhatAWalkThroughTheEventsGives(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	random := rand.New(rand.NewPCG(2026, 3))
	people := madeUpPeople(random, 300)
	insertActions(t, ch.Conn, "acme", slices.Concat(slices.Collect(maps.Values(people))...)...)
	hashes := clickHouseHashes(t, ch.Conn, people)
	differ := 0
	for i := range 80 {
		flow := madeUpFlow(random)
		if i >= 60 {
			flow.ClearAfter()
			flow.ClearBefore()
			flow.ClearWithin()
			flow.ClearDidNotArrive()
		}
		// The dates end at 278h: until now, or some time ago.
		now := start([]time.Duration{278 * time.Hour, 278*time.Hour + 20*time.Minute, 300 * time.Hour, 500 * time.Hour}[random.IntN(4)])
		req := pathsReq(flowQuery{})
		req.GetSpec().SetUserFlow(flow)
		req.GetSpec().SetIncludeBots(random.IntN(3) == 0)
		w := walker{flow: flow, from: req.GetTimeRange().GetFrom().AsTime(), to: req.GetTimeRange().GetTo().AsTime(), now: now, hashes: hashes, bots: req.GetSpec().GetIncludeBots()}
		if got, want := answerText(askPaths(t, e, "acme", req, now)), w.answer(people); got != want {
			if differ++; differ <= 3 {
				t.Errorf("asked %v at %v, bots: %t\ngot\n%s\n\nwant\n%s", flow, now, w.bots, got, want)
			}
		}
	}
	if differ > 0 {
		t.Errorf("%d of 80 answers differ", differ)
	}
}

// A funnel's two steps and the paths between the same events are about the same people.
func TestIntegration_PathsCountAsAFunnelDoes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	insertActions(t, ch.Conn, "acme", slices.Concat(slices.Collect(maps.Values(madeUpPeople(rand.New(rand.NewPCG(31, 3)), 500)))...)...)
	var alike uint64
	if err := ch.Conn.QueryRow(t.Context(), `SELECT count() FROM (SELECT 1 FROM events
		GROUP BY distinct_id, kind, occur_time, cityHash64(event_id) % 256 HAVING count() > 1)`).Scan(&alike); err != nil || alike > 0 {
		t.Fatalf("a funnel takes two events of a millisecond for one if their ids have the same number (see placesExpr), "+
			"which happens %d times here: take another seed (%v)", alike, err)
	}

	home, pricing := equals("page", "home"), equals("page", "pricing")
	for name, events := range map[string][2]*commonv1.EventFilter{
		"two kinds":           {kindIs("signed_up"), kindIs("bought")},
		"one and the next":    {kindIs("bought"), kindIs("bought")},
		"any, then one of it": {kindIs("viewed"), kindIs("viewed", pricing)},
		"one of it, then any": {kindIs("viewed", pricing), kindIs("viewed")},
		"two pages":           {kindIs("viewed", home), kindIs("viewed", pricing)},
		"anything on a page":  {kindIs("", home), kindIs("bought")},
	} {
		for _, when := range []struct{ limit, now time.Duration }{
			{time.Second, 400 * time.Hour}, {10 * time.Minute, 278 * time.Hour}, {72 * time.Hour, 278 * time.Hour}, {72 * time.Hour, 400 * time.Hour},
		} {
			t.Run(fmt.Sprintf("%s within %s, asked at %s", name, when.limit, when.now), func(t *testing.T) {
				resp, err := insights.ExecuteQuery(t.Context(), e, "acme", funnelReq(when.limit,
					insightsv1.EventQuery_builder{Event: events[0]}.Build(), insightsv1.EventQuery_builder{Event: events[1]}.Build()), start(when.now))
				if err != nil {
					t.Fatal(err)
				}
				steps := resp.GetFunnel().GetSeries()[0].GetSteps()
				started, finished := int64(steps[0].GetTotal()), int64(steps[1].GetTotal())
				flow := flowQuery{After: events[0], Before: events[1], Within: durationpb.New(when.limit)}
				paths := askPaths(t, e, "acme", pathsReq(flow), start(when.now))
				if paths.GetTotal() != started || paths.GetArrived() != finished {
					t.Errorf("%d of %d got there, and %d of %d in the funnel", paths.GetArrived(), paths.GetTotal(), finished, started)
				}
				if finished == 0 || finished == started {
					t.Errorf("%d of %d got there, which compares nothing", finished, started)
				}
				if want := resp.GetFunnel().GetFinalTime().AsTime(); !paths.GetFinalTime().AsTime().Equal(want) {
					t.Errorf("final at %v, and the funnel at %v", paths.GetFinalTime().AsTime(), want)
				}
			})
		}
	}
}
