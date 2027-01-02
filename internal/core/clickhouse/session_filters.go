package clickhouse

import (
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/attribution"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

// SessionMargin is how much further than its own dates a query reads sessions, on either side, to see them whole. The web
// and mobile SDKs cap a session at 24 hours by default.
const SessionMargin = 24 * time.Hour

// pageKinds are the events that are a session's pages and screens.
var pageKinds = []string{"page_view", "screen_view"}

// HasSession holds for an event of a session. Those without one, as a server sends them, share an empty id.
var HasSession = Neq("session_id", uuid.Nil.String())

// Span is the time from From until To.
type Span struct{ From, To time.Time }

// OfSession reports whether f asks for the page or screen that a session began or ended on. It holds for every event of a
// session, or for none.
func OfSession(f *commonv1.PropertyFilter) bool {
	return f.GetSource() == commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY ||
		f.GetSource() == commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT
}

// OfEvent reports whether f asks about an event itself, and not about who did it or about its session.
func OfEvent(f *commonv1.PropertyFilter) bool {
	return f.GetSource() != commonv1.PropertySource_PROPERTY_SOURCE_PROFILE && !OfSession(f)
}

// OfSite reports whether f keeps events by the site they happened on.
func OfSite(f *commonv1.PropertyFilter) bool {
	return f.GetProperty() == attribution.PropHostname && OfEvent(f)
}

// SessionPage is f, which goes by a session (OfSession), as a condition on the session's pages and screens as one group:
// whether the first of them passes it, or the last.
func SessionPage(f *commonv1.PropertyFilter) (Condition, error) {
	cond, err := eventPropertyCondition(f, "")
	if err != nil {
		return Condition{}, err
	}
	pick := "argMin"
	if f.GetSource() == commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT {
		pick = "argMax"
	}
	// On a page without a number, a filter by numbers is NULL, and both would pass over that page to the next.
	return RawCond(pick+"(ifNull("+cond.SQL()+", 0), occur_time) = 1", cond.Args()...), nil
}

// SessionLookUp finds the sessions that a query's events are of. They are the project's, in the spans that the query reads
// events in and SessionMargin around them, by what they did on the sites that it keeps events of. A passive page is none of a
// session's. Alias is the query's name for its events. A query that reads the newest copy of each event alone, with FINAL, sets
// Newest, so that the look-up does.
type SessionLookUp struct {
	ProjectID, Alias string
	Spans            []Span
	Sites            Condition
	Newest           bool
}

// Condition keeps the events of the sessions whose pages hold for, which is made of SessionPage conditions. It never keeps
// an event without a session, nor one of a session without any page or screen.
func (s SessionLookUp) Condition(pages Condition) (Condition, error) {
	if len(s.Spans) == 0 {
		return Condition{}, errors.New("a filter by where a session began or ended needs a time range")
	}
	events := "events"
	if s.Newest {
		events += " FINAL"
	}
	sql, args, err := NewQuery().
		Select("session_id").
		From(events).
		Where(
			Eq("project_id", s.ProjectID),
			In("kind", pageKinds),
			Active(""),
			HasSession,
			around(s.Spans, SessionMargin),
			s.Sites,
		).
		GroupBy("session_id").
		HavingExpr(pages.SQL(), pages.Args()...).
		Build()
	if err != nil {
		return Condition{}, err
	}
	return RawCond(tablePrefix(s.Alias)+"session_id IN ("+sql+")", args...), nil
}

// around holds from margin before each span until margin after it. Spans that then meet are one.
func around(spans []Span, margin time.Duration) Condition {
	spans = slices.SortedFunc(slices.Values(spans), func(a, b Span) int { return a.From.Compare(b.From) })
	var wide []Span
	for _, s := range spans {
		s = Span{s.From.Add(-margin), s.To.Add(margin)}
		if last := len(wide) - 1; last >= 0 && !s.From.After(wide[last].To) {
			if s.To.After(wide[last].To) {
				wide[last].To = s.To
			}
			continue
		}
		wide = append(wide, s)
	}
	conds := make([]Condition, len(wide))
	for i, s := range wide {
		conds[i] = And(Gte("occur_time", s.From), Lt("occur_time", s.To))
	}
	return Or(conds...)
}

// EventFilters joins filters on a query's events by "and", those by their sessions included. spans are when the query reads
// its events, and alias is its name for them.
func EventFilters(filters []*commonv1.PropertyFilter, projectID, alias string, spans ...Span) (Condition, error) {
	var conds, sites, pages []Condition
	for _, f := range filters {
		if OfSession(f) {
			page, err := SessionPage(f)
			if err != nil {
				return Condition{}, err
			}
			pages = append(pages, page)
			continue
		}
		cond, err := PropertyConditionAliased(f, projectID, alias)
		if err != nil {
			return Condition{}, err
		}
		conds = append(conds, cond)
		if OfSite(f) {
			site, err := PropertyCondition(f, projectID)
			if err != nil {
				return Condition{}, err
			}
			sites = append(sites, site)
		}
	}
	if len(pages) > 0 {
		ofSessions, err := SessionLookUp{ProjectID: projectID, Alias: alias, Spans: spans, Sites: And(sites...)}.Condition(And(pages...))
		if err != nil {
			return Condition{}, err
		}
		conds = append(conds, ofSessions)
	}
	return And(conds...), nil
}
