package insights

import (
	"fmt"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// FunnelAt says which of a funnel's people are asked for: those whose furthest step is from Min to Max. Steps count from
// 1. A Min of 0 is the first step and a Max of 0 the last. Breakdown narrows it to one part of a split funnel, by the
// value of each property, so to people who got to breakdown_step.
type FunnelAt struct {
	Min, Max  int
	Breakdown map[string]string
}

// withFunnelSettings is what a query over a funnel's rows runs under.
func withFunnelSettings(q *chq.Query) *chq.Query {
	return q.WithSpillThreshold(insightsSpillThresholdBytes).WithJoinDefaults()
}

// listedTries is how many of a person's tries a list names. The others are only counted.
const listedTries = 10

// FunnelPeople returns the people whom the funnel req counts at some of its steps, for profiles to list and count. The
// request goes the way it does in ExecuteQuery, and the rows are the ones the chart adds up, so the list and the chart
// can't disagree about anybody.
func (e *Executor) FunnelPeople(projectID string, req *insightsv1.QueryRequest, at FunnelAt, now time.Time) (*profiles.ListInsight, error) {
	req = e.rollup.queryWindow(req)
	scan, funnel, err := funnelRows(req, projectID, "who", now)
	if err != nil {
		return nil, err
	}
	if at.Max == 0 {
		at.Max = len(scan.steps)
	}
	if len(at.Breakdown) > 0 {
		at.Min = max(at.Min, scan.split) // before that step, nobody has a value
	}
	people := chq.NewQuery().
		With("funnel", funnel).
		From("funnel").
		Where(chq.Gte("level", max(at.Min, 1)), chq.Lte("level", at.Max))
	for i, bd := range req.GetSpec().GetBreakdowns() {
		if value, ok := at.Breakdown[bd.GetProperty()]; ok {
			people.Where(chq.Eq(fmt.Sprintf("breakdown_%d", i), value))
		}
	}
	if scan.value == "" {
		people.Select("who AS person_id", "toUInt64(1) AS tries", "CAST([], 'Array(String)') AS try_values")
	} else {
		// All events of a try have the same person and the same value.
		funnel.Select("any("+scan.person+") AS person", "any("+scan.value+") AS value").
			SelectExpr("minIf(e.occur_time, "+scan.steps[0].SQL()+") AS began", scan.steps[0].Args()...)
		people.Select("person AS person_id", "count() AS tries",
			fmt.Sprintf("arrayMap(t -> t.2, groupArraySorted(%d)((began, value))) AS try_values", listedTries)).
			GroupBy("person_id")
	}
	return &profiles.ListInsight{Of: "funnel", People: people, Settings: withFunnelSettings}, nil
}

// FunnelPeople is Executor.FunnelPeople. The saved events of req have to be filled in.
func (s *Service) FunnelPeople(projectID string, req *insightsv1.QueryRequest, at FunnelAt, now time.Time) (*profiles.ListInsight, error) {
	return s.executor.FunnelPeople(projectID, req, at, now)
}
