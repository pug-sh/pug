package insights

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// Somebody's first time ever is the dear part of new and lost. For any event a small table has it, and else it is read from
// all of the project's events, where FINAL is only for a filter: it can take one copy of an event and not the next.
func TestNewAndLostQuery_Scans(t *testing.T) {
	paidByCard := []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
		Property: proto.String("paid_by"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("card"),
	}.Build()}
	fromUS := []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
		Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("US"),
	}.Build()}}.Build()}
	type scans struct{ events, eventsFinal, firstTimes int }
	for _, c := range []struct {
		name   string
		kind   string
		event  []*commonv1.PropertyFilter
		report []*insightsv1.FilterGroup
		want   scans
	}{
		{"any event", "", nil, nil, scans{events: 1, firstTimes: 1}},
		{"any event of some people", "", nil, fromUS, scans{eventsFinal: 1, firstTimes: 1}},
		{"any event with a filter", "", paidByCard, nil, scans{eventsFinal: 2}},
		{"one event", "order", nil, nil, scans{events: 2}},
		{"one event of some people", "order", nil, fromUS, scans{events: 1, eventsFinal: 1}},
		{"one event with a filter", "order", paidByCard, nil, scans{eventsFinal: 2}},
	} {
		t.Run(c.name, func(t *testing.T) {
			spec := insightsv1.InsightQuerySpec_builder{Events: eventQueries(c.kind), FilterGroups: c.report}.Build()
			spec.GetEvents()[0].GetEvent().SetFilters(c.event)
			from := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
			sql, _, err := newAndLostQuery(rollupDayReq(spec), "p1", from, from.AddDate(0, 0, 8))
			if err != nil {
				t.Fatal(err)
			}
			final := strings.Count(sql, "FROM events e FINAL\n")
			got := scans{strings.Count(sql, "FROM events e") - final, final, strings.Count(sql, "FROM distinct_id_activity_states e")}
			if got != c.want {
				t.Errorf("reads %+v, want %+v:\n%s", got, c.want, sql)
			}
			requireSQL(t, sql, "use_query_cache = 1", "max_bytes_before_external_group_by")
		})
	}
}
