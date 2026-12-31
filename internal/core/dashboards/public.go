package dashboards

import (
	"maps"
	"slices"
	"strconv"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/pug-sh/pug/internal/core/insights/formula"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// ListsPeople reports whether a chart's answer is about single people. The switches name every kind of
// chart and ranking, so that a new one is decided here before anyone with a link can see it.
func ListsPeople(spec *insightsv1.InsightQuerySpec) bool {
	switch spec.GetInsightType() {
	case insightsv1.InsightType_INSIGHT_TYPE_TOP_K:
		switch spec.GetTopK().GetDimension() {
		case insightsv1.TopKQuery_DIMENSION_USER:
			return true
		case insightsv1.TopKQuery_DIMENSION_PROPERTY, insightsv1.TopKQuery_DIMENSION_EVENT_KIND:
			return false
		}
	case insightsv1.InsightType_INSIGHT_TYPE_TRENDS,
		insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION,
		insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
		insightsv1.InsightType_INSIGHT_TYPE_RETENTION,
		insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW,
		insightsv1.InsightType_INSIGHT_TYPE_MAP,
		insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS,
		insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE,
		insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN,
		insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR,
		insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST:
		return false
	}
	return true
}

// withoutPeople is a chart that lists people as someone who isn't signed in gets it: its name and place, with a
// sentence for its rows. Of its query it has only the kind, since a filter can name somebody too.
func withoutPeople(tile dbread.DashboardTile) RenderedTile {
	return RenderedTile{
		Tile: dbread.DashboardTile{
			ID:          tile.ID,
			DashboardID: tile.DashboardID,
			Kind:        tile.Kind,
			ViewMode:    tile.ViewMode,
			DisplayName: tile.DisplayName,
			Description: tile.Description,
			InsightQuery: map[string]any{
				"insightType": insightsv1.InsightType_INSIGHT_TYPE_TOP_K.String(),
				"topK":        map[string]any{"dimension": insightsv1.TopKQuery_DIMENSION_USER.String()},
			},
			Position:   tile.Position,
			Header:     tile.Header,
			CreateTime: tile.CreateTime,
			UpdateTime: tile.UpdateTime,
		},
		ErrorMessage: "This chart lists people, so it isn't shown here.",
		ErrorReason:  commonerrorsv1.ErrorReason_ERROR_REASON_PERMISSION_DENIED,
	}
}

// plainReasons are the reasons whose messages say nothing of the query. Any other can quote it.
var plainReasons = []commonerrorsv1.ErrorReason{
	commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW,
	commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_MUCH_MEMORY,
	commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_OUT_OF_TIME,
	commonerrorsv1.ErrorReason_ERROR_REASON_TOO_MANY_QUERIES,
	commonerrorsv1.ErrorReason_ERROR_REASON_INTERNAL,
	commonerrorsv1.ErrorReason_ERROR_REASON_PERMISSION_DENIED,
}

// maskTile takes out of a tile what its page doesn't draw, for someone who isn't signed in and can read the answer
// itself. The query ran as it was saved, so that its stored answer serves everybody.
func maskTile(tile *dashboardsv1.RenderedTile) {
	if tile.HasErrorMessage() && !slices.Contains(plainReasons, tile.GetErrorReason()) {
		tile.SetErrorMessage(unreadableMessage)
	}
	if spec := tile.GetTile().GetInsight().GetSpec(); spec != nil {
		dropUnseenLines(tile, spec)
		maskFilterValues(spec)
	}
}

// dropUnseenLines takes out the events that are hidden and in no formula, and their lines. An event's place stays,
// since the formulas and the other lines go by it. Its name stays where a line that is drawn has the same one: the page
// numbers the lines of one name, and says it anyway.
func dropUnseenLines(tile *dashboardsv1.RenderedTile, spec *insightsv1.InsightQuerySpec) {
	events, unseen := spec.GetEvents(), unseenEvents(spec)
	if len(unseen) == 0 {
		return
	}
	drawn := map[string]bool{}
	for i, event := range events {
		if !unseen[i] {
			drawn[event.GetEvent().GetKind()] = true
		}
	}
	for i := range unseen {
		kind := events[i].GetEvent().GetKind()
		if !drawn[kind] {
			kind = "(hidden)" // not none, which stands for an event of any kind: the page numbers those too
		}
		events[i] = insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: &kind}.Build(), Hidden: proto.Bool(true)}.Build()
	}
	if tile.GetResult().HasTrends() {
		result := proto.CloneOf(tile.GetResult()) // others can hold the one it came in
		result.GetTrends().SetSeries(slices.DeleteFunc(result.GetTrends().GetSeries(), func(series *insightsv1.TrendSeries) bool {
			return unseen[int(series.GetEventIndex())]
		}))
		maps.DeleteFunc(result.GetEventNames(), func(kind, _ string) bool { return !drawn[kind] })
		tile.SetResult(result)
	}
}

// unseenEvents are the events, by their place, whose lines the page draws neither by themselves nor in a formula. While
// it can draw none of the formulas, it shows the hidden ones too.
func unseenEvents(spec *insightsv1.InsightQuerySpec) map[int]bool {
	formulas, read := 0, map[int]bool{}
	for _, f := range spec.GetFormulas() {
		rows, err := formula.Reads(f.GetExpression(), len(spec.GetEvents()))
		if err != nil {
			continue
		}
		formulas++
		for _, row := range rows {
			read[row] = true
		}
	}
	unseen := map[int]bool{}
	for i, event := range spec.GetEvents() {
		if formulas > 0 && event.GetHidden() && !read[i] {
			unseen[i] = true
		}
	}
	return unseen
}

// maskFilterValues puts 1, 2 and so on for what a query's filters look for and for the steps that a user flow leaves out,
// equal ones the same: the page only asks whether two of its events are. It finds a filter wherever the query holds one.
func maskFilterValues(spec *insightsv1.InsightQuerySpec) {
	numbers := map[string]string{"": ""}
	mask := func(value string) string {
		if _, ok := numbers[value]; !ok {
			numbers[value] = strconv.Itoa(len(numbers))
		}
		return numbers[value]
	}
	maskAll := func(values []string) []string {
		values = slices.Clone(values)
		for i, value := range values {
			values[i] = mask(value)
		}
		return values
	}
	maskMessage := func(at protopath.Values) error {
		message, ok := at.Index(-1).Value.Interface().(protoreflect.Message)
		if !ok {
			return nil
		}
		switch message := message.Interface().(type) {
		case *commonv1.PropertyFilter:
			if message.HasValue() {
				message.SetValue(mask(message.GetValue()))
			}
			message.SetValues(maskAll(message.GetValues()))
		case *insightsv1.UserFlowQuery:
			message.SetLeaveOut(maskAll(message.GetLeaveOut()))
		}
		return nil
	}
	_ = protorange.Options{Stable: true}.Range(spec.ProtoReflect(), maskMessage, nil) // maskMessage never fails
}
