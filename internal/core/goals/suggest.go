package goals

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

const (
	// maxSuggestions is the most that Suggest returns.
	maxSuggestions = 10
	// minSuggested is the fewest visitors who did something after arriving for Suggest to return it.
	minSuggested = 5
	// maxNameRunes is the most characters of a goal's name.
	maxNameRunes = 40
	// maxValueRunes is the most characters of a filter's value, and of an event's.
	maxValueRunes = 1024
)

// NotSuggested are the kinds that say nothing of what a visitor wanted. A form's events mostly name no form, and sending
// one isn't having it accepted. An app's screens would take most of the places. Its install isn't here: it comes before the
// first screen, so it is suggested only for visitors of the project's site.
var NotSuggested = []string{
	"scroll", "rage_click", "dead_click", "crawler_request", "form_start", "form_submit",
	"screen_view", "app_open", "app_close", "app_update", "app_backgrounded", "app_foregrounded", "app_crashed",
	"notification_received", "notification_dismissed", "ad_impression", "mcp_tools_listed", "mcp_user_input_requested",
}

// Suggestion is something visitors did that could be a goal.
type Suggestion struct {
	DisplayName string
	Event       *commonv1.EventFilter
	Counts      Counts
	// LooksLikeGoal is pug's guess at whether the project wants it.
	LooksLikeGoal bool
}

// Suggest returns up to maxSuggestions things that minSuggested visitors or more did after arriving, over the last
// countDays days: first what looks like a goal, then what the most of them did. It leaves out the project's goals, the page
// that is only the site's root, long clicked texts, which are no button's, what comes by itself, such as a heartbeat, and
// what has nothing to name it by. Each has a name of its own, which none of the project's goals has, so any of them can be set.
func (s *Service) Suggest(ctx context.Context, projectID string, now time.Time) ([]Suggestion, error) {
	set, err := s.List(ctx, projectID)
	if err != nil {
		return nil, err
	}
	click, byItself := wantedClick(), ComesByItself("e.kind")
	// Clicks are read apart: only theirs needs an event's properties, which are most of what there is to read.
	done := chq.UnionAll(
		doneBy(projectID, now).
			Select("e.kind AS kind", "if(e.kind = 'page_view', trimRight(e.pathname, '/'), e.kind) AS what", "0 AS wanted").
			Where(
				chq.RawCond("NOT has(?, e.kind)", append([]string{"click"}, NotSuggested...)),
				// ComesByItself matches pug's own page view too, and that one says which page somebody opened.
				chq.Or(chq.Eq("e.kind", "page_view"), chq.RawCond("NOT "+byItself.SQL(), byItself.Args()...)),
				// suggested's paths don't match one with two slashes at its end.
				chq.RawCond("(e.kind != 'page_view' OR NOT endsWith(e.pathname, '//'))"),
			),
		doneBy(projectID, now).
			Select("e.kind AS kind", chq.PropertyExprAliased("text", "e")+" AS what").
			SelectExpr(click.SQL()+" AS wanted", click.Args()...).
			Where(chq.Eq("e.kind", "click"), chq.RawCond("lengthUTF8(what) <= ?", MaxActionRunes)),
	)
	// Once for each kind and each page, not for each event.
	guess := chq.Or(conversion("kind"), chq.And(chq.Eq("kind", "page_view"), goalPage("what")))
	query, args, err := afterArriving(projectID, now, done, "kind", "what").
		SelectExpr("max(wanted) OR "+guess.SQL()+" AS looks_like_goal", guess.Args()...).
		Having("trimBoth(what) != ''").
		Having("isValidUTF8(what)"). // a URL can hold any bytes, and an answer with others couldn't be sent
		HavingExpr("after_arriving >= ?", minSuggested).
		OrderBy("looks_like_goal DESC", "after_arriving DESC", "kind", "what").
		Limit(maxSuggestions + MaxPerProject). // the project's goals may be among them
		Build()
	if err != nil {
		return nil, queryError(ctx, "suggest", err)
	}
	taken := make(map[string]bool)
	for _, g := range set {
		taken[strings.ToLower(g.DisplayName)] = true
	}
	var found []Suggestion
	err = s.ch.EachRow(ctx, "goal suggestions", projectID, query, args, func(rows driver.Rows) error {
		var (
			kind, what              string
			visitors, afterArriving uint64
			looksLikeGoal           uint8
		)
		if err := rows.Scan(&kind, &what, &visitors, &afterArriving, &looksLikeGoal); err != nil {
			return err
		}
		name, event := suggested(kind, what)
		if name == "" || slices.ContainsFunc(set, func(g Goal) bool { return sameEvents(g.Event, event, projectID) }) {
			return nil
		}
		found = append(found, Suggestion{
			DisplayName:   freeName(name, kind, taken),
			Event:         event,
			Counts:        Counts{Visitors: int64(visitors), AfterArriving: int64(afterArriving)},
			LooksLikeGoal: looksLikeGoal != 0,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return found[:min(len(found), maxSuggestions)], nil
}

// sameEvents reports whether the same events reach a and b. It compares what they match, not how they were written: an
// assistant may leave out a filter's source, which a suggestion names, or send a page's two paths the other way round.
func sameEvents(a, b *commonv1.EventFilter, projectID string) bool {
	x, errA := Condition(sortValues(a), projectID)
	y, errB := Condition(sortValues(b), projectID)
	return errA == nil && errB == nil && reflect.DeepEqual(x, y)
}

// sortValues is a copy of event with the values of its IN filters sorted.
func sortValues(event *commonv1.EventFilter) *commonv1.EventFilter {
	event = proto.CloneOf(event)
	for _, f := range event.GetFilters() {
		if f.GetOperator() == commonv1.FilterOperator_FILTER_OPERATOR_IN {
			f.SetValues(slices.Sorted(slices.Values(f.GetValues())))
		}
	}
	return event
}

// suggested names what visitors did, and is the event that matches it: a page by its path, a click by its text, and any
// other event by its kind. The name is "" when there is nothing to make one of, as in a button's text of no-break spaces.
func suggested(kind, what string) (name string, event *commonv1.EventFilter) {
	switch kind {
	case "page_view":
		event = EventFor(kind, "$pathname", what)
	case "click":
		event = EventFor(kind, "text", what)
	default:
		event = EventFor(kind, "", "")
		words := strings.FieldsFunc(what, func(r rune) bool { return r == '_' || r == '-' || r == '.' })
		what = strings.Join(words, " ")
		if first, size := utf8.DecodeRuneInString(what); size > 0 {
			what = string(unicode.ToUpper(first)) + what[size:]
		}
	}
	return cleanName(what), event
}

// EventFor is the event that a goal or an idea has when it is about a kind, or about what one of its properties says, unless
// property is "". A page is the same one with a slash at its path's end and without.
func EventFor(kind, property, value string) *commonv1.EventFilter {
	event := commonv1.EventFilter_builder{Kind: &kind}.Build()
	filter := commonv1.PropertyFilter_builder{Property: &property}
	switch property {
	case "":
		return event
	case "$pathname":
		path := strings.TrimSuffix(value, "/")
		filter.Operator, filter.Source = commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(), commonv1.PropertySource_PROPERTY_SOURCE_AUTO.Enum()
		if path != "" { // or it is the home page
			filter.Values = append(filter.Values, path)
		}
		if utf8.RuneCountInString(path) < maxValueRunes {
			filter.Values = append(filter.Values, path+"/")
		}
	default:
		filter.Operator, filter.Source = commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM.Enum()
		filter.Value = &value
	}
	event.SetFilters([]*commonv1.PropertyFilter{filter.Build()})
	return event
}

// freeName is name, or if taken has it, name with what it is: "Sign up (button)", then "Sign up (button 2)". It adds the
// result to taken. Names that differ only in case count as one, since they read alike in a note.
func freeName(name, kind string, taken map[string]bool) string {
	what := "event"
	switch kind {
	case "page_view":
		what = "page"
	case "click":
		what = "button"
	}
	free, suffix := name, " ("+what+")"
	for n := 2; taken[strings.ToLower(free)]; n++ {
		free = cut(name, maxNameRunes-len(suffix)) + suffix
		suffix = fmt.Sprintf(" (%s %d)", what, n)
	}
	taken[strings.ToLower(free)] = true
	return free
}

// cleanName is s as a goal's name: on one line, with no control characters, and of at most maxNameRunes characters.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	return cut(strings.Join(strings.Fields(s), " "), maxNameRunes)
}

// cut is s, or its first n characters without a space at their end when it has more.
func cut(s string, n int) string {
	if runes := []rune(s); len(runes) > n {
		return strings.TrimSpace(string(runes[:n]))
	}
	return s
}
