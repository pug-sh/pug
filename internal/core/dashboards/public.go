package dashboards

import (
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// listsPeople reports whether a chart's answer is about single people. The switches name every kind of
// chart and ranking, so that a new one is decided here before anyone with a link can see it.
func listsPeople(spec *insightsv1.InsightQuerySpec) bool {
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
		insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR:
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
