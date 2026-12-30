package insights

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

// InvalidQueryError indicates client-side query parameters failed to build.
// Message carries the client-facing text; err preserves the underlying builder
// error so callers can traverse the chain with errors.Is / errors.As.
type InvalidQueryError struct {
	Message string
	err     error
}

func (e *InvalidQueryError) Error() string { return e.Message }
func (e *InvalidQueryError) Unwrap() error { return e.err }

// ExecuteQuery runs an insights query for the given project. now is the request's
// reference time, used to decide rollup window eligibility (see rollupWindowAligned);
// callers pass the same now used to resolve any preset window so a live "to == now"
// is treated as aligned.
func ExecuteQuery(
	ctx context.Context,
	executor *Executor,
	projectID string,
	req *insightsv1.QueryRequest,
	now time.Time,
) (*insightsv1.QueryResponse, error) {
	if executor == nil {
		panic("insights: executor is nil")
	}

	// Validate the bucketing timezone once up front: a friendly client error here
	// (rather than a builder failure deep in the dispatch) and a guarantee that the
	// value reaching bucketExpr / toTimeZone is injection-safe.
	if err := tzx.Validate(req.GetTimezone()); err != nil {
		return nil, &InvalidQueryError{Message: err.Error(), err: err}
	}

	req = executor.rollup.queryWindow(req)

	resp := &insightsv1.QueryResponse{}

	switch req.GetSpec().GetInsightType() {
	case insightsv1.InsightType_INSIGHT_TYPE_TRENDS:
		if req.GetSpec().GetNestBreakdowns() {
			result, err := executor.nestedTotals(ctx, projectID, req)
			if err != nil {
				return nil, err
			}
			resp.SetTrends(result)
			break
		}
		q, usedRollup, err := trendsQueryForExecution(req, projectID, now, executor.rollup)
		if err != nil {
			return nil, buildQueryError(ctx, projectID, "trends", usedRollup, err)
		}
		rows, err := executor.QueryTrends(ctx, projectID, q)
		if err != nil {
			return nil, queryFailed(err)
		}
		if usedRollup {
			// fillMultiEventTrendZeros self-guards on len(kinds) <= 1, so single-
			// event rollup queries pass through unchanged.
			events := req.GetSpec().GetEvents()
			kinds := make([]string, len(events))
			for i, ev := range events {
				kinds[i] = ev.GetEvent().GetKind()
			}
			rows = fillMultiEventTrendZeros(rows, kinds)
		}
		series, err := GroupSeries(ctx, rows, q.Properties(), q.BreakdownLimit(), q.Events(), q.RankZeros())
		if err != nil {
			return nil, queryFailed(err)
		}
		resp.SetTrends(insightsv1.TrendsResult_builder{Series: series}.Build())

	case insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION:
		q, usedRollup, err := segmentationQueryForExecution(req, projectID, now, executor.rollup)
		if err != nil {
			return nil, buildQueryError(ctx, projectID, "segmentation", usedRollup, err)
		}
		value, err := executor.QueryScalar(ctx, projectID, q)
		if err != nil {
			return nil, queryFailed(err)
		}
		resp.SetSegmentation(insightsv1.SegmentationResult_builder{Total: proto.Float64(value)}.Build())

	case insightsv1.InsightType_INSIGHT_TYPE_FUNNEL:
		var funnelRows []FunnelRow
		var funnelProperties []string
		var funnelBreakdownLimit int
		if req.GetSpec().GetIncludeStepTiming() {
			// Run windowFunnel counts and per-user timing in parallel:
			// counts are fast (single-pass windowFunnel), timing is heavier
			// (pre-filtered groupArray). Merging takes counts from windowFunnel
			// and timing stats from ComputeFunnelTiming.
			countsQ, err := BuildFunnelCountsQuery(req, projectID)
			if err != nil {
				slog.WarnContext(ctx, "failed to build funnel counts query", slogx.Error(err),
					slog.String("project_id", projectID))
				return nil, &InvalidQueryError{Message: err.Error(), err: err}
			}
			timingQ, err := BuildFunnelTimingQuery(req, projectID)
			if err != nil {
				slog.WarnContext(ctx, "failed to build funnel timing query", slogx.Error(err),
					slog.String("project_id", projectID))
				return nil, &InvalidQueryError{Message: err.Error(), err: err}
			}

			var countRows []FunnelRow
			var timingRows []FunnelRow
			eg, egCtx := executor.group(ctx)

			eg.Go(func() error {
				rows, err := executor.QueryFunnel(egCtx, projectID, countsQ)
				if err != nil {
					return err
				}
				countRows = rows
				return nil
			})

			eg.Go(func() error {
				if egCtx.Err() != nil {
					return egCtx.Err() // one at a time, the counts can have failed already
				}
				// The counts can still be waiting for their turn while this computes.
				timed, end := executor.asOneQuery()
				defer end()
				users, err := timed.QueryFunnelUserEvents(egCtx, projectID, timingQ)
				if err != nil {
					return err
				}
				rows, err := ComputeFunnelTiming(egCtx, projectID, users, timingQ.Kinds(), timingQ.WindowSec(), timingQ.NumBreakdowns())
				if err != nil {
					return err
				}
				timingRows = rows
				return nil
			})

			if err := eg.Wait(); err != nil {
				return nil, queryFailed(err)
			}

			funnelRows = MergeFunnelCountsAndTiming(countRows, timingRows)
			funnelProperties = countsQ.Properties()
			funnelBreakdownLimit = countsQ.BreakdownLimit()
		} else {
			q, err := BuildFunnelCountsQuery(req, projectID)
			if err != nil {
				slog.WarnContext(ctx, "failed to build funnel query", slogx.Error(err),
					slog.String("project_id", projectID))
				return nil, &InvalidQueryError{Message: err.Error(), err: err}
			}
			funnelRows, err = executor.QueryFunnel(ctx, projectID, q)
			if err != nil {
				return nil, queryFailed(err)
			}
			funnelProperties = q.Properties()
			funnelBreakdownLimit = q.BreakdownLimit()
		}
		funnelSeries, err := GroupFunnelSeries(ctx, funnelRows, funnelProperties, funnelBreakdownLimit)
		if err != nil {
			return nil, queryFailed(err)
		}
		resp.SetFunnel(insightsv1.FunnelResult_builder{Series: funnelSeries}.Build())

	case insightsv1.InsightType_INSIGHT_TYPE_RETENTION:
		if retentionInValues(req.GetSpec()) {
			result, err := executor.retentionTotals(ctx, projectID, req, now)
			if err != nil {
				return nil, err
			}
			resp.SetRetention(result)
			break
		}
		if retentionFirstEver(req.GetSpec()) {
			result, err := executor.retentionFirstEverPoints(ctx, projectID, req)
			if err != nil {
				return nil, err
			}
			resp.SetRetention(result)
			break
		}
		q, err := BuildRetentionQuery(req, projectID)
		if err != nil {
			slog.WarnContext(ctx, "failed to build retention query", slogx.Error(err),
				slog.String("project_id", projectID))
			return nil, &InvalidQueryError{Message: err.Error(), err: err}
		}
		rows, err := executor.QueryRetention(ctx, projectID, q)
		if err != nil {
			return nil, queryFailed(err)
		}
		retentionSeries, err := GroupRetentionSeries(ctx, rows, q.Properties(), q.BreakdownLimit())
		if err != nil {
			return nil, queryFailed(err)
		}
		resp.SetRetention(insightsv1.RetentionResult_builder{Series: retentionSeries}.Build())

	case insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW:
		q, err := BuildUserFlowQuery(req, projectID)
		if err != nil {
			slog.WarnContext(ctx, "failed to build user flow query", slogx.Error(err),
				slog.String("project_id", projectID))
			return nil, &InvalidQueryError{Message: err.Error(), err: err}
		}
		rows, err := executor.QueryUserFlow(ctx, projectID, q)
		if err != nil {
			return nil, queryFailed(err)
		}
		result := GroupUserFlowResult(ctx, rows, q.MaxNodes(), q.MaxLinks())
		resp.SetUserFlow(proto.ValueOrDefault(result))

	case insightsv1.InsightType_INSIGHT_TYPE_TOP_K, insightsv1.InsightType_INSIGHT_TYPE_MAP:
		// A map is a top K over $country, so it shares the whole path (builders,
		// rollup eligibility, result assembly) and answers in top_k rows.
		topKReq, insight := req, "top k"
		isMap := req.GetSpec().GetInsightType() == insightsv1.InsightType_INSIGHT_TYPE_MAP
		if isMap {
			topKReq, insight = topKRequestForMap(req), "map"
		}
		q, usedRollup, err := topKQueryForExecution(topKReq, projectID, now, executor.rollup)
		if err != nil {
			return nil, buildQueryError(ctx, projectID, insight, usedRollup, err)
		}
		// A ranking of users that is ready doesn't go back in line for their names.
		ranking, end := executor.inOneTurn()
		defer end()
		rows, err := ranking.QueryTopK(ctx, projectID, q)
		if err != nil {
			return nil, queryFailed(err)
		}
		result, err := buildTopKResult(ctx, ranking, projectID, q, rows)
		if err != nil {
			return nil, queryFailed(err)
		}
		if isMap {
			result = keepISOCountries(result)
		}
		resp.SetTopK(proto.ValueOrDefault(result))

	case insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS:
		queries, err := BuildSessionStatsQueries(req, projectID)
		if err != nil {
			return nil, buildQueryError(ctx, projectID, "session stats", false, err)
		}
		// One query, or the window's and the comparison's side by side.
		results := make([][]SessionStatsRow, len(queries))
		eg, egCtx := executor.group(ctx)
		for i, q := range queries {
			eg.Go(func() error {
				rows, err := executor.QuerySessionStats(egCtx, projectID, q)
				results[i] = rows
				return err
			})
		}
		if err := eg.Wait(); err != nil {
			return nil, queryFailed(err)
		}
		metrics := req.GetSpec().GetSession().GetMetrics()
		resp.SetSessionStats(sessionStatsResult(metrics, slices.Concat(results...), req.HasComparisonTimeRange()))

	case insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE:
		result, err := executor.usualRange(ctx, projectID, req, now)
		if err != nil {
			return nil, err
		}
		resp.SetUsualRange(result)

	case insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN:
		result, err := executor.howOften(ctx, projectID, req)
		if err != nil {
			return nil, err
		}
		resp.SetHowOften(result)

	case insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR:
		result, err := executor.weekdayHour(ctx, projectID, req, now)
		if err != nil {
			return nil, err
		}
		resp.SetWeekdayHour(result)

	default:
		err := fmt.Errorf("unsupported insight type %s", req.GetSpec().GetInsightType().String())
		slog.ErrorContext(ctx, "unsupported insight type reached ExecuteQuery default",
			slogx.Error(err),
			slog.String("project_id", projectID),
			slog.String("insight_type", req.GetSpec().GetInsightType().String()))
		telemetry.RecordError(ctx, err)
		return nil, errors.New("query failed")
	}

	return resp, nil
}

// buildQueryError classifies a trends/segmentation build failure. usedRollup
// (reported by the execution dispatcher, so eligibility is evaluated once) means
// the failing builder was buildTrendsFromRollup / buildSegmentationFromRollup,
// whose preconditions the dispatcher already guaranteed, so any error is an
// internal bug: logged + recorded at source here and returned as a generic
// failure. Otherwise it is a client BuildTrendsQuery / BuildSegmentationQuery
// validation error, which surfaces as InvalidQueryError (WarnContext, not
// recorded; telemetry.md's client-input exception).
func buildQueryError(ctx context.Context, projectID, insight string, usedRollup bool, err error) error {
	if usedRollup {
		slog.ErrorContext(ctx, "rollup query build failed", slogx.Error(err),
			slog.String("project_id", projectID), slog.String("insight", insight))
		telemetry.RecordError(ctx, err)
		return errors.New("query failed")
	}
	slog.WarnContext(ctx, "failed to build query", slogx.Error(err),
		slog.String("project_id", projectID), slog.String("insight", insight))
	// The label is the caller's, not the builder's: a map is built by the top-K
	// builder but must not report itself as one.
	return &InvalidQueryError{Message: insight + ": " + err.Error(), err: err}
}

// queryFailed is the client-facing translation of an execution failure. The
// detecting layer (Executor / Group*Series / ComputeFunnelTiming) already
// logged + recorded via telemetry.RecordError at source; per telemetry.md this
// downstream layer only translates and must not re-log or re-record.
//
// A context cancellation/deadline is returned unwrapped rather than flattened to
// the generic message: the executor preserves its identity via %w, and callers
// such as dashboards.renderInsightTile rely on errors.Is(err, context.Canceled)
// to propagate it as a request-level failure instead of masking it as a per-tile
// error. A *LimitError keeps its message, which is written for whoever asked.
func queryFailed(err error) error {
	if isContextError(err) {
		return err
	}
	if limit, ok := errors.AsType[*LimitError](err); ok {
		return limit
	}
	return errors.New("query failed")
}
