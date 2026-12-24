package findings_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// rules returns the ids of the rules err's violations broke, sorted.
func rules(t *testing.T, err error) []string {
	t.Helper()
	if err == nil {
		return nil
	}
	var ve *protovalidate.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("not a validation error: %v", err)
	}
	var ids []string
	for _, v := range ve.Violations {
		ids = append(ids, v.Proto.GetRuleId())
	}
	slices.Sort(ids)
	return ids
}

func event(kind string, agg insightsv1.AggregationType) *insightsv1.EventQuery {
	return insightsv1.EventQuery_builder{
		Event:       commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build(),
		Aggregation: agg.Enum(),
	}.Build()
}

func span(from time.Time, d time.Duration) *commonv1.TimeRange {
	return commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(from.Add(d))}.Build()
}

// A finding explains how often one event happened, or how many people did it, on a chart that
// counts either, over a span that leaves room for the weeks before. Everything else is refused
// before it costs a query.
func TestExplainRequestRules(t *testing.T) {
	const noteID = "d56k2v0r1cs7a8m3e9tg"
	day := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	trends := func() insightsv1.InsightQuerySpec_builder {
		return insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events:      []*insightsv1.EventQuery{event("sign_up", total)},
		}
	}
	valid := func() findingsv1.ExplainRequest_builder {
		return findingsv1.ExplainRequest_builder{
			Spec:        trends().Build(),
			TimeRange:   span(day, 24*time.Hour),
			Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
		}
	}
	with := func(change func(*findingsv1.ExplainRequest_builder)) *findingsv1.ExplainRequest {
		b := valid()
		change(&b)
		return b.Build()
	}
	withSpec := func(change func(*insightsv1.InsightQuerySpec_builder)) *findingsv1.ExplainRequest {
		s := trends()
		change(&s)
		return with(func(b *findingsv1.ExplainRequest_builder) { b.Spec = s.Build() })
	}

	for name, tc := range map[string]struct {
		req  *findingsv1.ExplainRequest
		want []string
	}{
		"a day of one event's count": {req: valid().Build()},
		"aggregation unset": {req: withSpec(func(s *insightsv1.InsightQuerySpec_builder) {
			s.Events = []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("sign_up")}.Build(),
			}.Build()}
		})},
		"segmentation": {req: withSpec(func(s *insightsv1.InsightQuerySpec_builder) {
			s.InsightType = insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum()
		})},
		"one series of a breakdown": {req: with(func(b *findingsv1.ExplainRequest_builder) {
			b.Series = findingsv1.Series_builder{Property: proto.String("$os"), Value: proto.String("iOS")}.Build()
		})},
		"the series without the property": {req: with(func(b *findingsv1.ExplainRequest_builder) {
			b.Series = findingsv1.Series_builder{Property: proto.String("$os"), Value: proto.String("")}.Build()
		})},
		// A breakdown folds its smaller values into $others, which no event holds.
		"the chart's other values together": {
			req: with(func(b *findingsv1.ExplainRequest_builder) {
				b.Series = findingsv1.Series_builder{Property: proto.String("$os"), Value: proto.String("$others")}.Build()
			}),
			want: []string{"explain_request.series_not_others"},
		},
		"a value that only starts like it": {req: with(func(b *findingsv1.ExplainRequest_builder) {
			b.Series = findingsv1.Series_builder{Property: proto.String("$os"), Value: proto.String("$othersville")}.Build()
		})},
		"a series that names no property": {
			req: with(func(b *findingsv1.ExplainRequest_builder) {
				b.Series = findingsv1.Series_builder{Value: proto.String("iOS")}.Build()
			}),
			want: []string{"required"},
		},
		"two events": {
			req: withSpec(func(s *insightsv1.InsightQuerySpec_builder) {
				s.Events = append(s.Events, event("purchase", total))
			}),
			want: []string{"explain_request.one_event"},
		},
		"no event": {
			req:  withSpec(func(s *insightsv1.InsightQuerySpec_builder) { s.Events = nil }),
			want: []string{"explain_request.one_event"},
		},
		"visitors": {req: withSpec(func(s *insightsv1.InsightQuerySpec_builder) {
			s.Events = []*insightsv1.EventQuery{event("sign_up", insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)}
		})},
		"an average per user": {
			req: withSpec(func(s *insightsv1.InsightQuerySpec_builder) {
				s.Events = []*insightsv1.EventQuery{event("sign_up", insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG)}
			}),
			want: []string{"explain_request.counts_only"},
		},
		"a sum of a property": {
			req: withSpec(func(s *insightsv1.InsightQuerySpec_builder) {
				sum := event("purchase", insightsv1.AggregationType_AGGREGATION_TYPE_SUM)
				sum.SetAggregationProperty("amount")
				s.Events = []*insightsv1.EventQuery{sum}
			}),
			want: []string{"explain_request.counts_only"},
		},
		"a session metric": {
			req: withSpec(func(s *insightsv1.InsightQuerySpec_builder) {
				s.Events = nil
				s.Session = insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build()
			}),
			want: []string{"explain_request.chart_type"},
		},
		"a funnel": {
			req: withSpec(func(s *insightsv1.InsightQuerySpec_builder) {
				s.InsightType = insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum()
				s.Events = append(s.Events, event("purchase", total))
			}),
			want: []string{"explain_request.chart_type"},
		},
		"top K": {
			req: with(func(b *findingsv1.ExplainRequest_builder) {
				b.Spec = insightsv1.InsightQuerySpec_builder{
					InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
					TopK:        insightsv1.TopKQuery_builder{Dimension: insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum()}.Build(),
				}.Build()
			}),
			want: []string{"explain_request.chart_type"},
		},
		"a breakdown": {
			req: withSpec(func(s *insightsv1.InsightQuerySpec_builder) {
				s.Breakdowns = []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$os")}.Build()}
			}),
			want: []string{"explain_request.series_not_breakdown"},
		},
		"granularity unset": {
			req:  with(func(b *findingsv1.ExplainRequest_builder) { b.Granularity = nil }),
			want: []string{"explain_request.chart_required"},
		},
		"a span of no chart": {
			req:  with(func(b *findingsv1.ExplainRequest_builder) { b.Spec = nil }),
			want: []string{"explain_request.chart_required"},
		},
		"a chart without a span": {
			req:  with(func(b *findingsv1.ExplainRequest_builder) { b.TimeRange = nil }),
			want: []string{"explain_request.time_or_note"},
		},
		"a note alone": {req: findingsv1.ExplainRequest_builder{AnnotationId: proto.String(noteID)}.Build()},
		"a note on a chart": {req: with(func(b *findingsv1.ExplainRequest_builder) {
			b.TimeRange, b.Granularity, b.AnnotationId = nil, nil, proto.String(noteID)
		})},
		"a note and a span": {
			req:  with(func(b *findingsv1.ExplainRequest_builder) { b.AnnotationId = proto.String(noteID) }),
			want: []string{"explain_request.time_or_note"},
		},
		"a note on a sum": {
			req: findingsv1.ExplainRequest_builder{
				AnnotationId: proto.String(noteID),
				Spec: withSpec(func(s *insightsv1.InsightQuerySpec_builder) {
					s.Events = []*insightsv1.EventQuery{event("sign_up", insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG)}
				}).GetSpec(),
			}.Build(),
			want: []string{"explain_request.counts_only"},
		},
		"a note by its text": {
			req:  findingsv1.ExplainRequest_builder{AnnotationId: proto.String("the last release")}.Build(),
			want: []string{"string.pattern"},
		},
		"granularity unspecified": {
			req: with(func(b *findingsv1.ExplainRequest_builder) {
				b.Granularity = insightsv1.Granularity_GRANULARITY_UNSPECIFIED.Enum()
			}),
			want: []string{"enum.not_in"},
		},
		"35 days across an autumn clock change": {req: with(func(b *findingsv1.ExplainRequest_builder) {
			b.TimeRange, b.Granularity = span(day, 841*time.Hour), insightsv1.Granularity_GRANULARITY_DAY.Enum()
		})},
		"over 35 days": {
			req: with(func(b *findingsv1.ExplainRequest_builder) {
				b.TimeRange, b.Granularity = span(day, 842*time.Hour), insightsv1.Granularity_GRANULARITY_DAY.Enum()
			}),
			want: []string{"explain_request.max_window"},
		},
		// A chart by the minute spans at most 6 hours, and one by the hour 14 days, so a part of it
		// can be checked with one query of the same granularity.
		"6 hours by the minute": {req: with(func(b *findingsv1.ExplainRequest_builder) {
			b.TimeRange, b.Granularity = span(day, 6*time.Hour), insightsv1.Granularity_GRANULARITY_MINUTE.Enum()
		})},
		"over 6 hours by the minute": {
			req: with(func(b *findingsv1.ExplainRequest_builder) {
				b.TimeRange, b.Granularity = span(day, 6*time.Hour+time.Minute), insightsv1.Granularity_GRANULARITY_MINUTE.Enum()
			}),
			want: []string{"explain_request.minute_max_window"},
		},
		"14 days by the hour": {req: with(func(b *findingsv1.ExplainRequest_builder) { b.TimeRange = span(day, 336*time.Hour) })},
		"over 14 days by the hour": {
			req:  with(func(b *findingsv1.ExplainRequest_builder) { b.TimeRange = span(day, 337*time.Hour) }),
			want: []string{"explain_request.hour_max_window"},
		},
		"a minute": {req: with(func(b *findingsv1.ExplainRequest_builder) { b.TimeRange = span(day, time.Minute) })},
		"under a minute": {
			req:  with(func(b *findingsv1.ExplainRequest_builder) { b.TimeRange = span(day, 30*time.Second) }),
			want: []string{"explain_request.min_window"},
		},
		"backwards": {
			req:  with(func(b *findingsv1.ExplainRequest_builder) { b.TimeRange = span(day, -time.Hour) }),
			want: []string{"time_range.from_before_to"},
		},
		"one window before": {req: with(func(b *findingsv1.ExplainRequest_builder) { b.BaselineWindowCount = proto.Int32(1) })},
		"five windows before": {
			req:  with(func(b *findingsv1.ExplainRequest_builder) { b.BaselineWindowCount = proto.Int32(5) }),
			want: []string{"int32.gte_lte"},
		},
		"nothing": {
			req:  &findingsv1.ExplainRequest{},
			want: []string{"explain_request.chart_required", "explain_request.time_or_note"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := rules(t, protovalidate.Validate(tc.req)); !slices.Equal(got, tc.want) {
				t.Errorf("broke %v, want %v", got, tc.want)
			}
		})
	}
}
