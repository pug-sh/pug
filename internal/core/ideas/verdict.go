package ideas

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"sort"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

const (
	day = 24 * time.Hour
	// fewest is how many of those who did it need others like them for an answer. With fewer, a range says little.
	fewest = 30
	// fewestInPart is the same for a month and for a third of the time, which only have to show which side is ahead.
	fewestInPart = 10
	// fewestReached is how many have to reach the outcome before pug says how many an answer takes.
	fewestReached = 10
	// ahead is by how much those who did it have to be ahead, of the others' share: less isn't worth a goal.
	ahead = 0.1
	// wellAhead is what a no rules out. In between are ideas that need more people. It is also how far ahead over the whole
	// day contradicts such a no, since what people mostly do late in a visit is a little ahead then, whatever it is.
	wellAhead = 0.25
	// nearlyAll is a part so big that what is left of the people is nobody to compare with, and that makes something a
	// step on the way to an outcome.
	nearlyAll = 0.8
	// mostSystems is how many systems a test speaks of one by one. Where there are more, somebody makes them up.
	mostSystems = 10
	// fewestOnSystem is how many of the people in the sample have to have done it on a system for a test to name it. Its
	// name comes from events, so one that few have could be about one of them, and a test outlives their events.
	fewestOnSystem = 15
	// secondWeekOver is when somebody can't come back in their second week any more.
	secondWeekOver = 14 * day
	// longest is as far back as a test looks.
	longest = 365 * day
)

// asked is what a test needs to know of an idea.
type asked struct {
	idea      int  // its bit
	tries     int  // how many ideas there were for the outcome when it was written down, itself included
	again     bool // it has been tested before, or pug tries it by itself, as it does every week
	comesBack bool // the outcome is coming back, so people can be compared over the whole day too
	ofItsKind bool // the others are those who did something else of its kind, which look finds out
	byItself  bool // it comes while people are away, which look finds out too
	written   time.Time
}

// then and allDay are the comparisons at the moment when somebody did it and over their whole day.
func (q asked) then() activity {
	switch {
	case q.ofItsKind:
		return asManyOfItsKind
	case q.byItself:
		return asLongAway
	}
	return asActiveUntilThen
}

func (q asked) allDay() activity {
	switch {
	case q.ofItsKind:
		return itsKindAllDay
	case q.byItself:
		return onceAllDay
	}
	return asActiveAllDay
}

// width is how many standard errors this test's range goes to either side.
func (q asked) width() float64 {
	if q.again {
		return wider * width(q.tries)
	}
	return width(q.tries)
}

// found is what one look at a crowd says of an idea.
type found struct {
	everybody finding
	later     finding // of who came after it was written down
	earlier   finding // of who came before
	usualStep bool
}

// finding is a comparison and what it says. It has no comparison when there is nobody to look at.
type finding struct {
	verdict    ideasv1.Verdict
	comparison *ideasv1.Comparison
	views      []cells // what it goes by
	did        float64 // how many did it
	enough     bool    // who did it, and others like them, for the views to say anything
	pace       pace
	tries      int
}

// takes is how many have to do it until a range of so many standard errors to either side is narrow enough for an answer. It is
// 0 while too few reached the outcome to say, and when no number is enough.
func (f finding) takes(z float64) float64 {
	switch {
	case !f.pace.tells():
		return 0
	case f.enough:
		return f.did * takes(z, f.views...)
	}
	n := max(1, f.did)
	return n * takes(z, f.pace.likely(n, mostWhoDid(f.tries)))
}

// look tests an idea on a crowd that came until then.
func look(c crowd, q asked, until time.Time) found {
	// Whoever came before anybody did it may not have been able to, as with an event that is new in an app.
	if first := slices.IndexFunc(c.arrivals, func(a arrival) bool { _, did := a.deed(q.idea); return did }); first >= 0 {
		c = c.between(midnight(c.arrivals[first].at, 0), until)
	}
	q.byItself = c.comesByItself(q.idea)
	q.ofItsKind = !q.byItself && c.leavesOthers(q.idea) // whoever presses a button is keen, but not whoever gets a push
	z := q.width()
	sight := c.compare(q.idea, howeverActive)
	p := c.pace(sight.sides(z, nil).did, until)
	var f found
	f.everybody = c.find(q, p)
	if f.everybody.comparison == nil {
		f.everybody.comparison = ideasv1.Comparison_builder{DidCount: proto.Int64(0)}.Build()
	}
	f.earlier = c.between(time.Time{}, q.written).find(q, pace{})
	if p.since.Before(q.written) {
		p.since = q.written
	}
	f.later = c.between(q.written, until).find(q, p)
	if !q.comesBack && len(sight.of) > 0 {
		first := sight.of[0]
		did, others := first.did.whole(sight.did).reached, first.others.whole(sight.others).reached
		f.usualStep = first.did.reached+first.others.reached >= fewestReached && did*(1-nearlyAll) >= nearlyAll*others
	}
	return f
}

// between is who came from then on and before until.
func (c crowd) between(from, until time.Time) crowd {
	at := func(t time.Time) int {
		return sort.Search(len(c.arrivals), func(i int) bool { return !c.arrivals[i].at.Before(t) })
	}
	c.arrivals = c.arrivals[at(from):max(at(from), at(until))]
	return c
}

func (c crowd) find(q asked, p pace) finding {
	if len(c.arrivals) == 0 {
		return finding{verdict: ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE}
	}
	z := q.width()
	atFirstSight := c.compare(q.idea, howeverActive).sides(z, nil)
	views := []cells{c.compare(q.idea, q.then())}
	if q.comesBack {
		views = append(views, c.compare(q.idea, q.allDay()))
	}
	s := together(views, z, nil)
	s.enough = s.enough && atFirstSight.alike > 0
	out := ideasv1.Comparison_builder{DidCount: proto.Int64(int64(math.Round(atFirstSight.did)))}.Build()
	var thirds []sides
	if s.enough {
		sides := views[0].sides(z, nil)
		out.SetReachedShare(sides.share)
		out.SetOthersReachedShare(sides.others)
		out.SetDidReachedShare(atFirstSight.share)
		out.SetRestReachedShare(atFirstSight.others)
		out.SetOthersSameKind(q.ofItsKind)
		out.SetMonths(c.months(views[0], z))
		out.SetSystems(c.systems(q.idea, views, z))
		var says []*ideasv1.ThirdComparison
		thirds, says = c.thirds(q, z)
		out.SetThirds(says)
	}
	poorest := math.Inf(1) // of the thirds, by how many can be compared
	inEach := true
	for _, t := range thirds {
		poorest = min(poorest, t.alike)
		inEach = inEach && t.share > t.others
	}

	verdict := ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE
	switch {
	case !s.enough:
		if atFirstSight.almostAllDid(z) {
			verdict = ideasv1.Verdict_VERDICT_ALMOST_EVERYBODY
		}
	case s.behind:
		verdict = ideasv1.Verdict_VERDICT_OTHER_WAY
	case s.ahead && poorest < fewestInPart:
	case s.ahead && !inEach:
		verdict = ideasv1.Verdict_VERDICT_NOT_THROUGHOUT
	case s.ahead:
		verdict = ideasv1.Verdict_VERDICT_HOLDS_UP
	case s.torn:
		verdict = ideasv1.Verdict_VERDICT_CANNOT_TELL
	case s.ruledOut && atFirstSight.signs().ahead:
		verdict = ideasv1.Verdict_VERDICT_ONLY_KEEN
	case s.ruledOut:
		verdict = ideasv1.Verdict_VERDICT_NO_DIFFERENCE
	}
	f := finding{verdict: verdict, comparison: out, views: views, did: atFirstSight.did, enough: s.enough, pace: p, tries: q.tries}
	if verdict == ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE && p.tells() {
		n := f.takes(wider * width(q.tries)) // the answer will come from a later test
		if s.ahead && poorest > 0 {          // it only lacks people in a third
			n = f.did * (fewestInPart / poorest)
		}
		if needed := roundUp(n); needed > out.GetDidCount() {
			out.SetNeededCount(needed)
			if t := p.when(float64(needed), q.comesBack); !t.IsZero() {
				out.SetExpectedTime(timestamppb.New(t))
			}
		}
	}
	return f
}

// almostAllDid is that clearly more than nearlyAll did it. Of a few people all can have by chance.
func (s sides) almostAllDid(z float64) bool {
	n := s.did + s.rest
	return s.did-nearlyAll*n > z*math.Sqrt(nearlyAll*(1-nearlyAll)*n)
}

// signs are what a range says.
type signs struct {
	enough   bool // people, for the rest to mean anything
	ahead    bool // clearly, and by a tenth
	behind   bool // clearly, and by a tenth
	ruledOut bool // that they are a quarter ahead
	far      bool // ahead by a quarter, clearly or not
	torn     bool // between the moment, which rules a lead out, and the whole day, which clearly shows one
}

// of is what being ahead is measured by: how many of the others reached the outcome, or how many didn't where more than
// half of them did.
func (s sides) of() float64 { return min(s.others, 1-s.others) }

func (s sides) signs() signs {
	if s.alike < fewest || s.alike < s.did/2 {
		return signs{}
	}
	lead := s.share - s.others
	return signs{
		enough:   true,
		ahead:    s.low > 0 && lead >= ahead*s.of(),
		behind:   s.high < 0 && -lead >= ahead*s.of(),
		ruledOut: s.high < wellAhead*s.of(),
		far:      lead >= wellAhead*s.of(),
	}
}

// saysNo is that they are clearly not ahead by enough.
func (s signs) saysNo() bool { return s.ruledOut && !s.ahead }

// together is what the views say of the groups that in picks: the moment, and for coming back the whole day after it. To be
// ahead or behind, those who did it have to be so in both, and one is enough for a no. Only a no of the moment doesn't stand
// while they are a quarter ahead over the whole day: whoever does something as they leave looks worse than the others at
// that moment, and whoever leaves because of it looks better than those whose day was as short. Once that lead is clear, more
// people won't tell the two apart. And to be behind, they have to be so over the whole day also where each of the others
// counts once: nobody leaves twice, so beside others who count for every step, what people do as they leave looks bad.
func together(views []cells, z float64, in func(group int) bool) signs {
	moment := views[0].sides(z, in).signs()
	if len(views) == 1 {
		return moment
	}
	day := views[1].sides(z, in).signs()
	doubted := moment.saysNo() && day.far
	return signs{
		enough:   moment.enough && day.enough,
		ahead:    moment.ahead && day.ahead,
		behind:   moment.behind && day.behind && views[1].onceEach().sides(z, in).signs().behind,
		ruledOut: !doubted && (moment.saysNo() || day.saysNo()),
		torn:     doubted && day.ahead,
	}
}

func (c crowd) months(then cells, z float64) []*ideasv1.MonthComparison {
	var months []string
	for _, g := range c.groups {
		months = append(months, g.month)
	}
	slices.Sort(months)
	var out []*ideasv1.MonthComparison
	for _, month := range slices.Compact(months) {
		s := then.sides(z, func(g int) bool { return c.groups[g].month == month })
		if s.alike < fewestInPart {
			continue
		}
		out = append(out, ideasv1.MonthComparison_builder{Month: &month, ReachedShare: &s.share, OthersReachedShare: &s.others}.Build())
	}
	return out
}

func (c crowd) systems(idea int, views []cells, z float64) []*ideasv1.SystemComparison {
	rate := c.didAt(idea)
	people := map[string]map[uint32]bool{} // who did it on each system, once however often they came
	for _, a := range c.arrivals {
		if _, did := a.deed(idea); !did || a.draw >= rate.of(a.reached) {
			continue
		}
		system := c.groups[a.group].system
		if people[system] == nil {
			people[system] = map[uint32]bool{}
		}
		people[system][a.who] = true
	}
	did := map[string]float64{}
	for _, cell := range views[0].of {
		if system := c.groups[cell.group].system; system != "" && len(people[system]) >= fewestOnSystem {
			did[system] += cell.did.whole(views[0].did).n()
		}
	}
	systems := slices.SortedFunc(maps.Keys(did), func(a, b string) int { return cmp.Or(cmp.Compare(did[b], did[a]), cmp.Compare(a, b)) })
	var out []*ideasv1.SystemComparison
	for _, system := range systems[:min(mostSystems, len(systems))] {
		verdict := ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE
		switch s := together(views, z, func(g int) bool { return c.groups[g].system == system }); {
		case !s.enough:
		case s.behind:
			verdict = ideasv1.Verdict_VERDICT_OTHER_WAY
		case s.ahead:
			verdict = ideasv1.Verdict_VERDICT_HOLDS_UP
		case s.torn:
			verdict = ideasv1.Verdict_VERDICT_CANNOT_TELL
		case s.ruledOut:
			verdict = ideasv1.Verdict_VERDICT_NO_DIFFERENCE
		}
		out = append(out, ideasv1.SystemComparison_builder{System: &system, Verdict: &verdict}.Build())
	}
	return out
}

// thirds are those who did it in three equal parts, in the order they came, each beside the others of its own time. The
// second result has none of them while one can't be compared.
func (c crowd) thirds(q asked, z float64) ([]sides, []*ideasv1.ThirdComparison) {
	rate := c.didAt(q.idea)
	var did []int // where they are among the arrivals
	for i, a := range c.arrivals {
		if _, ok := a.deed(q.idea); ok && a.draw < rate.of(a.reached) {
			did = append(did, i)
		}
	}
	parts := make([]sides, 3)
	if len(did) < len(parts) {
		return parts, nil
	}
	var out []*ideasv1.ThirdComparison
	for i := range parts {
		first, next := i*len(did)/3, (i+1)*len(did)/3
		from, until := 0, len(c.arrivals)
		if i > 0 {
			from = did[first]
		}
		if i < 2 {
			until = did[next]
		}
		part := c
		part.arrivals = c.arrivals[from:until]
		s := part.compare(q.idea, q.then()).sides(z, nil)
		parts[i] = s
		out = append(out, ideasv1.ThirdComparison_builder{
			StartTime:          timestamppb.New(c.arrivals[did[first]].at),
			EndTime:            timestamppb.New(c.arrivals[did[next-1]].at),
			ReachedShare:       &s.share,
			OthersReachedShare: &s.others,
		}.Build())
	}
	if slices.ContainsFunc(parts, func(s sides) bool { return s.alike < fewestInPart }) {
		return parts, nil
	}
	return parts, out
}

// pace is how fast people come who do an idea, and how many of all reach its outcome.
type pace struct {
	since  time.Time
	perDay float64
	came   side // who was read whatever they did
	rates  side // at which rates
}

func (c crowd) pace(did float64, until time.Time) pace {
	if len(c.arrivals) == 0 {
		return pace{}
	}
	p := pace{since: c.arrivals[0].at, rates: c.rates.whoever}
	for _, a := range c.arrivals {
		if a.draw < p.rates.of(a.reached) {
			p.came = p.came.with(a.reached)
		}
	}
	if days := until.Sub(p.since).Hours() / 24; days > 0 {
		p.perDay = did / days
	}
	return p
}

// tells is whether enough people reached the outcome to say how many an answer takes.
func (p pace) tells() bool { return p.came.whole(p.rates).reached >= fewestReached }

// likely is what n who did an idea and the others would say if they reached the outcome as often as everybody. At most so
// many are read of those who did it and reached it, and as many of those who didn't.
func (p pace) likely(n, most float64) cells {
	share, _ := p.came.share(side{1, 1}, p.rates)
	did := side{n * share, n * (1 - share)}
	return cells{
		of:     []cell{{did: side{min(most, did.reached), min(most, did.not)}, others: p.came, squares: p.came, sure: enoughOthers}},
		did:    side{all * most / did.reached, all * most / did.not},
		others: p.rates,
	}
}

// takes is how many times as many people have to come until each view's range is narrow enough for an answer. It is 0 when
// that never happens, however many come, because only so many are read.
func takes(z float64, views ...cells) float64 {
	times := func(step int) float64 { return math.Pow(1.02, float64(step)) }
	const never = 1000 // 400 million times as many
	step := sort.Search(never, func(step int) bool {
		return !slices.ContainsFunc(views, func(v cells) bool {
			s := v.grown(times(step)).sides(z, nil)
			return s.high-s.low >= wellAhead*s.of()
		})
	})
	if step == never {
		return 0
	}
	return times(step)
}

// when is about when n will have done it, at this pace. It is zero when that takes longer than a test looks back.
func (p pace) when(n float64, comesBack bool) time.Time {
	looksBack, wait := longest, time.Duration(0)
	if comesBack {
		looksBack, wait = longest-secondWeekOver, secondWeekOver
	}
	days := n / p.perDay
	if p.perDay == 0 || days*24 > looksBack.Hours() {
		return time.Time{}
	}
	return p.since.Add(time.Duration(days*24*float64(time.Hour)) + wait)
}

// roundUp leaves an estimate its first two digits, or it looks like a count.
func roundUp(n float64) int64 {
	unit := math.Pow(10, max(0, math.Floor(math.Log10(n))-1))
	return int64(math.Ceil(n/unit) * unit)
}

// Obstacle is why nobody at all counts for an idea, so that more people wouldn't help.
type Obstacle int

const (
	NoObstacle Obstacle = iota
	TooNew              // pug is so new in the project that everybody still looks new
	NoCookies           // all visitors come without cookies, so nobody can be recognized later
)

// ObstacleTo returns why nobody at all counted in the last test of an idea about coming back, and from when on a new test can
// have somebody in it, which can have passed since. A test that doesn't say when it ran counts as one before that. The app's
// page has the same rule, and an assistant has to say what people read there.
func ObstacleTo(idea *ideasv1.Idea) (Obstacle, time.Time) {
	test := idea.GetTest()
	if !idea.GetOutcome().HasSecondWeekReturn() || test.GetVerdict() != ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE {
		return NoObstacle, time.Time{}
	}
	if !test.HasCountingStartTime() {
		if test.GetCookielessCount() > 0 {
			return NoCookies, time.Time{}
		}
		return NoObstacle, time.Time{} // nobody came at all
	}
	// A test looks at whole days. The first who count can be in one from the day after the end of their second week on.
	until := test.GetCountingStartTime().AsTime().Add(secondWeekOver + day)
	if test.GetArrivalCount() == 0 && until.After(test.GetTestTime().AsTime()) {
		return TooNew, until
	}
	return NoObstacle, time.Time{}
}

// settle is an idea's test after a new look at people, by what the last one said. A verdict stays until the numbers say
// otherwise just as clearly, or it would go back and forth from night to night.
func settle(before *ideasv1.IdeaTest, f found, at time.Time) *ideasv1.IdeaTest {
	was := before.GetVerdict()
	out := ideasv1.IdeaTest_builder{TestTime: timestamppb.New(at), UsualStep: &f.usualStep}.Build()
	heldUp := before.GetHeldUp()
	// That almost everybody did it says nothing of what it does. Once that isn't so any more, it's all open again.
	open := was == ideasv1.Verdict_VERDICT_ALMOST_EVERYBODY
	switch {
	case answers(was, f.later.verdict):
		// Nobody can have looked at them before, so from now on only they count.
		out.SetComparison(f.later.comparison)
		out.SetEarlierComparison(cmp.Or(f.earlier.comparison, before.GetEarlierComparison(), ideasv1.Comparison_builder{DidCount: proto.Int64(0)}.Build()))
		heldUp = heldUp || !answered(was) && f.earlier.verdict == ideasv1.Verdict_VERDICT_HOLDS_UP
		out.SetVerdict(stopped(heldUp, f.later.verdict))
	case open || !before.HasEarlierComparison() && (answers(was, f.everybody.verdict) || !answered(was)):
		out.SetComparison(f.everybody.comparison)
		out.SetVerdict(stopped(heldUp, f.everybody.verdict))
	default:
		out.SetVerdict(was)
		out.SetComparison(before.GetComparison())
		out.SetComparisonTime(before.GetComparisonTime())
		if before.HasEarlierComparison() {
			out.SetEarlierComparison(before.GetEarlierComparison())
		}
	}
	out.SetHeldUp(heldUp || out.GetVerdict() == ideasv1.Verdict_VERDICT_HOLDS_UP)
	if !out.HasComparisonTime() {
		out.SetComparisonTime(out.GetTestTime())
	}
	if !answers(was, f.later.verdict) && f.later.comparison != nil {
		out.SetLaterComparison(f.later.comparison)
	}
	return out
}

// answered says whether an idea has an answer.
func answered(v ideasv1.Verdict) bool {
	return v != ideasv1.Verdict_VERDICT_UNSPECIFIED && v != ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE
}

// answers says whether a verdict is an answer for an idea about which pug said was. Being ahead, though not in one third,
// is none for one that held up: every third is a third of the people, and now and then one is behind by chance.
func answers(was, v ideasv1.Verdict) bool {
	if v == ideasv1.Verdict_VERDICT_NOT_THROUGHOUT && (was == ideasv1.Verdict_VERDICT_HOLDS_UP || was == ideasv1.Verdict_VERDICT_STOPPED_HOLDING_UP) {
		return false
	}
	return answered(v)
}

// stopped is v, or that an idea which held up stopped doing so when v says no.
func stopped(heldUp bool, v ideasv1.Verdict) ideasv1.Verdict {
	switch v {
	case ideasv1.Verdict_VERDICT_ONLY_KEEN, ideasv1.Verdict_VERDICT_NO_DIFFERENCE, ideasv1.Verdict_VERDICT_OTHER_WAY:
		if heldUp {
			return ideasv1.Verdict_VERDICT_STOPPED_HOLDING_UP
		}
	case ideasv1.Verdict_VERDICT_UNSPECIFIED, ideasv1.Verdict_VERDICT_HOLDS_UP, ideasv1.Verdict_VERDICT_NOT_THROUGHOUT,
		ideasv1.Verdict_VERDICT_ALMOST_EVERYBODY, ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE, ideasv1.Verdict_VERDICT_STOPPED_HOLDING_UP,
		ideasv1.Verdict_VERDICT_CANNOT_TELL:
	}
	return v
}
