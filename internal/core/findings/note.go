package findings

import (
	"context"
	"time"

	"buf.build/go/protovalidate"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

const (
	// daysAfter is how many days after a note its window holds, and minAfter the least time that has
	// to have passed, since a few hours' counts say little.
	daysAfter = 7
	minAfter  = 24 * time.Hour
	// maxRange is the longest range that is compared, as in ExplainRequest: 35 days, and an hour more
	// when the clocks go back inside them.
	maxRange = 35*24*time.Hour + time.Hour
)

// NoteError means that a note has no window to compare with the weeks before it, or none yet.
// Message says so to whoever asked, and what they can do instead.
type NoteError struct{ Message string }

func (e *NoteError) Error() string { return "findings: " + e.Message }

// aroundNote returns the window that shows what changed after a note, and count windows before the
// note to set it against, nearest first. A person's range that is over is its own window. After a
// moment, the end of a traffic source's surge, or the moment pug saw a new version, it is the next 7
// days, local ones in loc, or the whole hours since when fewer have passed. It fails with a
// *NoteError where there is nothing to compare.
func aroundNote(n *annotationsv1.Annotation, count int, now time.Time, loc *time.Location) (insights.TimeWindow, []week, error) {
	start, end, open := noteSpan(n)
	switch n.GetOrigin() {
	case annotationsv1.Origin_ORIGIN_PERSON:
		switch {
		case open || end.After(start) && end.After(now):
			return insights.TimeWindow{}, nil, &NoteError{"This note isn't over yet. Ask again once it is, or send a time_range."}
		case end.Sub(start) > maxRange:
			return insights.TimeWindow{}, nil, &NoteError{"This note lasted over 35 days, too long to compare with the weeks before it. Send a time_range of at most 35 days."}
		case end.Sub(start) >= time.Minute:
			window := insights.TimeWindow{From: start, To: end}
			return window, baselineWeeks(window, count, loc), nil
		default: // a shorter one is a moment
			end = start
		}
	case annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, annotationsv1.Origin_ORIGIN_RELEASE:
	case annotationsv1.Origin_ORIGIN_BURST, annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, annotationsv1.Origin_ORIGIN_MILESTONE,
		annotationsv1.Origin_ORIGIN_PAGE_LAUNCH, annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT,
		annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH:
		// A burst, a gap and a shift say that these counts can't be trusted, and a best day is above
		// the week before it by definition.
		return insights.TimeWindow{}, nil, &NoteError{"The days of a note like this one can't be compared with the weeks before. Send a time_range instead."}
	}

	window := insights.TimeWindow{From: end, To: end.In(loc).AddDate(0, 0, daysAfter)}
	if !window.To.After(now) {
		// A whole week holds each weekday once, whichever it starts on, so the weeks to set it
		// against are the ones right before the note. Those right before the end of a surge would
		// hold some of it.
		return window, baselineWeeks(insights.TimeWindow{From: start, To: start.In(loc).AddDate(0, 0, daysAfter)}, count, loc), nil
	}
	window.To = end.Add(now.Sub(end).Truncate(time.Hour))
	if window.To.Sub(window.From) < minAfter {
		return insights.TimeWindow{}, nil, &NoteError{"Less than a day has passed since this note. Ask again once one has."}
	}
	// Part of a week is set against the same part of earlier ones, so a Tuesday never against a
	// Sunday. After a long surge the week before can still hold some of it: then it is the last
	// week that doesn't.
	last := window
	for back := 7; last.To.In(loc).AddDate(0, 0, -7).After(start); back += 7 {
		last = insights.TimeWindow{From: window.From.In(loc).AddDate(0, 0, -back), To: window.To.In(loc).AddDate(0, 0, -back)}
	}
	return window, baselineWeeks(last, count, loc), nil
}

// chartFor returns req with the chart to explain for note, counted by the day. The chart is req's
// own. When it names none, it is the one the note was written on, all its series together, if
// Explain can count that one. Otherwise it is the project's visitors over span, and uncounted is the
// note's chart, if it has one.
func (s *Service) chartFor(ctx context.Context, projectID string, req *findingsv1.ExplainRequest, note *annotationsv1.Annotation, span insights.TimeWindow) (_ *findingsv1.ExplainRequest, uncounted *insightsv1.InsightQuerySpec, err error) {
	req = proto.CloneOf(req)
	req.SetGranularity(insightsv1.Granularity_GRANULARITY_DAY)
	if req.HasSpec() {
		return req, nil, nil
	}
	if note.HasChartQuery() {
		req.SetSpec(allSeries(note.GetChartQuery()))
		// The request's own rules say which charts Explain counts.
		if protovalidate.Validate(req) == nil {
			return req, nil, nil
		}
	}
	visitors, err := s.Visitors(ctx, projectID, span)
	if err != nil {
		return nil, nil, err
	}
	req.SetSpec(visitors)
	return req, note.GetChartQuery(), nil
}

// allSeries returns chart without its breakdowns: all its series together.
func allSeries(chart *insightsv1.InsightQuerySpec) *insightsv1.InsightQuerySpec {
	chart = proto.CloneOf(chart)
	chart.SetBreakdowns(nil)
	chart.ClearBreakdownLimit() // only a chart with breakdowns may have one
	chart.ClearNestBreakdowns()
	chart.ClearIncludeUsualRange() // Explain says itself what is usual
	return chart
}

// Visitors returns the chart of a project's visitors, counted as the Overview does: the people who
// saw a page, or a screen in an app that has more of those over span, cookieless ones included.
func (s *Service) Visitors(ctx context.Context, projectID string, span insights.TimeWindow) (*insightsv1.InsightQuerySpec, error) {
	var pages, screens int64
	eg, egCtx := errgroup.WithContext(ctx)
	count := func(kind string, n *int64) func() error {
		return func() error {
			days, err := s.counts.DailyCounts(egCtx, projectID, kind, span)
			for _, d := range days {
				*n += d.Count
			}
			return err
		}
	}
	eg.Go(count("page_view", &pages))
	eg.Go(count("screen_view", &screens))
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	kind := "page_view"
	if screens > pages {
		kind = "screen_view"
	}
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event:       commonv1.EventFilter_builder{Kind: &kind}.Build(),
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
		}.Build()},
		IncludeCookieless: proto.Bool(true),
	}.Build(), nil
}
