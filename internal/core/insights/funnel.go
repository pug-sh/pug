package insights

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// funnel answers a funnel: how many people or tries took each step, with include_step_timing also how long they took,
// with include_points how many of those who started in each bucket finished, and with same_properties how many events
// belong to no try.
func (e *Executor) funnel(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.FunnelResult, error) {
	invalid := func(err error) error {
		slog.WarnContext(ctx, "failed to build funnel query", slogx.Error(err), slog.String("project_id", projectID))
		return &InvalidQueryError{Message: err.Error(), err: err}
	}
	points := req.GetSpec().GetIncludePoints()
	if len(req.GetSpec().GetSameProperties()) > 0 {
		q, err := BuildFunnelTimingQuery(req, projectID, now)
		if err != nil {
			return nil, invalid(err)
		}
		if !points {
			return e.funnelByTry(ctx, projectID, req, q)
		}
		pointsQ, err := BuildFunnelPointsQuery(req, projectID, now)
		if err != nil {
			return nil, invalid(err)
		}
		return e.funnelByTryWithPoints(ctx, projectID, req, q, pointsQ, now)
	}
	var countsQ FunnelQuery
	var pointsQ FunnelPointsQuery
	var err error
	if points {
		pointsQ, err = BuildFunnelPointsQuery(req, projectID, now)
	} else {
		countsQ, err = BuildFunnelCountsQuery(req, projectID, now)
	}
	if err != nil {
		return nil, invalid(err)
	}
	properties := breakdownProps(req.GetSpec().GetBreakdowns())
	var timingQ FunnelTimingQuery
	timed, split := req.GetSpec().GetIncludeStepTiming(), len(properties) > 0
	if timed {
		if timingQ, err = BuildFunnelTimingQuery(req, projectID, now); err != nil {
			return nil, invalid(err)
		}
	}

	var counts, times []FunnelRow
	var parts []funnelPart
	eg, egCtx := e.group(ctx)
	eg.Go(func() (err error) {
		one, end := e.asOneQuery()
		defer end()
		one, endTurn := one.inOneTurn()
		defer endTurn()
		if points {
			counts, parts, err = one.queryFunnelPoints(egCtx, projectID, req, pointsQ, now)
		} else {
			counts, err = one.QueryFunnel(egCtx, projectID, countsQ)
		}
		if err != nil || !timed || !split {
			return err
		}
		// Only the counts say which values of the breakdowns the chart shows.
		shown := map[string]bool{}
		for _, row := range counts {
			if !row.Before {
				shown[breakdownKey(row.Breakdowns)] = true
			}
		}
		// The rest has no times, and a value called "$others" is part of it.
		delete(shown, breakdownKey(slices.Repeat([]string{othersBucket}, len(properties))))
		times, err = one.QueryFunnelTiming(egCtx, projectID, timingQ, shown)
		return err
	})
	if timed && !split {
		eg.Go(func() (err error) {
			if egCtx.Err() != nil {
				return egCtx.Err() // one at a time, the counts can have failed already
			}
			// The counts can still be waiting for their turn while this computes.
			one, end := e.asOneQuery()
			defer end()
			times, err = one.QueryFunnelTiming(egCtx, projectID, timingQ, nil)
			return err
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, queryFailed(err)
	}

	series, err := GroupFunnelSeries(ctx, MergeFunnelCountsAndTiming(counts, times), properties)
	if err != nil {
		return nil, queryFailed(err)
	}
	if points {
		series = addPoints(series, parts, req.GetSpec())
	}
	return funnelResult(req, insightsv1.FunnelResult_builder{Series: series}), nil
}

// funnelResult builds the answer to req, which says which step its series have their values from.
func funnelResult(req *insightsv1.QueryRequest, result insightsv1.FunnelResult_builder) *insightsv1.FunnelResult {
	if spec := req.GetSpec(); spec.HasBreakdownStep() {
		result.BreakdownStep = proto.Int32(spec.GetBreakdownStep())
	}
	return result.Build()
}

// FunnelUserEvents holds per-user event data from the array-based funnel query.
// Times and StepMatches are parallel arrays in the order of the events.
// StepMatches[i] is the step index (0-based) that the event at Times[i] matches. An event
// that matches several steps is there once for each, the last step first.
// Breakdowns holds the per-dimension breakdown values for this user (empty when no breakdown).
type FunnelUserEvents struct {
	UserKey     string
	Times       []time.Time
	StepMatches []int64
	Breakdowns  []string
}

// funnelTiming does greedy sequential step matching per user and aggregates per-step
// counts plus conversion-time statistics (average, median, p95, and an 8-bucket distribution),
// grouped by breakdown combination. It takes one user after another and keeps only the times
// between their steps, since everybody's events together can be more than a server's memory.
//
// For each user, it walks events in time order and greedily matches: the first event
// with step_match == current_step advances the funnel. The conversion window (in seconds)
// is enforced from step 0's timestamp: if a later step exceeds the window, the user's
// funnel is truncated there. A windowSec of 0 means no window constraint; negative
// values are rejected as invalid.
//
// Someone who starts several times is timed by the first try that gets as far as any of
// theirs, since the counts have them at the furthest step (firstBestTry).
//
// Users with no breakdowns (empty Breakdowns slice) are all grouped together,
// producing a single series.
type funnelTiming struct {
	kinds         []string
	window        time.Duration
	numBreakdowns int

	orderedKeys     []string
	breakdownsByKey map[string][]string
	accsByKey       map[string][]stepAcc
}

type stepAcc struct {
	count int64
	total float64         // nanoseconds: an int64 time.Duration sum wraps past ~292 years across converters
	times []time.Duration // per-user delta-from-previous-step durations; appended only when s>0 and the user converted to step s.
}

func newFunnelTiming(kinds []string, windowSec int64, numBreakdowns int) (*funnelTiming, error) {
	if len(kinds) == 0 {
		return nil, errors.New("kinds must not be empty")
	}
	if windowSec < 0 {
		return nil, fmt.Errorf("windowSec must be >= 0, got %d", windowSec)
	}
	return &funnelTiming{
		kinds:           kinds,
		window:          time.Duration(windowSec) * time.Second,
		numBreakdowns:   numBreakdowns,
		breakdownsByKey: map[string][]string{},
		accsByKey:       map[string][]stepAcc{},
	}, nil
}

// add takes in a user's step times, and keeps nothing else of u but its breakdown values.
func (f *funnelTiming) add(u FunnelUserEvents) error {
	if len(u.Breakdowns) != f.numBreakdowns {
		return fmt.Errorf("user %s: has %d breakdowns but expected %d",
			u.UserKey, len(u.Breakdowns), f.numBreakdowns)
	}
	if len(u.Times) != len(u.StepMatches) {
		return fmt.Errorf("user %s: mismatched array lengths (times=%d, step_matches=%d)",
			u.UserKey, len(u.Times), len(u.StepMatches))
	}

	numSteps := len(f.kinds)
	stepTimes := make([]time.Time, numSteps)
	matched := 0
	var notBefore time.Time
	if f.window > 0 {
		notBefore = firstBestTry(u, numSteps, f.window)
	}

	for j := range u.Times {
		if matched >= numSteps {
			break
		}
		t := u.Times[j]
		if u.StepMatches[j] != int64(matched) || t.Before(notBefore) {
			continue
		}

		// Enforce conversion window from step 0.
		if matched > 0 && f.window > 0 {
			if t.Sub(stepTimes[0]) > f.window {
				break
			}
		}

		stepTimes[matched] = t
		matched++
	}

	accs := f.accs(u.Breakdowns)
	for s := range matched {
		accs[s].count++
		if s > 0 {
			delta := stepTimes[s].Sub(stepTimes[s-1])
			if delta < 0 {
				// Defense against upstream regressions that drop the SQL-side arraySort.
				// time.Time.Sub on a sorted-ascending slice cannot produce negative deltas.
				return fmt.Errorf("user %s: negative delta at step %d (events not sorted)", u.UserKey, s)
			}
			accs[s].total += float64(delta)
			accs[s].times = append(accs[s].times, delta)
		}
	}
	return nil
}

// accs returns the steps' totals over the users with these breakdown values.
func (f *funnelTiming) accs(breakdowns []string) []stepAcc {
	key := breakdownKey(breakdowns)
	if _, ok := f.accsByKey[key]; !ok {
		f.orderedKeys = append(f.orderedKeys, key)
		// Defensive clone: the breakdowns are held in the result rows, so a later caller
		// mutating them would otherwise corrupt the map values.
		f.breakdownsByKey[key] = slices.Clone(breakdowns)
		f.accsByKey[key] = make([]stepAcc, len(f.kinds))
	}
	return f.accsByKey[key]
}

// rows returns a row per step for each breakdown combination.
func (f *funnelTiming) rows() []FunnelRow {
	// Seed zero-count rows if no users produced any keys. This ensures that the timing path
	// returns one row per step (like windowFunnel's countIf=0 rows).
	if len(f.orderedKeys) == 0 {
		f.accs(make([]string, f.numBreakdowns))
	}

	var rows []FunnelRow
	for _, key := range f.orderedKeys {
		accs := f.accsByKey[key]
		bds := f.breakdownsByKey[key]
		for i := range f.kinds {
			row := FunnelRow{
				StepIndex:  int64(i),
				EventKind:  f.kinds[i],
				Breakdowns: bds,
				Value:      float64(accs[i].count),
			}
			if i > 0 {
				timing := newStepTiming()
				if accs[i].count > 0 {
					timing.Avg = time.Duration(accs[i].total / float64(accs[i].count))
				}
				if len(accs[i].times) > 0 {
					slices.Sort(accs[i].times)
					// Bool returns are safe to discard here: medianSorted only returns false on
					// empty input (gated by len > 0 above), and percentileSorted only returns
					// false on empty/NaN/out-of-range p (literal 0.95 is in (0, 1]).
					timing.Median, _ = medianSorted(accs[i].times)
					timing.P95, _ = percentileSorted(accs[i].times, 0.95)
					timing.Distribution = distributionCountsSorted(accs[i].times)
					timing.SampleSeconds = funnelSampleSeconds(accs[i].times)
				}
				row.Timing = timing
			}
			rows = append(rows, row)
		}
	}
	return rows
}

// firstBestTry returns the earliest time at which a try can start and still get as far within the window as any of the
// person's tries does. That is a window before one of them first took the furthest step: an earlier start was over by
// then, and the first one since has seen every event that the later ones have.
func firstBestTry(u FunnelUserEvents, numSteps int, window time.Duration) time.Time {
	starts := make([]time.Time, numSteps) // by step, when the latest try that took it had started
	furthest := int64(-1)
	var reached time.Time
	for i, t := range u.Times {
		step := u.StepMatches[i]
		switch {
		case step < 0 || step >= int64(numSteps):
			continue
		case step == 0:
			starts[0] = t
		case starts[step-1].IsZero() || t.Sub(starts[step-1]) > window:
			continue
		default:
			starts[step] = starts[step-1]
		}
		if step > furthest {
			furthest, reached = step, t
		}
	}
	return reached.Add(-window)
}

// MergeFunnelCountsAndTiming combines step counts from a windowFunnel query with
// timing statistics from QueryFunnelTiming. Counts (Value) come from countRows
// (accurate, from all users). Timing comes from timingRows (computed from the
// users who actually progressed).
//
// Matching is by (step_index, breakdown_key). Count rows without timing keep nil Timing, and
// so do those before breakdown_step, who aren't among the timed.
// Timing rows without a corresponding count row are dropped (shouldn't happen in practice).
func MergeFunnelCountsAndTiming(countRows, timingRows []FunnelRow) []FunnelRow {
	type key struct {
		stepIndex int64
		breakdown string
	}
	timingByKey := make(map[key]*StepTiming, len(timingRows))
	for i := range timingRows {
		r := &timingRows[i]
		if r.Timing != nil {
			timingByKey[key{r.StepIndex, breakdownKey(r.Breakdowns)}] = r.Timing
		}
	}

	merged := make([]FunnelRow, len(countRows))
	for i, cr := range countRows {
		merged[i] = cr
		if t, ok := timingByKey[key{cr.StepIndex, breakdownKey(cr.Breakdowns)}]; ok && !cr.Before {
			merged[i].Timing = t
		}
	}
	return merged
}

// EffectiveWindowSec returns the conversion window in seconds for funnel queries.
// If the request specifies a positive Duration, or has one chosen for its points
// (conversionLimit), it is used directly.
// Otherwise (absent, zero, or negative), defaults to the full time range duration.
// Returns an error if no usable conversion_window is set and the time range is empty or inverted:
// this surfaces what would otherwise silently degrade to "no window constraint".
func EffectiveWindowSec(req *insightsv1.QueryRequest) (int64, error) {
	if d := conversionLimit(req); d > 0 {
		s := int64(d.Seconds())
		if s <= 0 {
			// Defense in depth for non-RPC callers: protovalidate's gte: 1s + whole_seconds CEL
			// catch this on the wire, but workers/scripts/tests bypass the interceptor.
			return 0, fmt.Errorf("conversion_window must be at least 1s, got %v", d)
		}
		return s, nil
	}
	tr := req.GetTimeRange()
	dur := tr.GetTo().AsTime().Sub(tr.GetFrom().AsTime())
	if dur <= 0 {
		return 0, fmt.Errorf("time_range is empty or inverted: from=%v to=%v",
			tr.GetFrom().AsTime(), tr.GetTo().AsTime())
	}
	return int64(dur.Seconds()), nil
}
