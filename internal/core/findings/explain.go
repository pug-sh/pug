package findings

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/releases"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

// ErrTooEarly means that under a minute of the window has passed, or that it hasn't begun, so
// there is nothing to compare yet.
var ErrTooEarly = errors.New("findings: under a minute of the window has passed")

const (
	// defaultBaselineWindows is how many earlier windows a request that doesn't say compares with.
	defaultBaselineWindows = 4
	// shownValues is how many values a property lists in Explain, and maxControls how many a lead does.
	shownValues = 5
	maxControls = 3
	// minControlShare is the least part of the baseline a control has to be.
	minControlShare = 0.05
	// lateData is how long after a window events for it keep arriving, from phones that were offline.
	lateData = 3 * time.Hour
	// firstDayLookback is how far before the oldest window an event's first day is looked for.
	firstDayLookback = 28
)

// versions are properties that a browser's or a phone's own update changes, so one of them is often
// what moved furthest from the whole, and says little about why. They are listed after the rest,
// and never lead.
var versions = []string{"$browserVersion", "$osVersion", "$screenSize"}

// counter counts events, or the people who did them, as their charts do. It is *insights.Executor,
// but in tests.
type counter interface {
	CountWindows(ctx context.Context, projectID string, req *insightsv1.QueryRequest, series *insights.SeriesValue, windows []insights.TimeWindow, now time.Time) ([]int64, error)
	CountDimensions(ctx context.Context, projectID string, req *insightsv1.QueryRequest, series *insights.SeriesValue, selected insights.TimeWindow, baseline, apart []insights.TimeWindow, moved, largest int, whole insights.ValueCount, now time.Time) (insights.ValueCount, []insights.DimensionCounts, error)
	Total(ctx context.Context, projectID string, req *insightsv1.QueryRequest, window insights.TimeWindow, now time.Time) (value float64, ok bool, err error)
	DailyCounts(ctx context.Context, projectID, kind string, span insights.TimeWindow) ([]insights.DayCount, error)
	UsualOfWindow(ctx context.Context, projectID string, req *insightsv1.QueryRequest, series *insights.SeriesValue, window insights.TimeWindow, now time.Time) (low, high float64, ok bool, err error)
	NewestEvent(ctx context.Context, projectID string, now time.Time) (time.Time, bool, error)
}

// Service computes findings.
type Service struct {
	counts   counter
	notes    noteReader
	releases releaseReader
}

// NewService returns a Service that counts through x, whose rollups serve a finding as they do
// its chart, and reads the notes near a window from notes. The new versions near it come from
// reader, which is nil on a server that names none.
func NewService(x *insights.Executor, notes *annotations.Service, reader *releases.Service) *Service {
	if x == nil {
		panic("findings: executor is nil")
	}
	if notes == nil {
		panic("findings: notes service is nil")
	}
	s := &Service{counts: x, notes: notes}
	if reader != nil { // a nil *releases.Service in the interface wouldn't be nil
		s.releases = reader
	}
	return s
}

// Explain compares one window of a chart with the weeks before it: the window req names, or the one
// after the note it names. timezone is the project's, empty for UTC. It fails with ErrTooEarly, with
// insights.ErrTooManyRows, or with an insights.InvalidQueryError for a filter the chart would refuse
// too; and for a note, with annotations.ErrNotFound, or with a *NoteError when there is nothing to
// compare. The finding names the new versions that went out near the window too.
func (s *Service) Explain(ctx context.Context, projectID, timezone string, req *findingsv1.ExplainRequest, now time.Time) (*findingsv1.Finding, error) {
	finding, err := s.count(ctx, projectID, timezone, req, now, shownValues, true)
	if err != nil {
		return nil, err
	}
	r := finding.GetTimeRange()
	near, err := s.releasesNear(ctx, projectID, insights.TimeWindow{From: r.GetFrom().AsTime(), To: r.GetTo().AsTime()})
	if err != nil {
		return nil, fmt.Errorf("explain: %w", err)
	}
	finding.SetReleases(near)
	return finding, nil
}

// Count is Explain without the new versions and without the range that the chart draws, for a caller
// that says how many values each property lists. What is usual goes by the weeks that count, always.
// With 0 values it leaves out the read of which ones moved, the one that takes longest, so the
// finding has no dimensions and no lead.
func (s *Service) Count(ctx context.Context, projectID, timezone string, req *findingsv1.ExplainRequest, now time.Time, values int) (*findingsv1.Finding, error) {
	return s.count(ctx, projectID, timezone, req, now, values, false)
}

// count is Count, or Explain without the new versions when what is usual goes byChart.
func (s *Service) count(ctx context.Context, projectID, timezone string, req *findingsv1.ExplainRequest, now time.Time, values int, byChart bool) (*findingsv1.Finding, error) {
	loc, err := location(ctx, projectID, timezone)
	if err != nil {
		return nil, fmt.Errorf("explain: %w", err)
	}
	now = now.Truncate(time.Millisecond) // as fine as an event's time, so the window reads the same again
	n := int(req.GetBaselineWindowCount())
	if n == 0 {
		n = defaultBaselineWindows
	}
	var window insights.TimeWindow
	var weeks []week
	var noteSpec *insightsv1.InsightQuerySpec
	if req.HasAnnotationId() {
		note, err := s.notes.Get(ctx, projectID, req.GetAnnotationId())
		if err != nil {
			return nil, fmt.Errorf("explain: %w", err)
		}
		if window, weeks, err = aroundNote(note, n, now, loc); err != nil {
			return nil, err
		}
		if req, noteSpec, err = s.chartFor(ctx, projectID, req, note, insights.TimeWindow{From: weeks[n-1].window.From, To: window.To}); err != nil {
			return nil, fmt.Errorf("explain: %w", err)
		}
	} else {
		window = insights.TimeWindow{From: req.GetTimeRange().GetFrom().AsTime(), To: req.GetTimeRange().GetTo().AsTime()}
		if window.To.After(now) {
			window.To = now
		}
		if window.To.Sub(window.From) < time.Minute {
			return nil, ErrTooEarly
		}
		weeks = baselineWeeks(window, n, loc)
	}

	chart := insightsv1.QueryRequest_builder{Spec: req.GetSpec(), Granularity: req.GetGranularity().Enum(), Timezone: &timezone}.Build()
	var series *insights.SeriesValue
	if req.HasSeries() {
		series = &insights.SeriesValue{Property: req.GetSeries().GetProperty(), Value: req.GetSeries().GetValue()}
	}
	windows := []insights.TimeWindow{window}
	for _, w := range weeks {
		windows = append(windows, w.window)
	}
	var counts []int64
	var since time.Time
	var notes []*annotationsv1.Annotation
	var newest time.Time
	var anyEvent bool
	var low, high float64
	var drawn bool // whether the chart's usual range is read, and it has one there
	eg, egCtx := errgroup.WithContext(ctx)
	eg.Go(func() (err error) {
		counts, err = s.counts.CountWindows(egCtx, projectID, chart, series, windows, now)
		return err
	})
	if byChart {
		eg.Go(func() (err error) {
			low, high, drawn, err = s.counts.UsualOfWindow(egCtx, projectID, chart, series, window, now)
			return err
		})
	}
	eg.Go(func() (err error) {
		since, notes, err = s.history(egCtx, projectID, req.GetSpec().GetEvents()[0].GetEvent().GetKind(), window, weeks)
		return err
	})
	eg.Go(func() (err error) {
		newest, anyEvent, err = s.counts.NewestEvent(egCtx, projectID, now)
		return err
	})
	if err := eg.Wait(); err != nil {
		return nil, fmt.Errorf("explain: %w", err)
	}

	leaveOut(weeks, counts[1:], since, notes)
	var kept, apart []insights.TimeWindow
	var keptCounts []int64
	var keptTotal int64
	for i, w := range weeks {
		if w.exclusion != findingsv1.Exclusion_EXCLUSION_UNSPECIFIED {
			apart = append(apart, w.window)
			continue
		}
		kept = append(kept, w.window)
		keptCounts = append(keptCounts, counts[i+1])
		keptTotal += counts[i+1]
	}
	// How the chart moved, so that the read can pick the values that moved least like it.
	charted := insights.ValueCount{Count: counts[0], Baseline: keptTotal}
	total, dims := charted, []insights.DimensionCounts(nil)
	if values > 0 {
		total, dims, err = s.counts.CountDimensions(ctx, projectID, chart, series, window, kept, apart, values, maxControls+1, charted, now)
		if err != nil {
			return nil, fmt.Errorf("explain: %w", err)
		}
	}
	if series != nil {
		// Its bar can hold events stored twice, which the rows below count once, and while the
		// window fills the rows can hold events that came since. Neither may exceed the total.
		total.Count, total.Baseline = max(total.Count, counts[0]), max(total.Baseline, keptTotal)
		dims = slices.DeleteFunc(dims, func(d insights.DimensionCounts) bool { return d.Property == series.Property })
	}

	people := req.GetSpec().GetEvents()[0].GetAggregation() == insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	all := whole{total, len(kept), charted, people}
	observed := all.observe(dims)
	if len(kept) > 0 {
		usual := usualBeside(keptCounts)
		if drawn {
			usual = usualCounts{int64(low), int64(high)}
		}
		observed.SetUsualLow(usual.low)
		observed.SetUsualHigh(usual.high)
		fell := observed.GetChange() < 0 && !req.HasSeries() && countsVisitors(req.GetSpec()) && fallNoted(notes, window)
		observed.SetUsual(usual.hold(all.total.Count) && !fell)
	}
	near, listed := nearby(notes, window)
	finding := findingsv1.Finding_builder{
		Spec:        req.GetSpec(),
		NoteSpec:    noteSpec,
		Series:      req.GetSeries(),
		Granularity: req.GetGranularity().Enum(),
		TimeZone:    proto.String(loc.String()),
		TimeRange:   timeRange(window),
		Filling:     proto.Bool(now.Sub(window.To) < lateData),
		ComputeTime: timestamppb.New(now),
		Observed:    observed,
		Nearby:      listed,
		Hypotheses:  hypotheses(observed, near, versionsOut(notes), req.GetSpec().GetEvents()[0].GetEvent().GetKind()),
	}
	for i, w := range weeks {
		b := findingsv1.BaselineWindow_builder{TimeRange: timeRange(w.window)}
		b.EventCount, b.UserCount = all.fields(counts[i+1])
		if w.exclusion != findingsv1.Exclusion_EXCLUSION_UNSPECIFIED {
			b.Exclusion = w.exclusion.Enum()
		}
		if w.annotationID != "" {
			b.AnnotationId = proto.String(w.annotationID)
		}
		finding.BaselineWindows = append(finding.BaselineWindows, b.Build())
	}
	if anyEvent {
		finding.NewestEventTime = timestamppb.New(newest)
	}
	return finding.Build(), nil
}

// countsVisitors reports whether a chart, all its series together, counts all of the project's visitors, as pug's notes that they
// fell do.
func countsVisitors(spec *insightsv1.InsightQuerySpec) bool {
	if spec.HasSession() || len(spec.GetFilterGroups()) > 0 {
		return false
	}
	e := spec.GetEvents()[0]
	kind := e.GetEvent().GetKind()
	return (kind == "page_view" || kind == "screen_view") && len(e.GetEvent().GetFilters()) == 0 &&
		e.GetAggregation() == insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
}

// location returns the time zone of a project, UTC when timezone is empty.
func location(ctx context.Context, projectID, timezone string) (*time.Location, error) {
	loc, err := tzx.Load(timezone)
	if err != nil {
		slog.ErrorContext(ctx, "a project's time zone failed to load", slogx.Error(err), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
	}
	return loc, err
}

func timeRange(w insights.TimeWindow) *commonv1.TimeRange {
	return commonv1.TimeRange_builder{From: timestamppb.New(w.From), To: timestamppb.New(w.To)}.Build()
}

// whole is everything a finding counts, which each property splits by its values: total.Count in
// the window and total.Baseline over all the baseline windows, of which there are windows.
// charted is the same two as the chart counts them, which the read picked its values by: events
// that came in between the reads are in total alone. With people it counts who did the event, and
// one person can have several values, so the parts overlap.
type whole struct {
	total   insights.ValueCount
	windows int
	charted insights.ValueCount
	people  bool
}

// fields returns n as a message's event_count and user_count, of which a finding fills one.
func (w whole) fields(n int64) (events, users *int64) {
	if w.people {
		return nil, &n
	}
	return &n, nil
}

func (w whole) baseline(n int64) float64 { return float64(n) / float64(max(w.windows, 1)) }

func (w whole) change(v insights.ValueCount) float64 {
	return float64(v.Count) - w.baseline(v.Baseline)
}

// excess is how many events, or people, v is off what the chart's change predicts for a value of
// its size: what it would have if it had moved as the chart's count did. It is 0 without a baseline
// to tell its size. CountDimensions picks the values furthest off by the same arithmetic, to the
// bit; the conversion rounds the product before the difference, which Go may otherwise fuse into
// one rounding.
func (w whole) excess(v insights.ValueCount) float64 {
	if w.charted.Baseline == 0 {
		return 0
	}
	factor := float64(w.charted.Count) / float64(w.charted.Baseline)
	return float64(v.Count) - float64(float64(v.Baseline)*factor)
}

func (w whole) valueChange(v insights.ValueCount) *findingsv1.ValueChange {
	out := findingsv1.ValueChange_builder{
		Value:    &v.Value,
		Baseline: proto.Float64(w.baseline(v.Baseline)),
		Change:   proto.Float64(w.change(v)),
	}
	out.EventCount, out.UserCount = w.fields(v.Count)
	if all := w.change(w.total); all != 0 && !w.people {
		out.ChangeShare = proto.Float64(w.change(v) / all)
	}
	return out.Build()
}

// observe says all that the counts show but what is usual.
func (w whole) observe(dims []insights.DimensionCounts) *findingsv1.Observed {
	out := findingsv1.Observed_builder{
		Baseline: proto.Float64(w.baseline(w.total.Baseline)),
		Change:   proto.Float64(w.change(w.total)),
	}
	out.EventCount, out.UserCount = w.fields(w.total.Count)
	if w.total.Baseline > 0 {
		out.ChangeRatio = proto.Float64(w.change(w.total) / w.baseline(w.total.Baseline))
	}

	// A property no event has says nothing.
	dims = slices.DeleteFunc(dims, func(d insights.DimensionCounts) bool {
		return len(d.Moved) == 1 && d.Moved[0].Value == ""
	})
	leads := make(map[string]insights.ValueCount, len(dims))
	for _, d := range dims {
		leads[d.Property] = w.lead(d)
	}
	isVersion := func(d insights.DimensionCounts) bool { return slices.Contains(versions, d.Property) }
	slices.SortStableFunc(dims, func(a, b insights.DimensionCounts) int {
		if isVersion(a) != isVersion(b) {
			if isVersion(a) {
				return 1
			}
			return -1
		}
		return cmp.Compare(math.Abs(w.excess(leads[b.Property])), math.Abs(w.excess(leads[a.Property])))
	})
	for _, d := range dims {
		out.Dimensions = append(out.Dimensions, w.dimension(d))
	}
	if len(dims) > 0 && !isVersion(dims[0]) {
		// Under half an event off is rounding.
		if d := dims[0]; math.Abs(w.excess(leads[d.Property])) >= 0.5 {
			out.Lead = w.leadWithControls(d, leads[d.Property])
		}
	}
	return out.Build()
}

// lead returns the value of d that stands out most: the one furthest from what the chart's change
// predicts, or of two as far, the one that moved more. The read ranks the values furthest off in
// this order, so the first of them is the one; the others cost nothing to look at too.
func (w whole) lead(d insights.DimensionCounts) insights.ValueCount {
	return slices.MaxFunc(slices.Concat(d.Moved, d.Largest, d.Standout), func(a, b insights.ValueCount) int {
		return cmp.Or(
			cmp.Compare(math.Abs(w.excess(a)), math.Abs(w.excess(b))),
			cmp.Compare(math.Abs(w.change(a)), math.Abs(w.change(b))),
			cmp.Compare(b.Value, a.Value),
		)
	})
}

func (w whole) leadWithControls(d insights.DimensionCounts, lead insights.ValueCount) *findingsv1.Lead {
	out := findingsv1.Lead_builder{Property: &d.Property, Value: w.valueChange(lead)}
	for _, v := range d.Largest {
		if v.Value != lead.Value && len(out.Controls) < maxControls && float64(v.Baseline) >= minControlShare*float64(w.total.Baseline) {
			out.Controls = append(out.Controls, w.valueChange(v))
		}
	}
	return out.Build()
}

func (w whole) dimension(d insights.DimensionCounts) *findingsv1.DimensionChange {
	out := findingsv1.DimensionChange_builder{Property: &d.Property}
	rest := w.total
	for _, v := range d.Moved {
		out.Values = append(out.Values, w.valueChange(v))
		rest.Count -= v.Count
		rest.Baseline -= v.Baseline
	}
	if !w.people && (rest.Count != 0 || rest.Baseline != 0) {
		out.Other = w.valueChange(rest)
		out.Other.ClearValue()
	}
	return out.Build()
}
