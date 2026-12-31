package findings

import (
	"context"
	"fmt"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// Compare returns a chart's figure after a note, and over the same span of the weeks before it, as
// Explain picks them. A count is usual, or not, as Explain has it. The comparison is unset when there
// is nothing to compare. timezone is the project's, empty for UTC. It fails with
// annotations.ErrNotFound, with an insights.LimitError, or with an insights.InvalidQueryError for a
// filter the chart would refuse too.
func (s *Service) Compare(ctx context.Context, projectID, timezone string, req *annotationsv1.CompareRequest, now time.Time) (*annotationsv1.CompareResponse, error) {
	loc, err := location(ctx, projectID, timezone)
	if err != nil {
		return nil, fmt.Errorf("compare: %w", err)
	}
	note, err := s.notes.Get(ctx, projectID, req.GetId())
	if err != nil {
		return nil, fmt.Errorf("compare: %w", err)
	}
	now = now.Truncate(time.Millisecond)
	window, weeks, err := aroundNote(note, defaultBaselineWindows, now, loc)
	if err != nil { // a *NoteError, which the dashboard shows as no comparison
		return &annotationsv1.CompareResponse{}, nil
	}

	spec := allSeries(req.GetChartQuery())
	chart := insightsv1.QueryRequest_builder{Spec: spec, Timezone: &timezone}.Build()
	kind := spec.GetSession().GetScope().GetKind()
	if !spec.HasSession() {
		kind = spec.GetEvents()[0].GetEvent().GetKind()
	}
	windows := []insights.TimeWindow{window}
	for _, w := range weeks {
		windows = append(windows, w.window)
	}
	compared := make([]*annotationsv1.ComparedWindow, len(windows))
	var since time.Time
	var notes []*annotationsv1.Annotation
	var low, high float64
	var drawn bool // whether the chart has a usual range after the note
	eg, egCtx := errgroup.WithContext(ctx)
	for i, w := range windows {
		eg.Go(func() error {
			value, ok, err := s.counts.Total(egCtx, projectID, chart, w, now)
			compared[i] = annotationsv1.ComparedWindow_builder{TimeRange: timeRange(w)}.Build()
			if ok {
				compared[i].SetValue(value)
			}
			return err
		})
	}
	eg.Go(func() (err error) {
		since, notes, err = s.history(egCtx, projectID, kind, window, weeks)
		return err
	})
	if isCount(spec) {
		eg.Go(func() (err error) {
			low, high, drawn, err = s.counts.UsualOfWindow(egCtx, projectID, chart, nil, window, now)
			return err
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, fmt.Errorf("compare: %w", err)
	}

	after, earlier := compared[0], compared[1:]
	var counts []int64 // none of a figure that isn't a count
	if isCount(spec) {
		for _, w := range earlier {
			counts = append(counts, int64(w.GetValue()))
		}
	}
	leaveOut(weeks, counts, since, notes)
	var kept []int64 // of the weeks that count and have a figure
	for i, w := range weeks {
		if w.exclusion == findingsv1.Exclusion_EXCLUSION_UNSPECIFIED {
			if earlier[i].HasValue() {
				kept = append(kept, int64(earlier[i].GetValue()))
			}
			continue
		}
		earlier[i].SetExclusion(w.exclusion)
		if w.annotationID != "" {
			earlier[i].SetAnnotationId(w.annotationID)
		}
	}
	// With no week to set it against, a count or a sum of 0 says nothing. An average or a rate of 0 is
	// still the result.
	if len(kept) == 0 && (!after.HasValue() || after.GetValue() == 0 && insights.AddsUp(spec)) {
		return &annotationsv1.CompareResponse{}, nil
	}
	near := slices.DeleteFunc(notesNear(notes, window), func(n *annotationsv1.Annotation) bool { return n.GetId() == note.GetId() })
	comparison := annotationsv1.Comparison_builder{After: after, Earlier: earlier, Annotations: listable(near)}
	if len(kept) > 0 && isCount(spec) {
		count, usual := int64(after.GetValue()), usualBeside(kept)
		if drawn {
			usual = usualCounts{int64(low), int64(high)}
			comparison.UsualLow, comparison.UsualHigh = &low, &high
		}
		var before int64
		for _, n := range kept {
			before += n
		}
		fell := count*int64(len(kept)) < before && countsVisitors(spec) && fallNoted(notes, window)
		comparison.Usual = proto.Bool(usual.hold(count) && !fell)
	}
	return annotationsv1.CompareResponse_builder{Comparison: comparison.Build()}.Build(), nil
}

// isCount reports whether a chart counts events, people or sessions, and not a sum, an average or a
// rate. Only a count can be called usual, or a week of it odd: the noise those rules allow for is a
// count's.
func isCount(spec *insightsv1.InsightQuerySpec) bool {
	if spec.HasSession() {
		return spec.GetSession().GetMetric() == insightsv1.SessionMetric_SESSION_METRIC_SESSIONS
	}
	return slices.Contains([]insightsv1.AggregationType{
		insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED,
		insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL,
		insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS,
	}, spec.GetEvents()[0].GetAggregation())
}
