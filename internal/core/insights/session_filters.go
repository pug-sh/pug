package insights

import (
	"github.com/pug-sh/pug/internal/attribution"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// sessionFilters makes two conditions of a session query's filter groups. chosen is for HAVING: it holds for the sessions
// that the filters choose, each of which is then measured over all its events in scope, not only over those that pass. The
// filters are asked one by one (sessionFilter), so two of them can hold for two different events.
//
// sites is for WHERE, and leaves out events on other sites than the filters ask for. A dashboard's filter on $hostname has
// to give one site's own numbers, for sessions as for the page views beside them, and some visits go from one site to
// another. In an "or" with something else it leaves out nothing.
func sessionFilters(spec *insightsv1.InsightQuerySpec, projectID string) (sites, chosen chq.Condition, err error) {
	groups, op := spec.GetFilterGroups(), spec.GetFilterGroupsOperator()
	chosen, err = joinFilterGroups(groups, op, func(f *commonv1.PropertyFilter) (chq.Condition, error) {
		return sessionFilter(f, projectID)
	})
	if err != nil {
		return chq.Condition{}, chq.Condition{}, err
	}
	sites, err = joinFilterGroups(groups, op, func(f *commonv1.PropertyFilter) (chq.Condition, error) {
		if f.GetProperty() != attribution.PropHostname || ofPerson(f) {
			return chq.Condition{}, nil
		}
		return chq.PropertyCondition(f, projectID)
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

func ofPerson(f *commonv1.PropertyFilter) bool {
	return f.GetSource() == commonv1.PropertySource_PROPERTY_SOURCE_PROFILE
}

// isSource reports whether f asks where a visitor came from. On many sites, only the first page view of a visit says so,
// and one from an ad halfway doesn't change it.
func isSource(f *commonv1.PropertyFilter) bool {
	switch f.GetProperty() {
	case attribution.PropReferrer, attribution.PropReferrerDomain, attribution.PropChannel, attribution.PropUTMSource,
		attribution.PropUTMMedium, attribution.PropUTMCampaign, attribution.PropUTMTerm, attribution.PropUTMContent:
		return !ofPerson(f)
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
