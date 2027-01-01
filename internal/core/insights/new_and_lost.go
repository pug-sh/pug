package insights

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// newAndLost answers a NEW_AND_LOST request: how many people did an event for the first time ever, after a break or as in
// the period before, and how many of that one are lost. See docs/architecture/insights.md (New and lost).
func (e *Executor) newAndLost(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.NewAndLostResult, error) {
	loc, err := tzx.Load(req.GetTimezone())
	if err != nil {
		return nil, &InvalidQueryError{Message: err.Error(), err: err}
	}
	by, to := req.GetGranularity(), req.GetTimeRange().GetTo().AsTime()
	if to.After(now) {
		to = now
	}
	result := insightsv1.NewAndLostResult_builder{Granularity: by.Enum()}.Build()
	starts := chartBuckets(by, req.GetTimeRange().GetFrom().AsTime().In(loc), to)
	if len(starts) == 0 {
		return result, nil
	}
	first, last := starts[0], starts[len(starts)-1]
	end := chartBuckets(by, last, last.AddDate(0, 0, 32))[1]
	periods := map[int64]*insightsv1.NewAndLostPeriod{}
	shown := make([]*insightsv1.NewAndLostPeriod, len(starts))
	for i, start := range starts {
		shown[i] = insightsv1.NewAndLostPeriod_builder{
			Time:        timestamppb.New(start),
			NewCount:    proto.Int64(0),
			BackCount:   proto.Int64(0),
			StayedCount: proto.Int64(0),
			LostCount:   proto.Int64(0),
		}.Build()
		periods[periodNumber(by, start)] = shown[i]
	}
	if end.After(now) {
		shown[len(shown)-1].ClearLostCount() // who isn't there yet can still come
	}
	result.SetPeriods(shown)

	// Who stayed and who is lost in the first one depends on the one before it.
	before := chartBuckets(by, first.Add(-time.Millisecond), first)[0]
	sql, args, err := newAndLostQuery(req, projectID, before, end)
	if err != nil {
		return nil, buildQueryError(ctx, projectID, "new and lost", false, err)
	}
	err = e.ch.eachRow(ctx, "count new and lost", projectID, sql, args, func(rows driver.Rows) error {
		var number, isNew, back, stayed, lost int64
		var since time.Time
		if err := rows.Scan(&number, &isNew, &back, &stayed, &lost, &since); err != nil {
			return err
		}
		if number == 0 {
			result.SetHistoryStartTime(timestamppb.New(since))
		}
		if p, ok := periods[number]; ok {
			p.SetNewCount(isNew)
			p.SetBackCount(back)
			p.SetStayedCount(stayed)
			if p.HasLostCount() {
				p.SetLostCount(lost)
			}
		}
		return nil
	})
	if err != nil {
		return nil, queryFailed(err)
	}
	return result, nil
}

// newAndLostQuery counts the people who did req's event in each period from from to until. Its rows are (number, new, back,
// stayed, lost, since), numbered as periodNumber does. Row 0 is everybody who ever did it before until, and the only one
// whose since means anything: when they began to, but for the first of every 200, whose clocks can be years off.
func newAndLostQuery(req *insightsv1.QueryRequest, projectID string, from, until time.Time) (string, []any, error) {
	spec := req.GetSpec()
	event, err := buildEventConditionAliased(spec.GetEvents(), projectID, "e")
	if err != nil {
		return "", nil, err
	}
	filters, err := buildTopLevelFilterCondition(spec.GetFilterGroups(), spec.GetFilterGroupsOperator(), projectID, "e", chq.Span{From: from, To: until})
	if err != nil {
		return "", nil, err
	}
	number, err := periodNumberExpr(req.GetGranularity(), req.GetTimezone())
	if err != nil {
		return "", nil, err
	}

	// A filter can take one copy of an event and not the next, so it needs the newest one.
	scan := func(filtered bool, conds ...chq.Condition) *chq.Query {
		events := "events e"
		if filtered {
			events += " FINAL"
		}
		return chq.NewQuery().
			Select("any(e.project_id) AS project_id", "e.distinct_id AS distinct_id", "min(e.occur_time) AS first_time").
			From(events).
			Where(chq.Eq("e.project_id", projectID), event, cookielessExclusionCond(true, "e"), botExclusionCond(excludeBots(spec), "e")).
			Where(conds...).
			GroupBy("e.distinct_id")
	}
	did := "groupUniqArray(" + number("e.occur_time") + ") AS periods"
	if !filters.IsZero() {
		did = "groupUniqArrayIf(" + number("e.occur_time") + ", " + filters.SQL() + ") AS periods"
	}
	filtered := len(spec.GetEvents()[0].GetEvent().GetFilters()) > 0
	inside := scan(filtered || !filters.IsZero(), chq.Gte("e.occur_time", from), chq.Lt("e.occur_time", until)).
		SelectExpr(did, filters.Args()...)
	earlier := scan(filtered, chq.Lt("e.occur_time", from)).Select("[] AS periods")
	if event.IsZero() {
		// For any event, a small table has when everybody was first seen.
		seen := chq.Lt("first_time", until)
		earlier = chq.NewQuery().
			Select("any(e.project_id) AS project_id", "e.distinct_id AS distinct_id", "minMerge(e.first_seen_state) AS first_time", "[] AS periods").
			From("distinct_id_activity_states e").
			Where(chq.Eq("e.project_id", projectID), botExclusionCond(excludeBots(spec), "e")).
			GroupBy("e.distinct_id").
			HavingExpr(seen.SQL(), seen.Args()...)
	}

	return profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		WithUnion("ids", chq.UnionAll(inside, earlier)).
		With("people", chq.NewQuery().
			Select(
				profiles.IdentityUserKeyExpr()+" AS user_key",
				"min(e.first_time) AS first_ever",
				number("first_ever")+" AS first_period",
				"arraySort(groupUniqArrayArray(e.periods)) AS active",
				"arrayDifference(active) AS steps", // from the one before, 0 for the first
			).
			From(profiles.IdentityJoined("ids")).
			Where(chq.Eq("e.project_id", projectID)).
			GroupBy("user_key")).
		Select(
			"entry.1 AS number",
			"toInt64(countIf(entry.2 = 'new')) AS new_count",
			"toInt64(countIf(entry.2 = 'back')) AS back_count",
			"toInt64(countIf(entry.2 = 'stayed')) AS stayed_count",
			"toInt64(countIf(entry.2 = 'lost')) AS lost_count",
			"quantileExactIf(0.005)(first_ever, entry.2 = 'everybody') AS since",
		).
		From(`people ARRAY JOIN arrayConcat(
[(toInt64(0), 'everybody')],
arrayMap((p, step) -> (p, multiIf(p = first_period, 'new', step = 1, 'stayed', 'back')), active, steps),
arrayMap(p -> (p + 1, 'lost'), arrayFilter((p, step) -> step != 1, active, arrayRotateLeft(steps, 1)))
) AS entry`).
		GroupBy("number").
		WithJoinDefaults().WithPrewhereIfFinal().WithQueryCache(analyticsCacheTTL).WithSpillThreshold(insightsSpillThresholdBytes).Build()
}

// periodNumberExpr returns how ClickHouse numbers the day, week or month that a column's time is in by tz's calendar. The
// next one has the next number. tz goes into the SQL as it is, as in bucketExpr.
func periodNumberExpr(g insightsv1.Granularity, tz string) (func(column string) string, error) {
	if utcBucketing(tz) {
		tz = "UTC"
	}
	var number string
	switch g {
	case insightsv1.Granularity_GRANULARITY_DAY:
		number = "toInt64(toRelativeDayNum(toTimeZone(%s, '%s')))"
	case insightsv1.Granularity_GRANULARITY_WEEK:
		number = "toInt64(intDiv(toRelativeDayNum(toTimeZone(%s, '%s')) + 3, 7))"
	case insightsv1.Granularity_GRANULARITY_MONTH:
		number = "toInt64(toRelativeMonthNum(toTimeZone(%s, '%s')))"
	case insightsv1.Granularity_GRANULARITY_UNSPECIFIED, insightsv1.Granularity_GRANULARITY_MINUTE, insightsv1.Granularity_GRANULARITY_HOUR:
		return nil, fmt.Errorf("by %s, there are no days, weeks or months", g)
	}
	return func(column string) string { return fmt.Sprintf(number, column, tz) }, nil
}

// periodNumber is periodNumberExpr for the period that starts at start: days since 1970, whose first was a Thursday, weeks
// that begin on Monday, or months.
func periodNumber(g insightsv1.Granularity, start time.Time) int64 {
	y, m, d := start.Date()
	if g == insightsv1.Granularity_GRANULARITY_MONTH {
		return int64(y)*12 + int64(m)
	}
	day := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / (24 * 60 * 60)
	if g == insightsv1.Granularity_GRANULARITY_WEEK {
		return (day + 3) / 7
	}
	return day
}
