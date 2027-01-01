package insights

import (
	"fmt"

	"github.com/pug-sh/pug/internal/attribution"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// filterParts are what filters ask of an event, or of a session as a group of events (own), and what they ask of the pages
// that its session began and ended on (pages). Both have to hold, and an empty one does.
type filterParts struct{ own, pages chq.Condition }

// condition is p as one condition, the sessions with such pages found by look.
func (p filterParts) condition(look chq.SessionLookUp) (chq.Condition, error) {
	if p.pages.IsZero() {
		return p.own, nil
	}
	ofSessions, err := look.Condition(p.pages)
	if err != nil {
		return chq.Condition{}, err
	}
	return chq.And(p.own, ofSessions), nil
}

// joinParts joins parts by op. What they ask of pages stays one condition, so that sessions are looked up once. In an "or"
// that is so for the parts that ask for nothing else.
func joinParts(op commonv1.LogicalOperator, parts []filterParts, look chq.SessionLookUp) (filterParts, error) {
	var own, pages []chq.Condition
	if op != commonv1.LogicalOperator_LOGICAL_OPERATOR_OR {
		for _, p := range parts {
			own, pages = append(own, p.own), append(pages, p.pages)
		}
		return filterParts{own: chq.And(own...), pages: chq.And(pages...)}, nil
	}
	for _, p := range parts {
		if p.own.IsZero() && !p.pages.IsZero() {
			pages = append(pages, p.pages)
			continue
		}
		cond, err := p.condition(look)
		if err != nil {
			return filterParts{}, err
		}
		if cond.IsZero() {
			return filterParts{}, nil // it always holds, and so does an "or" with it
		}
		own = append(own, cond)
	}
	either := filterParts{pages: chq.Or(pages...)}
	if len(own) == 0 {
		return either, nil
	}
	ofSessions, err := either.condition(look)
	if err != nil {
		return filterParts{}, err
	}
	return filterParts{own: chq.Or(append(own, ofSessions)...)}, nil
}

// joinFilterGroups joins what ask makes of each filter, by the operators of the groups and groupsOp between them.
func joinFilterGroups(
	groups []*insightsv1.FilterGroup,
	groupsOp commonv1.LogicalOperator,
	look chq.SessionLookUp,
	ask func(*commonv1.PropertyFilter) (filterParts, error),
) (chq.Condition, error) {
	joined := make([]filterParts, len(groups))
	for i, g := range groups {
		if len(g.GetFilters()) == 0 {
			return chq.Condition{}, fmt.Errorf("filter_groups[%d]: group must contain at least one filter", i)
		}
		parts := make([]filterParts, len(g.GetFilters()))
		for j, f := range g.GetFilters() {
			var err error
			if parts[j], err = ask(f); err != nil {
				return chq.Condition{}, fmt.Errorf("filter_groups[%d]: filters[%d]: %w", i, j, err)
			}
		}
		var err error
		if joined[i], err = joinParts(g.GetOperator(), parts, look); err != nil {
			return chq.Condition{}, fmt.Errorf("filter_groups[%d]: %w", i, err)
		}
	}
	all, err := joinParts(groupsOp, joined, look)
	if err != nil {
		return chq.Condition{}, fmt.Errorf("filter_groups: %w", err)
	}
	return all.condition(look)
}

// buildTopLevelFilterCondition makes one condition on a project's events of filter groups. alias is the query's name for its
// events, empty for none, and reads are when it reads them, around which the sessions are that they can be of.
func buildTopLevelFilterCondition(
	groups []*insightsv1.FilterGroup,
	groupsOp commonv1.LogicalOperator,
	projectID, alias string,
	reads ...chq.Span,
) (chq.Condition, error) {
	return filterCondition(groups, groupsOp, chq.SessionLookUp{ProjectID: projectID, Alias: alias, Spans: reads})
}

// newestFilterCondition is buildTopLevelFilterCondition for a query that reads "events e FINAL".
func newestFilterCondition(spec *insightsv1.InsightQuerySpec, projectID string, reads chq.Span) (chq.Condition, error) {
	look := chq.SessionLookUp{ProjectID: projectID, Alias: "e", Spans: []chq.Span{reads}, Newest: true}
	return filterCondition(spec.GetFilterGroups(), spec.GetFilterGroupsOperator(), look)
}

// filterCondition makes one condition of filter groups on the events that look finds the sessions of.
func filterCondition(groups []*insightsv1.FilterGroup, groupsOp commonv1.LogicalOperator, look chq.SessionLookUp) (chq.Condition, error) {
	var err error
	if look.Sites, err = siteCondition(groups, groupsOp, look.ProjectID); err != nil {
		return chq.Condition{}, err
	}
	return joinFilterGroups(groups, groupsOp, look, func(f *commonv1.PropertyFilter) (filterParts, error) {
		if chq.OfSession(f) {
			page, err := chq.SessionPage(f)
			return filterParts{pages: page}, err
		}
		own, err := chq.PropertyConditionAliased(f, look.ProjectID, look.Alias)
		return filterParts{own: own}, err
	})
}

// siteCondition keeps the events on the sites that filter groups ask for. In an "or" with something else it leaves out
// nothing.
func siteCondition(groups []*insightsv1.FilterGroup, groupsOp commonv1.LogicalOperator, projectID string) (chq.Condition, error) {
	return joinFilterGroups(groups, groupsOp, chq.SessionLookUp{}, func(f *commonv1.PropertyFilter) (filterParts, error) {
		if !chq.OfSite(f) {
			return filterParts{}, nil
		}
		site, err := chq.PropertyCondition(f, projectID)
		return filterParts{own: site}, err
	})
}

// requested is the time that req asks about.
func requested(req interface{ GetTimeRange() *commonv1.TimeRange }) chq.Span {
	return chq.Span{From: req.GetTimeRange().GetFrom().AsTime(), To: req.GetTimeRange().GetTo().AsTime()}
}

// sessionFilters makes two conditions of the filter groups of a session query, which reads sessions in reads and
// chq.SessionMargin around it. chosen is for HAVING: it holds for the sessions that the filters choose, each of which is then
// measured over all its events in scope, not only over those that pass. The filters are asked one by one (sessionFilter), so
// two of them can hold for two different events.
//
// sites is for WHERE, and leaves out events on other sites than the filters ask for. A dashboard's filter on $hostname has
// to give one site's own numbers, for sessions as for the page views beside them, and some visits go from one site to
// another.
func sessionFilters(spec *insightsv1.InsightQuerySpec, projectID string, reads chq.Span) (sites, chosen chq.Condition, err error) {
	groups, op := spec.GetFilterGroups(), spec.GetFilterGroupsOperator()
	if sites, err = siteCondition(groups, op, projectID); err != nil {
		return chq.Condition{}, chq.Condition{}, err
	}
	look := chq.SessionLookUp{ProjectID: projectID, Spans: []chq.Span{reads}, Sites: sites}
	chosen, err = joinFilterGroups(groups, op, look, func(f *commonv1.PropertyFilter) (filterParts, error) {
		if chq.OfSession(f) {
			page, err := chq.SessionPage(f)
			return filterParts{pages: page}, err
		}
		own, err := sessionFilter(f, projectID)
		return filterParts{own: own}, err
	})
	return sites, chosen, err
}

// sessionFilter is f as a condition on a session. Where somebody came from is said by the session's first event, as in a
// breakdown. Of anything else, one event that passes is enough, unless f says what a session must not have: then all have to.
func sessionFilter(f *commonv1.PropertyFilter, projectID string) (chq.Condition, error) {
	cond, err := chq.PropertyCondition(f, projectID)
	if err != nil {
		return chq.Condition{}, err
	}
	sql := cond.SQL()
	switch {
	case isSource(f):
		// Without a number, a filter by numbers is NULL, and argMin would pass over that event to the next.
		sql = "argMin(ifNull(" + sql + ", 0), occur_time)"
	case forbids(f.GetOperator()):
		sql = "min(" + sql + ")"
	default:
		sql = "max(" + sql + ")"
	}
	return chq.RawCond(sql+" = 1", cond.Args()...), nil
}

// isSource reports whether f asks where a visitor came from. On many sites, only the first page view of a visit says so,
// and one from an ad halfway doesn't change it.
func isSource(f *commonv1.PropertyFilter) bool {
	switch f.GetProperty() {
	case attribution.PropReferrer, attribution.PropReferrerDomain, attribution.PropChannel, attribution.PropUTMSource,
		attribution.PropUTMMedium, attribution.PropUTMCampaign, attribution.PropUTMTerm, attribution.PropUTMContent:
		return chq.OfEvent(f)
	}
	return false
}

// forbids reports whether op says which value there must not be. NOT_BETWEEN asks for a number, one outside of two others.
func forbids(op commonv1.FilterOperator) bool {
	switch op {
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET:
		return true
	case commonv1.FilterOperator_FILTER_OPERATOR_UNSPECIFIED,
		commonv1.FilterOperator_FILTER_OPERATOR_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_IN,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_SET,
		commonv1.FilterOperator_FILTER_OPERATOR_LT,
		commonv1.FilterOperator_FILTER_OPERATOR_LTE,
		commonv1.FilterOperator_FILTER_OPERATOR_GT,
		commonv1.FilterOperator_FILTER_OPERATOR_GTE,
		commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN:
	}
	return false
}
