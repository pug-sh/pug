package ideas

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/goals"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

const (
	// fewestTry is how many people have to have done something for a search to try it. What somebody on the team does every day has
	// as many arrivals.
	fewestTry = 100
	// mostTried is how many things a search tries. Each one more makes all of them need more people.
	mostTried = 60
	// fewestKnown is how many arrivals have to have done something for a search to hear of it, and mostKnown of how many such events
	// it hears, of how many pages and of how many buttons. What few do tells how long an answer will take, and what nearly everybody
	// does can be a step to a goal.
	fewestKnown, mostKnown = 10, 200
	// mostHashes is how many of those who did something are compared with those who did something else.
	mostHashes = 1000
	// samePeople is how much two things overlap that are two names for one.
	samePeople = 0.9
)

// unasked are the kinds that nobody can be asked to do and whose names don't say so: what says nothing of what somebody did,
// and what others do, or what happens by itself. Those of events that are passive aren't among them, as none of those is tried.
var unasked = slices.Concat(goals.NotSuggested, silent, []string{
	"subscription_changed", "subscription_resumed",
	"chat_archived", "chat_unarchived", "chat_member_role_changed", "chat_message_edited",
	"support_ticket_created", "workspace_role_changed",
})

// These match what nobody can be asked to do, beside what doesn't say what somebody did.
const (
	// undone matches the words of something that went wrong, or was called off, undone or only renewed, as goals.InWords has them.
	undone = `(?i)` + goals.UndoneWords + `|disconnect|disabl|revok|\bun(link|subscri|follow|install|pin)|\bleft\b|\bpaus|\bmuted?\b|renew`
	// onlyThere matches the whole text of a button that means something only where it stands.
	onlyThere = `(?i)^[^\pL]*(save|submit|apply|edit|add|send|select|choose|verify)[^\pL]*$`
	// iconName matches the name of an icon in a font, which is the text of a button that shows one: arrow_back.
	iconName = `^[a-z]+(_[a-z]+)+$`
)

var isUndone, isOnlyThere, isIconName = regexp.MustCompile(undone), regexp.MustCompile(onlyThere), regexp.MustCompile(iconName)

// askable reports whether people can be asked to do it, going by its name. It goes without the kinds of unasked.
func (t thing) askable() bool {
	switch {
	case !t.saysWhat():
		return false
	case t.isEvent():
		return !isUndone.MatchString(goals.InWords(t.kind))
	case t.kind == "click":
		return !isUndone.MatchString(goals.InWords(t.value)) && !isOnlyThere.MatchString(t.value) && !isIconName.MatchString(t.value)
	default:
		return true // a page can be about such things
	}
}

// candidate is something people did that a search may try.
type candidate struct {
	thing
	did    side
	people float64   // who did it, each of them once
	last   time.Time // when somebody last did it
	some   []uint64  // who did it, as the lowest mostHashes of their hashes. Its last bit is whether they had a page view that day
}

// overlap is how many of those who did one of two things did both, from 0 to 1. Pages and buttons are only on a website, so
// beside one of them only those count who were there.
func (c candidate) overlap(o candidate) float64 {
	known := uint64(math.MaxUint64) // up to this hash it is known who did each
	for _, some := range [][]uint64{c.some, o.some} {
		if len(some) == mostHashes {
			known = min(known, some[mostHashes-1])
		}
	}
	onSite := !c.isEvent() || !o.isEvent()
	counts := func(hash uint64) bool { return hash <= known && (!onSite || hash&1 == 1) }
	both, either := 0, 0
	for _, hash := range c.some {
		if counts(hash) {
			either++
		}
	}
	for _, hash := range o.some {
		if !counts(hash) {
			continue
		}
		if _, did := slices.BinarySearch(c.some, hash); did {
			both++
		} else {
			either++
		}
	}
	return float64(both) / float64(max(1, either))
}

// isOutcome reports whether it is another name for reaching a goal: nearly everybody who did it did that, and the other way
// round.
func (c candidate) isOutcome(n counted) bool {
	reached := n.came.reached
	if !c.isEvent() {
		reached = n.onSite.reached
	}
	return c.did.reached >= samePeople*(c.did.n()+reached-c.did.reached)
}

// candidates are the things that fewestKnown or more of the arrivals did before they reached the outcome, and that people can
// be asked to do: events first, then pages and buttons, and of each what the most of them did. Landing on a page isn't opening
// it, and nobody did what came while they were away. An app's screens aren't among them, as with the suggestions for goals.
func (s *Service) candidates(ctx context.Context, q question) ([]candidate, error) {
	query, last := q.starting()
	// Clicks are read apart: only theirs needs an event's properties, which are most of what there is to read.
	text, id, class := chq.PropertyExprAliased("text", "e"), chq.PropertyExprAliased("id", "e"), chq.PropertyExprAliased("class", "e")
	byItself := goals.ComesByItself("e.kind")
	query.
		WithUnion("things", chq.UnionAll(
			q.scan(q.from, last).
				Select("if(e.kind = 'page_view', trimRight(e.pathname, '/'), e.kind) AS what").
				Where(
					chq.Active("e"),
					chq.RawCond("NOT has(?, e.kind)", append([]string{"click"}, unasked...)),
					chq.Or(chq.Eq("e.kind", "page_view"), chq.RawCond("NOT "+byItself.SQL(), byItself.Args()...)),
					chq.RawCond("(e.kind != 'page_view' OR NOT endsWith(e.pathname, '//'))"), // which the path of no idea matches
				),
			q.scan(q.from, last, "click").
				Select(text+" AS what").
				Where(
					chq.Active("e"),
					chq.RawCond("lengthUTF8(what) <= ?", goals.MaxActionRunes),
					chq.RawCond("NOT match(concat("+id+", ' ', "+class+"), ?)", cookieBanner),
				),
		)).
		With("done", chq.NewQuery().
			Select("s.kind AS kind", "s.what AS what", "cityHash64(s.person) AS person", "any(c.reached) AS reached", "max(s.at) AS at",
				"2 * intDiv(cityHash64(s.person, s.day), 2) + any(c.site) AS who").
			From("things AS s INNER JOIN starts AS c ON c.person = s.person AND c.day = s.day").
			Where(chq.RawCond("s.at >= c.came AND s.at < c.ends")).
			GroupBy("s.person", "s.day", "s.kind", "s.what").
			Having("countIf((s.at, s.event) = c.landing) = 0"))
	query.
		Select("kind", "what", "countIf(reached)", "countIf(NOT reached)", "uniqExact(person)", "max(at)").
		SelectExpr(fmt.Sprintf("groupArraySorted(%d)(who)", mostHashes)).
		From("done").
		GroupBy("kind", "what").
		HavingExpr("count() >= ?", fewestKnown).
		OrderBy("kind IN ('page_view', 'click')", "count() DESC", "kind", "what").
		LimitBy(mostKnown, "if(kind IN ('page_view', 'click'), kind, '')")
	var out []candidate
	err := s.each(ctx, "what people did", q.projectID, query, func(rows driver.Rows) error {
		var (
			kind, what           string
			reached, not, people uint64
			last                 int64
			some                 []uint64
		)
		if err := rows.Scan(&kind, &what, &reached, &not, &people, &last, &some); err != nil {
			return err
		}
		c := candidate{kind: kind, did: side{float64(reached), float64(not)}, people: float64(people), last: time.UnixMilli(last).UTC(), some: some}
		if !c.isEvent() {
			c.property, c.value = property(kind), what
		}
		if c.askable() && c.storable() {
			out = append(out, c)
		}
		return nil
	})
	return out, err
}

// storable reports whether an idea can be about it: its name isn't too long, and holds no NUL, which jsonb can't store.
func (t thing) storable() bool {
	data, err := encode(t.event(), "event")
	return err == nil && !bytes.Contains(data, []byte(`\u0000`))
}

// event is a thing as an idea's event.
func (t thing) event() *commonv1.EventFilter { return goals.EventFor(t.kind, t.property, t.value) }

// property is what tells events of a kind apart when an idea is about some of them, and "" when it is about all.
func property(kind string) string {
	switch kind {
	case "page_view":
		return "$pathname"
	case "click":
		return "text"
	default:
		return ""
	}
}

// thingOf is the thing that an event is about, however it is written. It is false when the event is about several, or only about
// some of those who do one.
func thingOf(event *commonv1.EventFilter) (thing, bool) {
	t := thing{kind: event.GetKind()}
	filters := event.GetFilters()
	if len(filters) == 0 {
		return t, true
	}
	f := filters[0]
	t.property = property(t.kind)
	if len(filters) > 1 || t.property == "" || f.GetProperty() != t.property {
		return thing{}, false
	}
	var values []string // none for any other operator
	if op := f.GetOperator(); op == commonv1.FilterOperator_FILTER_OPERATOR_EQUALS {
		values = []string{f.GetValue()}
	} else if op == commonv1.FilterOperator_FILTER_OPERATOR_IN {
		values = slices.Clone(f.GetValues())
	}
	if t.kind == "page_view" { // which is the same with a slash at its path's end
		for i, path := range values {
			values[i] = cmp.Or(strings.TrimSuffix(path, "/"), "/")
		}
	}
	values = slices.Compact(values)
	if len(values) != 1 {
		return thing{}, false
	}
	t.value = values[0]
	return t, true
}

// could is what a search for an outcome could try of what it found among who came, if enough of them did it: at most 8 in 10 did,
// and somebody since a time. It leaves out the outcome, also under another name. theirs is what the project has as ideas of its
// own.
func could(found []candidate, who counted, since time.Time, outcome *ideasv1.Outcome, own []stored) (out, theirs []candidate) {
	var ideas []thing
	for _, idea := range own {
		if t, ok := thingOf(idea.GetEvent()); ok {
			ideas = append(ideas, t)
		}
	}
	goal, _ := thingOf(outcome.GetSameDayEvent().GetEvent())
	for _, c := range found {
		switch {
		case outcome.HasSameDayEvent() && (c.thing == goal || c.isOutcome(who)):
		case slices.Contains(ideas, c.thing):
			theirs = append(theirs, c)
		case c.did.n() <= nearlyAll*who.came.n() && !c.last.Before(since):
			out = append(out, c)
		}
	}
	return out, theirs
}

// choose is what it does try of that, the most done first: what fewest people or more did. It leaves out another name for an idea of
// the project's or for something it tries. Of two such names an event says the most and a button the least, and what was tried before
// goes on. Events have their places first, since a site has more pages than anybody could try.
func choose(possible, theirs []candidate, tried []thing, fewest float64) []candidate {
	rank := func(c candidate) int {
		switch {
		case c.isEvent():
			return 0
		case c.kind == "page_view":
			return 1
		default:
			return 2
		}
	}
	isNew := func(c candidate) int {
		if slices.Contains(tried, c.thing) {
			return 0
		}
		return 1
	}
	byMost := func(a, b candidate) int {
		return cmp.Or(cmp.Compare(b.did.n(), a.did.n()), cmp.Compare(a.kind, b.kind), cmp.Compare(a.value, b.value))
	}
	inTurn := slices.SortedFunc(slices.Values(possible), func(a, b candidate) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(isNew(a), isNew(b)), byMost(a, b))
	})
	var out []candidate
	for _, c := range inTurn {
		isSame := func(o candidate) bool { return c.overlap(o) >= samePeople }
		if len(out) < mostTried && c.people >= fewest && !slices.ContainsFunc(theirs, isSame) && !slices.ContainsFunc(out, isSame) {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, byMost)
	return out
}
