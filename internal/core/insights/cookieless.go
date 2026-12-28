package insights

import (
	"github.com/pug-sh/pug/internal/cookieless"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// excludeCookielessForAgg reports whether a query computing agg must exclude
// cookieless-prefixed distinct_ids: user-counting metrics exclude them by
// default (a daily-rotating id counts one human as a new user every day),
// while totals and aggregations of a property always count all traffic: a
// consent-rejector's pageview is still a pageview. The spec toggle re-admits
// them. Session metrics never consult this (they never read distinct_id).
// The switch is exhaustive over AggregationType rather than a two-member
// inclusion list, because the list form failed OPEN: an aggregation added to the
// proto and not considered here silently returned false, admitting cookieless
// ids into a metric that may well count people, and inflating user counts with
// no error at any layer. TestExcludeCookielessForAgg_IsExhaustive ranges over the enum, so
// adding a member without deciding here fails the build rather than shipping.
func excludeCookielessForAgg(spec *insightsv1.InsightQuerySpec, agg insightsv1.AggregationType) bool {
	if spec.GetIncludeCookieless() {
		return false
	}
	switch agg {
	// Counts or divides by people: a daily-rotating id is a new person every day.
	case insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS,
		insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG:
		return true
	// Counts events or event properties, never people. A consent-rejector's
	// pageview is still a pageview, so these must keep counting all traffic:
	// excluding here would UNDER-count, which is its own silent wrong answer.
	case insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED,
		insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL,
		insightsv1.AggregationType_AGGREGATION_TYPE_SUM,
		insightsv1.AggregationType_AGGREGATION_TYPE_AVG,
		insightsv1.AggregationType_AGGREGATION_TYPE_MIN,
		insightsv1.AggregationType_AGGREGATION_TYPE_MAX,
		insightsv1.AggregationType_AGGREGATION_TYPE_PERCENTILE,
		insightsv1.AggregationType_AGGREGATION_TYPE_TRIMMED_AVG,
		insightsv1.AggregationType_AGGREGATION_TYPE_MODE,
		insightsv1.AggregationType_AGGREGATION_TYPE_DISTINCT,
		insightsv1.AggregationType_AGGREGATION_TYPE_STDDEV:
		return false
	default:
		// Unreachable while the contract test passes. Excluding is the safer of
		// two wrong answers: it under-counts a volume metric visibly, where
		// including would over-count a people metric invisibly.
		return true
	}
}

// excludeCookielessForPersons is the person-based-insight variant: funnel,
// retention, user flow and USER-dimension top K resolve events per person,
// which a daily-rotating id structurally breaks across days (retention would be
// identically zero), so they exclude cookieless unless the spec opts in.
func excludeCookielessForPersons(spec *insightsv1.InsightQuerySpec) bool {
	return !spec.GetIncludeCookieless()
}

// cookielessExclusionCond is the raw-path predicate. alias "" targets an
// unaliased events scan; identity-joined scans pass "e", the raw events table
// under profiles.IdentityJoinedEvents, never a CTE sitting above that join,
// or the predicate filters already-aggregated rows. Returns the zero Condition
// when exclude is false, which Where skips.
func cookielessExclusionCond(exclude bool, alias string) chq.Condition {
	col := "distinct_id"
	if alias != "" {
		col = alias + ".distinct_id"
	}
	return chq.When(exclude, chq.RawCond("NOT startsWith("+col+", '"+cookieless.IDPrefix+"')"))
}
