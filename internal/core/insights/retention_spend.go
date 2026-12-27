package insights

import (
	"fmt"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// retentionSpendQuery asks for what was spent before to on the people who joined in each bucket, as the
// spend of retentionTotalsRows. It belongs to no person, so filter_groups and include_cookieless leave it alone.
func retentionSpendQuery(req *insightsv1.QueryRequest, projectID string, to time.Time) (string, []any, error) {
	spec := req.GetSpec()
	spend := spec.GetRetentionSpend()
	event, err := chq.EventConditionAliased([]*commonv1.EventFilter{spend.GetEvent()}, projectID, "e")
	if err != nil {
		return "", nil, fmt.Errorf("retention_spend: %w", err)
	}
	bucket, err := bucketExpr(req.GetGranularity(), "occur_time", req.GetTimezone())
	if err != nil {
		return "", nil, err
	}
	amount, currency := amountExprs(spend.GetAmountProperty())
	// With FINAL, a day's spend that is sent again with the same event_id replaces the first.
	spent := chq.NewQuery().
		Select("e.occur_time AS occur_time", currency+" AS currency", amount+" AS amount").
		From("events e FINAL").
		Where(
			chq.Eq("e.project_id", projectID),
			event,
			chq.Gte("e.occur_time", req.GetTimeRange().GetFrom().AsTime()),
			chq.Lt("e.occur_time", to),
			botExclusionCond(excludeBots(spec), "e"),
		)
	q := chq.NewQuery().
		Select(bucket+" AS bucket_time", "if(isFinite(amount), currency, '') AS code",
			"sumIf(amount, isFinite(amount)) AS spend", "toInt64(countIf(NOT isFinite(amount))) AS skipped_count").
		From("spent").
		GroupBy("bucket_time", "code")
	properties := spend.GetBreakdownProperties()
	if len(properties) == 0 {
		properties = breakdownProps(spec.GetBreakdowns())
	}
	for i, property := range properties {
		breakdown := fmt.Sprintf("breakdown_%d", i)
		spent.Select(chq.PropertyExprAliased(property, "e") + " AS " + breakdown)
		q.Select(breakdown).GroupBy(breakdown)
	}
	return q.With("spent", spent).
		WithPrewhereIfFinal().WithQueryCache(analyticsCacheTTL).WithSpillThreshold(insightsSpillThresholdBytes).Build()
}

// amountExprs read property as an amount, NaN when it has none, and the three-letter code in currency, if there is one.
func amountExprs(property string) (amount, currency string) {
	return "ifNull(toFloat64OrNull(" + chq.PropertyExprAliased(property, "e") + "), nan)",
		"extract(upper(" + chq.PropertyExprAliased("currency", "e") + "), '^[A-Z][A-Z][A-Z]$')"
}
