package dashboards

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	shareddashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

func trendsSpec(kind string) *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()}.Build()},
	}.Build()
}

func pos(x, y, w, h int32) *shareddashboardsv1.Position {
	return shareddashboardsv1.Position_builder{X: proto.Int32(x), Y: proto.Int32(y), W: proto.Int32(w), H: proto.Int32(h)}.Build()
}

func markdownTile(body string) *shareddashboardsv1.Tile {
	return shareddashboardsv1.Tile_builder{Markdown: proto.String(body)}.Build()
}

// TestUpsertRequestRules checks the rules protovalidate enforces, each with a
// request it refuses beside the valid one it was cut from.
func TestUpsertRequestRules(t *testing.T) {
	create := func() *shareddashboardsv1.UpsertRequest {
		return shareddashboardsv1.UpsertRequest_builder{
			DisplayName: proto.String("Growth"),
			Tiles: []*shareddashboardsv1.Tile{
				shareddashboardsv1.Tile_builder{DisplayName: proto.String("Signups"), Spec: trendsSpec("signup"), Chart: shareddashboardsv1.Chart_CHART_BAR.Enum(), Position: pos(0, 0, 6, 22)}.Build(),
				markdownTile("See [the docs](https://pug.sh)"),
			},
		}.Build()
	}
	edit := func() *shareddashboardsv1.UpsertRequest {
		return shareddashboardsv1.UpsertRequest_builder{
			Id:         proto.String("d1"),
			UpdateTime: timestamppb.Now(),
			Tiles: []*shareddashboardsv1.Tile{
				shareddashboardsv1.Tile_builder{Id: proto.String("t1"), DisplayName: proto.String("Renamed")}.Build(),
				markdownTile("New"),
			},
			Remove: []string{"t2"},
		}.Build()
	}
	for name, req := range map[string]*shareddashboardsv1.UpsertRequest{"create": create(), "edit": edit()} {
		if err := protovalidate.Validate(req); err != nil {
			t.Fatalf("valid %s refused: %v", name, err)
		}
	}

	refused := []struct {
		name string
		req  *shareddashboardsv1.UpsertRequest
	}{
		{"create without a name", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.ClearDisplayName() })},
		{"create with update_time", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.SetUpdateTime(timestamppb.Now()) })},
		{"create with remove", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.SetRemove([]string{"t1"}) })},
		{"create with a tile id", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[1].SetId("t1") })},
		{"edit without update_time", with(edit(), func(r *shareddashboardsv1.UpsertRequest) { r.ClearUpdateTime() })},
		{"new tile with neither spec nor markdown", with(edit(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[1].ClearMarkdown() })},
		{"new tile with spec and markdown", with(edit(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[1].SetSpec(trendsSpec("signup")) })},
		{"tile changed twice", with(edit(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[1].SetId("t1") })},
		{"tile changed and removed", with(edit(), func(r *shareddashboardsv1.UpsertRequest) { r.SetRemove([]string{"t1"}) })},
		{"tile removed twice", with(edit(), func(r *shareddashboardsv1.UpsertRequest) { r.SetRemove([]string{"t2", "t2"}) })},
		{"empty id in remove", with(edit(), func(r *shareddashboardsv1.UpsertRequest) { r.SetRemove([]string{""}) })},
		{"segmentation", with(create(), func(r *shareddashboardsv1.UpsertRequest) {
			r.GetTiles()[0].GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
		})},
		{"session stats", with(create(), func(r *shareddashboardsv1.UpsertRequest) {
			r.GetTiles()[0].SetSpec(insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS.Enum(),
				Session: insightsv1.SessionQuery_builder{
					Metrics: []insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_SESSIONS},
				}.Build(),
			}.Build())
		})},
		{"markdown image", with(create(), func(r *shareddashboardsv1.UpsertRequest) {
			r.GetTiles()[1].SetMarkdown("![chart](https://evil.example/c.png?d=secret)")
		})},
		{"empty markdown", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[1].SetMarkdown("") })},
		{"long markdown", with(create(), func(r *shareddashboardsv1.UpsertRequest) {
			r.GetTiles()[1].SetMarkdown(strings.Repeat("a", 100001))
		})},
		{"undefined chart", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[0].SetChart(shareddashboardsv1.Chart(99)) })},
		{"empty name", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.SetDisplayName("") })},
		{"long name", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.SetDisplayName(strings.Repeat("a", 151)) })},
		{"long description", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.SetDescription(strings.Repeat("a", 2001)) })},
		{"long tile name", with(create(), func(r *shareddashboardsv1.UpsertRequest) {
			r.GetTiles()[0].SetDisplayName(strings.Repeat("a", 151))
		})},
		{"long tile description", with(create(), func(r *shareddashboardsv1.UpsertRequest) {
			r.GetTiles()[0].SetDescription(strings.Repeat("a", 2001))
		})},
		{"101 tiles", with(create(), func(r *shareddashboardsv1.UpsertRequest) {
			for len(r.GetTiles()) <= 100 {
				r.SetTiles(append(r.GetTiles(), markdownTile("More")))
			}
		})},
		{"x past the grid", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[0].SetPosition(pos(12, 0, 2, 22)) })},
		{"w of one column", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[0].SetPosition(pos(0, 0, 1, 22)) })},
		{"w past the grid", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[0].SetPosition(pos(0, 0, 13, 22)) })},
		{"x + w past the grid", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[0].SetPosition(pos(8, 0, 6, 22)) })},
		{"negative y", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[0].SetPosition(pos(0, -1, 6, 22)) })},
		{"y past 100000", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[0].SetPosition(pos(0, 100001, 6, 22)) })},
		{"h of zero", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[0].SetPosition(pos(0, 0, 6, 0)) })},
		{"h past 800", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[0].SetPosition(pos(0, 0, 6, 801)) })},
		{"position without x", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[0].GetPosition().ClearX() })},
		{"position without h", with(create(), func(r *shareddashboardsv1.UpsertRequest) { r.GetTiles()[0].GetPosition().ClearH() })},
	}
	for _, tc := range refused {
		if err := protovalidate.Validate(tc.req); err == nil {
			t.Errorf("%s: accepted", tc.name)
		}
	}
}

// A tile takes what the dashboard page draws. A session metric's trend is one of them, but its landing and exit
// pages aren't.
func TestTileSpecDrawable(t *testing.T) {
	tile := func(spec *insightsv1.InsightQuerySpec) error {
		return protovalidate.Validate(shareddashboardsv1.Tile_builder{DisplayName: proto.String("Tile"), Spec: spec}.Build())
	}
	session := func(insightType insightsv1.InsightType, metric insightsv1.SessionMetric) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{
			InsightType: insightType.Enum(),
			Session:     insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build(),
			Breakdowns:  []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$pathname")}.Build()},
		}.Build()
	}
	drawn := map[insightsv1.SessionMetric]bool{
		insightsv1.SessionMetric_SESSION_METRIC_SESSIONS:               true,
		insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION:           true,
		insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE:            true,
		insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION: true,
		insightsv1.SessionMetric_SESSION_METRIC_ENTRY:                  false,
		insightsv1.SessionMetric_SESSION_METRIC_EXIT:                   false,
	}
	for n := range insightsv1.SessionMetric_name {
		metric := insightsv1.SessionMetric(n)
		if metric == insightsv1.SessionMetric_SESSION_METRIC_UNSPECIFIED {
			continue
		}
		want, listed := drawn[metric]
		if !listed {
			t.Errorf("decide whether a tile can show %s", metric)
		}
		spec := session(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, metric)
		if err := protovalidate.Validate(spec); err != nil {
			t.Fatalf("%s breaks a rule of its own: %v", metric, err)
		}
		if err := tile(spec); (err == nil) != want || err != nil && !refusedAsUndrawable(err) {
			t.Errorf("%s: %v, want it accepted: %v", metric, err, want)
		}
	}
	for _, insightType := range []insightsv1.InsightType{insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN, insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR} {
		spec := trendsSpec("signup")
		spec.SetInsightType(insightType)
		if err := tile(spec); err != nil {
			t.Errorf("%s: %v", insightType, err)
		}
	}
}

// A chart that only one of saving and reading knows would be lost on the way.
func TestEveryChartIsReadBack(t *testing.T) {
	for n, name := range shareddashboardsv1.Chart_name {
		chart := shareddashboardsv1.Chart(n)
		if chart == shareddashboardsv1.Chart_CHART_UNSPECIFIED {
			continue
		}
		view := viewModeFromChart(chart)
		if read := chartFromView(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, view); read == nil || *read != chart {
			t.Errorf("%s is saved as %s and read as %v", name, view, read)
		}
	}
	// The app may have saved one, but a top K can't be a sunburst.
	rings := dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_SUNBURST
	if read := chartFromView(insightsv1.InsightType_INSIGHT_TYPE_TOP_K, rings); read != nil {
		t.Errorf("a top K's sunburst is read as %s", read)
	}
}

func refusedAsUndrawable(err error) bool { return refusedBy(err, "tile.spec_drawable") }

func refusedBy(err error, rule string) bool {
	var ve *protovalidate.ValidationError
	return errors.As(err, &ve) && slices.ContainsFunc(ve.Violations, func(v *protovalidate.Violation) bool {
		return v.Proto.GetRuleId() == rule
	})
}

// The specs leave session out, so only the type can trip tile.spec_drawable.
func TestTileSpecDrawableRefusesByType(t *testing.T) {
	for _, insightType := range []insightsv1.InsightType{
		insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION,
		insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS,
		insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE,
	} {
		t.Run(insightType.String(), func(t *testing.T) {
			tile := shareddashboardsv1.Tile_builder{
				DisplayName: proto.String("Stats"),
				Spec:        insightsv1.InsightQuerySpec_builder{InsightType: insightType.Enum()}.Build(),
			}.Build()
			if err := protovalidate.Validate(tile); !refusedAsUndrawable(err) {
				t.Fatalf("tile.spec_drawable did not refuse the spec: %v", err)
			}
		})
	}
}

// A page that doesn't know after and before drops them as it reads a tile, and saves the board without them.
func TestATileTakesNoUserFlowAtAnEvent(t *testing.T) {
	bought := commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build()
	for name, tc := range map[string]struct {
		flow    *insightsv1.UserFlowQuery
		refused bool
	}{
		"from the start of a session": {&insightsv1.UserFlowQuery{}, false},
		"after an event":              {insightsv1.UserFlowQuery_builder{After: bought}.Build(), true},
		"before an event":             {insightsv1.UserFlowQuery_builder{Before: bought}.Build(), true},
	} {
		t.Run(name, func(t *testing.T) {
			err := protovalidate.Validate(shareddashboardsv1.Tile_builder{
				DisplayName: proto.String("Paths"),
				Spec:        insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(), UserFlow: tc.flow}.Build(),
			}.Build())
			if (err != nil) != tc.refused || err != nil && !refusedBy(err, "tile.user_flow_drawable") {
				t.Errorf("got %v, want it refused: %v", err, tc.refused)
			}
		})
	}
}

func TestGetRequestNeedsID(t *testing.T) {
	if err := protovalidate.Validate(&shareddashboardsv1.GetRequest{}); err == nil {
		t.Fatal("Get without an id accepted")
	}
}

func with(r *shareddashboardsv1.UpsertRequest, change func(*shareddashboardsv1.UpsertRequest)) *shareddashboardsv1.UpsertRequest {
	change(r)
	return r
}
