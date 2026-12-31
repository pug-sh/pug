package rpc

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	audiencesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/audiences/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	shareddashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/dashboards/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	goalsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/goals/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	savedeventsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/savedevents/v1"
)

func equalsFilter(property, value string) *commonv1.PropertyFilter {
	return commonv1.PropertyFilter_builder{
		Property: proto.String(property),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String(value),
	}.Build()
}

func inFilter(values ...string) *commonv1.PropertyFilter {
	return commonv1.PropertyFilter_builder{
		Property: proto.String("p"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(),
		Values:   values,
	}.Build()
}

// filtersN returns n filters on p = v.
func filtersN(n int) []*commonv1.PropertyFilter {
	out := make([]*commonv1.PropertyFilter, n)
	for i := range out {
		out[i] = equalsFilter("p", "v")
	}
	return out
}

// valuesN returns the values v0 to v<n-1>.
func valuesN(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("v%d", i)
	}
	return out
}

func groupOf(filters ...*commonv1.PropertyFilter) *insightsv1.FilterGroup {
	return insightsv1.FilterGroup_builder{Filters: filters}.Build()
}

// groupsN returns n groups of one filter each.
func groupsN(n int) []*insightsv1.FilterGroup {
	out := make([]*insightsv1.FilterGroup, n)
	for i := range out {
		out[i] = groupOf(equalsFilter("p", "v"))
	}
	return out
}

func long(n int) string { return strings.Repeat("a", n) }

// specWith returns a valid trends spec of one event with set applied.
func specWith(set func(s *insightsv1.InsightQuerySpec)) *insightsv1.InsightQuerySpec {
	return trendsQuery(set).GetSpec()
}

func explainOf(spec *insightsv1.InsightQuerySpec, series *findingsv1.Series) *findingsv1.ExplainRequest {
	return findingsv1.ExplainRequest_builder{
		Spec:   spec,
		Series: series,
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(listRuleDay), To: timestamppb.New(listRuleDay.Add(time.Hour)),
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
	}.Build()
}

func profileGroups(groups, filters int) []*profilesv1.FilterGroup {
	out := make([]*profilesv1.FilterGroup, groups)
	for i := range out {
		out[i] = profilesv1.FilterGroup_builder{Filters: filtersN(filters)}.Build()
	}
	return out
}

// flowWithout asks what people did after a page view, without the steps of these names.
func flowWithout(names ...string) *insightsv1.QueryRequest {
	return trendsQuery(func(s *insightsv1.InsightQuerySpec) {
		s.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW)
		s.SetEvents(nil)
		s.SetUserFlow(insightsv1.UserFlowQuery_builder{After: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(), LeaveOut: names}.Build())
	})
}

// peopleWho lists the people who did event on a day, with the sum of property.
func peopleWho(event *commonv1.EventFilter, property string) *profilesv1.ListRequest {
	return profilesv1.ListRequest_builder{EventCondition: profilesv1.ProfileListEventCondition_builder{
		Event: event,
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(listRuleDay), To: timestamppb.New(listRuleDay.AddDate(0, 0, 1)),
		}.Build(),
		Measure: profilesv1.ProfileListEventMeasure_builder{
			Aggregation: profilesv1.ProfileListEventAggregation_PROFILE_LIST_EVENT_AGGREGATION_SUM.Enum(), Property: proto.String(property),
		}.Build(),
	}.Build()}.Build()
}

func audienceOf(rule *audiencesv1.AudienceRule) *audiencesv1.CreateRequest {
	return audiencesv1.CreateRequest_builder{
		Name: proto.String("a"),
		RuleSet: audiencesv1.AudienceRuleSet_builder{Groups: []*audiencesv1.AudienceRuleGroup{
			audiencesv1.AudienceRuleGroup_builder{Rules: []*audiencesv1.AudienceRule{rule}}.Build(),
		}}.Build(),
	}.Build()
}

// Each list and string in an insight spec, and in the requests that carry its
// filters or name properties and kinds, has a limit: at the limit the request is
// valid, and one past it breaks that limit's rule alone.
func TestSpecLimits(t *testing.T) {
	tests := []struct {
		name  string
		limit int
		want  string // the rule broken one past the limit, as "path: rule"
		build func(n int) proto.Message
	}{
		{name: "events", limit: 50, want: "spec.events: repeated.max_items", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) { s.SetEvents(eventQueries(n)) })
		}},
		{name: "filter groups", limit: 50, want: "spec.filter_groups: repeated.max_items", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) { s.SetFilterGroups(groupsN(n)) })
		}},
		{name: "filters in a group", limit: 50, want: "spec.filter_groups.filters: repeated.max_items", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.SetFilterGroups([]*insightsv1.FilterGroup{groupOf(filtersN(n)...)})
			})
		}},
		{name: "filters on an event", limit: 50, want: "spec.events.event.filters: repeated.max_items", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) { s.GetEvents()[0].GetEvent().SetFilters(filtersN(n)) })
		}},
		{name: "listed values", limit: 1000, want: "spec.filter_groups.filters.values: repeated.max_items", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.SetFilterGroups([]*insightsv1.FilterGroup{groupOf(inFilter(valuesN(n)...))})
			})
		}},
		{name: "a listed value's length", limit: 1024, want: "spec.filter_groups.filters.values: string.max_len", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.SetFilterGroups([]*insightsv1.FilterGroup{groupOf(inFilter("v", long(n)))})
			})
		}},
		{name: "a value's length", limit: 1024, want: "spec.filter_groups.filters.value: string.max_len", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.SetFilterGroups([]*insightsv1.FilterGroup{groupOf(equalsFilter("p", long(n)))})
			})
		}},
		{name: "a filter's property", limit: 1024, want: "spec.filter_groups.filters.property: string.max_len", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.SetFilterGroups([]*insightsv1.FilterGroup{groupOf(equalsFilter(long(n), "v"))})
			})
		}},
		{name: "an event kind", limit: 255, want: "spec.events.event.kind: string.max_len", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) { s.SetEvents([]*insightsv1.EventQuery{eventOn(long(n))}) })
		}},
		{name: "steps left out of a user flow", limit: 50, want: "spec.user_flow.leave_out: repeated.max_items", build: func(n int) proto.Message {
			return flowWithout(valuesN(n)...)
		}},
		{name: "a step left out of a user flow", limit: 1024, want: "spec.user_flow.leave_out: string.max_len", build: func(n int) proto.Message {
			return flowWithout(long(n))
		}},
		{name: "a breakdown's property", limit: 1024, want: "spec.breakdowns.property: string.max_len", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) { s.SetBreakdowns(breakdownsOf(long(n))) })
		}},
		{name: "an aggregated property", limit: 1024, want: "spec.events.aggregation_property: string.max_len", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.GetEvents()[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_SUM)
				s.GetEvents()[0].SetAggregationProperty(long(n))
			})
		}},
		{name: "a top K property", limit: 1024, want: "spec.top_k.property: string.max_len", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TOP_K)
				s.SetEvents(nil)
				s.SetTopK(insightsv1.TopKQuery_builder{
					Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(), Property: proto.String(long(n)),
				}.Build())
			})
		}},
		{name: "a top K metric property", limit: 1024, want: "spec.top_k.metric_property: string.max_len", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TOP_K)
				s.SetEvents(nil)
				s.SetTopK(insightsv1.TopKQuery_builder{
					Dimension:      insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
					Metric:         insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(),
					MetricProperty: proto.String(long(n)),
				}.Build())
			})
		}},
		{name: "a map metric property", limit: 1024, want: "spec.map.metric_property: string.max_len", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_MAP)
				s.SetEvents(nil)
				s.SetMap(insightsv1.MapQuery_builder{
					Metric: insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(), MetricProperty: proto.String(long(n)),
				}.Build())
			})
		}},
		{name: "a user flow node property", limit: 1024, want: "spec.user_flow.node_property: string.max_len", build: func(n int) proto.Message {
			return trendsQuery(func(s *insightsv1.InsightQuerySpec) {
				s.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW)
				s.SetEvents(nil)
				s.SetUserFlow(insightsv1.UserFlowQuery_builder{
					NodeKind: insightsv1.UserFlowQuery_NODE_KIND_PROPERTY.Enum(), NodeProperty: proto.String(long(n)),
				}.Build())
			})
		}},
		{name: "segment events", limit: 50, want: "events: repeated.max_items", build: func(n int) proto.Message {
			return insightsv1.SegmentUsersRequest_builder{
				TimeRange: trendsQuery(func(*insightsv1.InsightQuerySpec) {}).GetTimeRange(),
				Events:    eventQueries(n),
			}.Build()
		}},
		{name: "segment filter groups", limit: 50, want: "filter_groups: repeated.max_items", build: func(n int) proto.Message {
			return insightsv1.SegmentUsersRequest_builder{
				TimeRange:    trendsQuery(func(*insightsv1.InsightQuerySpec) {}).GetTimeRange(),
				Events:       eventQueries(1),
				FilterGroups: groupsN(n),
			}.Build()
		}},
		{name: "a segment page token", limit: 1024, want: "page_token: string.max_len", build: func(n int) proto.Message {
			return insightsv1.SegmentUsersRequest_builder{
				TimeRange: trendsQuery(func(*insightsv1.InsightQuerySpec) {}).GetTimeRange(),
				Events:    eventQueries(1),
				PageToken: proto.String(long(n)),
			}.Build()
		}},
		{name: "an explained spec's filter groups", limit: 50, want: "spec.filter_groups: repeated.max_items", build: func(n int) proto.Message {
			return explainOf(specWith(func(s *insightsv1.InsightQuerySpec) { s.SetFilterGroups(groupsN(n)) }), nil)
		}},
		{name: "a note chart's filter groups", limit: 50, want: "chart_query.filter_groups: repeated.max_items", build: func(n int) proto.Message {
			return annotationsv1.CreateRequest_builder{
				Text: proto.String("x"), StartTime: timestamppb.New(listRuleDay),
				ChartQuery: specWith(func(s *insightsv1.InsightQuerySpec) { s.SetFilterGroups(groupsN(n)) }),
			}.Build()
		}},
		{name: "an app tile's filter groups", limit: 50, want: "tiles.insight.spec.filter_groups: repeated.max_items", build: func(n int) proto.Message {
			return dashboardsv1.DashboardsServiceUpsertRequest_builder{
				Id: proto.String("d"), DisplayName: proto.String("d"),
				Tiles: []*dashboardsv1.DashboardTileInput{dashboardsv1.DashboardTileInput_builder{
					Insight: dashboardsv1.InsightTileContent_builder{
						Spec: specWith(func(s *insightsv1.InsightQuerySpec) { s.SetFilterGroups(groupsN(n)) }),
					}.Build(),
				}.Build()},
			}.Build()
		}},
		{name: "a shared tile's filter groups", limit: 50, want: "tiles.spec.filter_groups: repeated.max_items", build: func(n int) proto.Message {
			return shareddashboardsv1.UpsertRequest_builder{
				DisplayName: proto.String("d"),
				Tiles: []*shareddashboardsv1.Tile{shareddashboardsv1.Tile_builder{
					Spec: specWith(func(s *insightsv1.InsightQuerySpec) { s.SetFilterGroups(groupsN(n)) }),
				}.Build()},
			}.Build()
		}},
		{name: "an activity filter's values", limit: 1000, want: "property_filters.values: repeated.max_items", build: func(n int) proto.Message {
			return activityv1.GetActivityFeedRequest_builder{
				DistinctId: proto.String("u"), PropertyFilters: []*commonv1.PropertyFilter{inFilter(valuesN(n)...)},
			}.Build()
		}},
		{name: "an explored event's filters", limit: 50, want: "events.filters: repeated.max_items", build: func(n int) proto.Message {
			return activityv1.GetEventExplorerRequest_builder{Events: []*commonv1.EventFilter{
				commonv1.EventFilter_builder{Kind: proto.String("a"), Filters: filtersN(n)}.Build(),
			}}.Build()
		}},
		{name: "profile list filter groups", limit: 50, want: "filter_groups: repeated.max_items", build: func(n int) proto.Message {
			return profilesv1.ListRequest_builder{FilterGroups: profileGroups(n, 1)}.Build()
		}},
		{name: "profile list filters in a group", limit: 50, want: "filter_groups.filters: repeated.max_items", build: func(n int) proto.Message {
			return profilesv1.ListRequest_builder{FilterGroups: profileGroups(1, n)}.Build()
		}},
		{name: "profile list values", limit: 1000, want: "filter_groups.filters.values: repeated.max_items", build: func(n int) proto.Message {
			return profilesv1.ListRequest_builder{FilterGroups: []*profilesv1.FilterGroup{
				profilesv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{inFilter(valuesN(n)...)}}.Build(),
			}}.Build()
		}},
		{name: "a profile list event's filters", limit: 50, want: "event_condition.event.filters: repeated.max_items", build: func(n int) proto.Message {
			return peopleWho(commonv1.EventFilter_builder{Kind: proto.String("a"), Filters: filtersN(n)}.Build(), "p")
		}},
		{name: "a profile list measure's property", limit: 1024, want: "event_condition.measure.property: string.max_len", build: func(n int) proto.Message {
			return peopleWho(commonv1.EventFilter_builder{Kind: proto.String("a")}.Build(), long(n))
		}},
		{name: "an audience trait's values", limit: 1000, want: "rule_set.groups.rules.profile_trait.values: repeated.max_items", build: func(n int) proto.Message {
			return audienceOf(audiencesv1.AudienceRule_builder{ProfileTrait: inFilter(valuesN(n)...)}.Build())
		}},
		{name: "an audience event's filters", limit: 50, want: "rule_set.groups.rules.event_count.event.filters: repeated.max_items", build: func(n int) proto.Message {
			return audienceOf(audiencesv1.AudienceRule_builder{EventCount: audiencesv1.EventCountRule_builder{
				Event:           commonv1.EventFilter_builder{Kind: proto.String("a"), Filters: filtersN(n)}.Build(),
				LookbackSeconds: proto.Uint32(60),
				AtLeast:         proto.Uint32(1),
			}.Build()}.Build())
		}},
		{name: "an insights property values key", limit: 1024, want: "property_key: string.max_len", build: func(n int) proto.Message {
			return insightsv1.GetPropertyValuesRequest_builder{
				PropertyKey: proto.String(long(n)), Source: commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM.Enum(),
			}.Build()
		}},
		{name: "an insights property values event kind", limit: 255, want: "event_kind: string.max_len", build: func(n int) proto.Message {
			return insightsv1.GetPropertyValuesRequest_builder{
				PropertyKey: proto.String("p"), Source: commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM.Enum(), EventKind: proto.String(long(n)),
			}.Build()
		}},
		{name: "an activity property values key", limit: 1024, want: "property_key: string.max_len", build: func(n int) proto.Message {
			return activityv1.GetPropertyValuesRequest_builder{
				PropertyKey: proto.String(long(n)), Source: commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM.Enum(),
			}.Build()
		}},
		{name: "an activity property values event kind", limit: 255, want: "event_kind: string.max_len", build: func(n int) proto.Message {
			return activityv1.GetPropertyValuesRequest_builder{
				PropertyKey: proto.String("p"), Source: commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM.Enum(), EventKind: proto.String(long(n)),
			}.Build()
		}},
		{name: "a filter schema event kind", limit: 255, want: "event_kind: string.max_len", build: func(n int) proto.Message {
			return commonv1.GetFilterSchemaRequest_builder{EventKind: proto.String(long(n))}.Build()
		}},
		{name: "an explained series' property", limit: 1024, want: "series.property: string.max_len", build: func(n int) proto.Message {
			return explainOf(specWith(func(*insightsv1.InsightQuerySpec) {}), findingsv1.Series_builder{Property: proto.String(long(n))}.Build())
		}},
		{name: "an explained series' value", limit: 1024, want: "series.value: string.max_len", build: func(n int) proto.Message {
			return explainOf(specWith(func(*insightsv1.InsightQuerySpec) {}), findingsv1.Series_builder{
				Property: proto.String("p"), Value: proto.String(long(n)),
			}.Build())
		}},
		{name: "a goal event's filters", limit: 50, want: "event.filters: repeated.max_items", build: func(n int) proto.Message {
			return goalsv1.PreviewRequest_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("signup"), Filters: filtersN(n)}.Build()}.Build()
		}},
		{name: "a goal's name", limit: 40, want: "display_name: string.max_len", build: func(n int) proto.Message {
			return goalsv1.CreateRequest_builder{
				DisplayName: proto.String(long(n)), Event: commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build(),
			}.Build()
		}},
		{name: "a saved event's filters", limit: 50, want: "events.filters: repeated.max_items", build: func(n int) proto.Message {
			return savedeventsv1.PreviewRequest_builder{Events: []*commonv1.EventFilter{
				commonv1.EventFilter_builder{Kind: proto.String("signup"), Filters: filtersN(n)}.Build(),
			}}.Build()
		}},
		{name: "a saved event's name", limit: 40, want: "display_name: string.max_len", build: func(n int) proto.Message {
			return savedeventsv1.CreateRequest_builder{
				DisplayName: proto.String(long(n)), Events: []*commonv1.EventFilter{commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()},
			}.Build()
		}},
		{name: "a saved event's events", limit: 10, want: "events: repeated.max_items", build: func(n int) proto.Message {
			events := make([]*commonv1.EventFilter, n)
			for i := range events {
				events[i] = commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()
			}
			return savedeventsv1.PreviewRequest_builder{Events: events}.Build()
		}},
		{name: "a profile list sort property", limit: 1024, want: "sort_property.property: string.max_len", build: func(n int) proto.Message {
			return profilesv1.ListRequest_builder{
				Sort: profilesv1.ProfileListSort_PROFILE_LIST_SORT_PROPERTY.Enum(),
				SortProperty: profilesv1.ProfileListSortProperty_builder{
					Property: proto.String(long(n)), Source: commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
				}.Build(),
			}.Build()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := protovalidate.Validate(tt.build(tt.limit)); err != nil {
				t.Errorf("at the limit of %d: %v", tt.limit, err)
			}
			if got := brokenRules(protovalidate.Validate(tt.build(tt.limit + 1))); !slices.Equal(got, []string{tt.want}) {
				t.Errorf("one past the limit of %d broke %q, want %q", tt.limit, got, tt.want)
			}
		})
	}
}
