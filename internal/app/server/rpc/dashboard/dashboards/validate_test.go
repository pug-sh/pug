package dashboards

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// ----- GridPosition bounds (T6) ------------------------------------------

func TestPosition_RejectsWidthOutOfBounds(t *testing.T) {
	cases := []struct {
		name string
		w    int32
	}{
		{"zero", 0},
		{"over", 73},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := requestWithPosition(dashboardsv1.GridPosition_builder{
				X: proto.Int32(0), Y: proto.Int32(0),
				W: proto.Int32(tc.w), H: proto.Int32(4),
			}.Build())
			if err := protovalidate.Validate(req); err == nil {
				t.Fatalf("expected validation error for w=%d (allowed range 1..72)", tc.w)
			}
		})
	}
}

func TestPosition_RejectsHeightOutOfBounds(t *testing.T) {
	cases := []struct {
		name string
		h    int32
	}{
		{"zero", 0},
		{"over", 801},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := requestWithPosition(dashboardsv1.GridPosition_builder{
				X: proto.Int32(0), Y: proto.Int32(0),
				W: proto.Int32(4), H: proto.Int32(tc.h),
			}.Build())
			if err := protovalidate.Validate(req); err == nil {
				t.Fatalf("expected validation error for h=%d (allowed range 1..800)", tc.h)
			}
		})
	}
}

func TestPosition_RejectsNegativeCoordinates(t *testing.T) {
	cases := []struct {
		name  string
		mut   func(p *dashboardsv1.GridPosition)
		field string
	}{
		{"x", func(p *dashboardsv1.GridPosition) { p.SetX(-1) }, "x"},
		{"y", func(p *dashboardsv1.GridPosition) { p.SetY(-1) }, "y"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pos := dashboardsv1.GridPosition_builder{
				X: proto.Int32(0), Y: proto.Int32(0),
				W: proto.Int32(4), H: proto.Int32(4),
			}.Build()
			tc.mut(pos)
			if err := protovalidate.Validate(requestWithPosition(pos)); err == nil {
				t.Fatalf("expected validation error for negative %s", tc.field)
			}
		})
	}
}

func TestPosition_RejectsMissingWidthHeight(t *testing.T) {
	// w/h carry a floor of 1, but under edition-2023 explicit presence a
	// per-field rule fires only when the field is set. A present-but-partial
	// position (x/y given, w/h omitted) would otherwise slip through as a
	// zero-size tile; the message-level CEL requires both w and h whenever a
	// position is set.
	cases := []struct {
		name string
		pos  *dashboardsv1.GridPosition
	}{
		{"x/y only", dashboardsv1.GridPosition_builder{X: proto.Int32(1), Y: proto.Int32(2)}.Build()},
		{"w only", dashboardsv1.GridPosition_builder{W: proto.Int32(4)}.Build()},
		{"h only", dashboardsv1.GridPosition_builder{H: proto.Int32(4)}.Build()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := protovalidate.Validate(requestWithPosition(tc.pos)); err == nil {
				t.Fatalf("expected validation error for partial position (%s)", tc.name)
			}
		})
	}
}

func TestPosition_AcceptsBoundaryValues(t *testing.T) {
	// Guards the bounds annotations against an lt-vs-lte slip: the inclusive
	// edges (w 1/72, h 1/800, x/y 0) must validate.
	cases := []struct {
		name string
		pos  *dashboardsv1.GridPosition
	}{
		{"min", dashboardsv1.GridPosition_builder{X: proto.Int32(0), Y: proto.Int32(0), W: proto.Int32(1), H: proto.Int32(1)}.Build()},
		{"max", dashboardsv1.GridPosition_builder{X: proto.Int32(0), Y: proto.Int32(0), W: proto.Int32(72), H: proto.Int32(800)}.Build()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := protovalidate.Validate(requestWithPosition(tc.pos)); err != nil {
				t.Fatalf("unexpected validation error at boundary (%s): %v", tc.name, err)
			}
		})
	}
}

// requestWithPosition builds a minimal DashboardTileInput wrapping a single
// position so the TestPosition_* cases can pin GridPosition-level constraints
// (width, height, non-negative coordinates) without duplicating the message
// shape across every test.
func requestWithPosition(position *dashboardsv1.GridPosition) *dashboardsv1.DashboardTileInput {
	return dashboardsv1.DashboardTileInput_builder{
		Markdown: dashboardsv1.MarkdownTileContent_builder{Body: proto.String("x")}.Build(),
		Position: position,
	}.Build()
}

// ----- DashboardsServiceCreateRequest validation (T7) --------------------

func TestCreateDashboardRequest_RejectsMissingDisplayName(t *testing.T) {
	req := dashboardsv1.DashboardsServiceCreateRequest_builder{
		Description: proto.String("desc"),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("expected validation error for missing display_name")
	}
}

func TestCreateDashboardRequest_RejectsOverMaxDisplayName(t *testing.T) {
	req := dashboardsv1.DashboardsServiceCreateRequest_builder{
		DisplayName: proto.String(strings.Repeat("a", 151)),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("expected validation error for display_name over 150 chars")
	}
}

func TestCreateDashboardRequest_AcceptsAtMaxDisplayName(t *testing.T) {
	req := dashboardsv1.DashboardsServiceCreateRequest_builder{
		DisplayName: proto.String(strings.Repeat("a", 150)),
	}.Build()
	if err := protovalidate.Validate(req); err != nil {
		t.Fatalf("unexpected validation error at exactly 150 chars: %v", err)
	}
}

func TestCreateDashboardRequest_RejectsOverMaxDescription(t *testing.T) {
	req := dashboardsv1.DashboardsServiceCreateRequest_builder{
		DisplayName: proto.String("ok"),
		Description: proto.String(strings.Repeat("a", 2001)),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("expected validation error for description over 2000 chars")
	}
}

// ----- DashboardsServiceUpdateRequest validation (T7) ---------

func TestUpdateRequest_RejectsMissingID(t *testing.T) {
	req := dashboardsv1.DashboardsServiceUpdateRequest_builder{
		DisplayName: proto.String("renamed"),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("expected validation error for missing id")
	}
}

func TestUpdateRequest_RejectsMissingDisplayName(t *testing.T) {
	req := dashboardsv1.DashboardsServiceUpdateRequest_builder{
		Id: proto.String("dash_123"),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("expected validation error for missing display_name")
	}
}

func TestUpdateRequest_RejectsOverMaxDisplayName(t *testing.T) {
	req := dashboardsv1.DashboardsServiceUpdateRequest_builder{
		Id:          proto.String("dash_123"),
		DisplayName: proto.String(strings.Repeat("a", 151)),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("expected validation error for display_name over 150 chars")
	}
}

func TestUpdateRequest_RejectsOverMaxDescription(t *testing.T) {
	req := dashboardsv1.DashboardsServiceUpdateRequest_builder{
		Id:          proto.String("dash_123"),
		DisplayName: proto.String("ok"),
		Description: proto.String(strings.Repeat("a", 2001)),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("expected validation error for description over 2000 chars")
	}
}

func TestUpdateRequest_SharePassword(t *testing.T) {
	for password, ok := range map[string]bool{
		"":                           true, // takes it away
		"12345":                      false,
		"123456":                     true,
		strings.Repeat("\u00e9", 5):  false, // 10 bytes, but 5 characters
		strings.Repeat("\u00e9", 36): true,
		strings.Repeat("\u00e9", 37): false,
		strings.Repeat("p", 72):      true,
		strings.Repeat("p", 73):      false,
	} {
		err := protovalidate.Validate(dashboardsv1.DashboardsServiceUpdateRequest_builder{
			Id: proto.String("dash"), DisplayName: proto.String("Board"), SharePassword: &password,
		}.Build())
		if (err == nil) != ok {
			t.Errorf("%q, %d bytes: %v, want it accepted: %t", password, len(password), err, ok)
		}
	}
}

func TestQueryDashboardRequest_AcceptsOverrides(t *testing.T) {
	req := dashboardsv1.DashboardsServiceQueryDashboardRequest_builder{
		DashboardId: proto.String("dash_123"),
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(time.Now().Add(-24 * time.Hour)),
			To:   timestamppb.New(time.Now()),
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
	if err := protovalidate.Validate(req); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
}

func TestQueryDashboardRequest_RejectsMissingDashboardID(t *testing.T) {
	req := &dashboardsv1.DashboardsServiceQueryDashboardRequest{}
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("expected validation error for missing dashboard_id")
	}
}

func TestRenderedTile_InsightRequiresOutcome(t *testing.T) {
	insightTile := dashboardsv1.DashboardTile_builder{
		Insight: dashboardsv1.InsightTileContent_builder{Spec: validSpec()}.Build(),
	}.Build()
	// Insight rendered tile with no outcome violates rendered_tile.insight_requires_outcome.
	if err := protovalidate.Validate(dashboardsv1.RenderedTile_builder{Tile: insightTile}.Build()); err == nil {
		t.Fatal("expected validation error for insight rendered tile with no outcome")
	}
	// With an error_message it passes.
	withErr := dashboardsv1.RenderedTile_builder{
		Tile:         insightTile,
		ErrorMessage: proto.String("query failed"),
	}.Build()
	if err := protovalidate.Validate(withErr); err != nil {
		t.Fatalf("unexpected validation error for insight tile with error_message: %v", err)
	}
	// A markdown rendered tile with no outcome is valid.
	markdownTile := dashboardsv1.RenderedTile_builder{
		Tile: dashboardsv1.DashboardTile_builder{
			Markdown: dashboardsv1.MarkdownTileContent_builder{Body: proto.String("x")}.Build(),
		}.Build(),
	}.Build()
	if err := protovalidate.Validate(markdownTile); err != nil {
		t.Fatalf("unexpected validation error for markdown rendered tile with no outcome: %v", err)
	}
}

func TestRenderedTile_UnreadableRequiresError(t *testing.T) {
	msg := dashboardsv1.RenderedTile_builder{
		Tile: dashboardsv1.DashboardTile_builder{Unreadable: &dashboardsv1.UnreadableTileContent{}}.Build(),
	}.Build()
	if err := protovalidate.Validate(msg); !violatesRule(err, "rendered_tile.unreadable_requires_error") {
		t.Errorf("no outcome: err = %v, want rendered_tile.unreadable_requires_error", err)
	}
	msg.SetResult(&insightsv1.QueryResponse{})
	if err := protovalidate.Validate(msg); !violatesRule(err, "rendered_tile.unreadable_requires_error") {
		t.Errorf("a result: err = %v, want rendered_tile.unreadable_requires_error", err)
	}
	msg.SetErrorMessage("can't be shown")
	if err := protovalidate.Validate(msg); err != nil {
		t.Errorf("an error_message: %v", err)
	}
}

func validSpec() *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{
			insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()}.Build(),
		},
	}.Build()
}

// ----- Upsert request & DashboardTileInput validation -------------------
//
// These cases pin Upsert request validation at the proto level: protovalidate
// alone rejects the bad shapes before they ever reach the handler.

func validTileInput() *dashboardsv1.DashboardTileInput {
	return dashboardsv1.DashboardTileInput_builder{
		DisplayName: proto.String("ok"),
		Markdown:    dashboardsv1.MarkdownTileContent_builder{Body: proto.String("body")}.Build(),
	}.Build()
}

// A tile without content is refused, never read as "keep what is stored": a server drops
// content of a kind it doesn't know, so it would lose a newer app's change and report it saved.
func TestDashboardTileInput_UnreadableSaysSoAndHasAnID(t *testing.T) {
	stored := dashboardsv1.DashboardTileInput_builder{Id: proto.String("tile"), Unreadable: &dashboardsv1.UnreadableTileContent{}}.Build()
	if err := protovalidate.Validate(stored); err != nil {
		t.Errorf("a stored tile: %v", err)
	}
	for _, id := range []*string{nil, proto.String("")} {
		in := dashboardsv1.DashboardTileInput_builder{Id: id, Unreadable: &dashboardsv1.UnreadableTileContent{}}.Build()
		if err := protovalidate.Validate(in); !violatesRule(err, "dashboard_tile_input.unreadable_needs_id") {
			t.Errorf("a new tile: err = %v, want dashboard_tile_input.unreadable_needs_id", err)
		}
	}
	if err := protovalidate.Validate(dashboardsv1.DashboardTileInput_builder{Id: proto.String("tile")}.Build()); err == nil {
		t.Error("a stored tile without content was accepted")
	}
}

func TestUpsertRequest_AcceptsValidPayload(t *testing.T) {
	req := dashboardsv1.DashboardsServiceUpsertRequest_builder{
		Id:          proto.String("dash_123"),
		DisplayName: proto.String("Board"),
		Tiles:       []*dashboardsv1.DashboardTileInput{validTileInput()},
	}.Build()
	if err := protovalidate.Validate(req); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
}

func TestUpsertRequest_RejectsMissingID(t *testing.T) {
	req := dashboardsv1.DashboardsServiceUpsertRequest_builder{
		DisplayName: proto.String("Board"),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("expected validation error for missing id")
	}
}

func TestUpsertRequest_RejectsMissingDisplayName(t *testing.T) {
	req := dashboardsv1.DashboardsServiceUpsertRequest_builder{
		Id: proto.String("dash_123"),
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("expected validation error for missing display_name")
	}
}

func TestUpsertRequest_RejectsOverMaxTiles(t *testing.T) {
	tiles := make([]*dashboardsv1.DashboardTileInput, 101)
	for i := range tiles {
		tiles[i] = validTileInput()
	}
	req := dashboardsv1.DashboardsServiceUpsertRequest_builder{
		Id:          proto.String("dash_123"),
		DisplayName: proto.String("Board"),
		Tiles:       tiles,
	}.Build()
	if err := protovalidate.Validate(req); err == nil {
		t.Fatal("expected validation error for 101 tiles")
	}
}

func TestDashboardTileInput_RejectsOverMaxThresholds(t *testing.T) {
	tile := validTileInput()
	tile.SetThresholds(make([]*dashboardsv1.ThresholdRule, 6))
	for i := range tile.GetThresholds() {
		tile.GetThresholds()[i] = dashboardsv1.ThresholdRule_builder{
			Operator: dashboardsv1.ThresholdRule_OPERATOR_GT.Enum(),
			Value:    proto.Float64(float64(i)),
			Tone:     dashboardsv1.ThresholdRule_TONE_GOOD.Enum(),
		}.Build()
	}
	if err := protovalidate.Validate(tile); err == nil {
		t.Fatal("expected validation error for 6 thresholds (max 5)")
	}
}

func TestDashboardTileInput_AcceptsMaxThresholds(t *testing.T) {
	tile := validTileInput()
	tile.SetThresholds(make([]*dashboardsv1.ThresholdRule, 5))
	for i := range tile.GetThresholds() {
		tile.GetThresholds()[i] = dashboardsv1.ThresholdRule_builder{
			Operator: dashboardsv1.ThresholdRule_OPERATOR_GTE.Enum(),
			Value:    proto.Float64(float64(i)),
			Tone:     dashboardsv1.ThresholdRule_TONE_NEUTRAL.Enum(),
		}.Build()
	}
	if err := protovalidate.Validate(tile); err != nil {
		t.Fatalf("unexpected validation error at max threshold count: %v", err)
	}
}

func TestThresholdRule_RejectsUndefinedOperator(t *testing.T) {
	rule := dashboardsv1.ThresholdRule_builder{
		Operator: dashboardsv1.ThresholdRule_Operator(99).Enum(),
		Value:    proto.Float64(1),
		Tone:     dashboardsv1.ThresholdRule_TONE_GOOD.Enum(),
	}.Build()
	if err := protovalidate.Validate(rule); err == nil {
		t.Fatal("expected validation error for undefined operator")
	}
}

func TestThresholdRule_RejectsUndefinedTone(t *testing.T) {
	rule := dashboardsv1.ThresholdRule_builder{
		Operator: dashboardsv1.ThresholdRule_OPERATOR_LT.Enum(),
		Value:    proto.Float64(1),
		Tone:     dashboardsv1.ThresholdRule_Tone(99).Enum(),
	}.Build()
	if err := protovalidate.Validate(rule); err == nil {
		t.Fatal("expected validation error for undefined tone")
	}
}

func TestTileHeader_RejectsDisallowedAccentColor(t *testing.T) {
	tile := validTileInput()
	tile.SetHeader(dashboardsv1.TileHeader_builder{AccentColor: proto.String("neon")}.Build())
	if err := protovalidate.Validate(tile); err == nil {
		t.Fatal("expected validation error for accent_color = neon")
	}
}

func TestTileHeader_AcceptsAllowedAccentColors(t *testing.T) {
	allowed := []string{"", "blue", "green", "red", "amber", "purple", "gray"}
	for _, color := range allowed {
		t.Run(color, func(t *testing.T) {
			tile := validTileInput()
			tile.SetHeader(dashboardsv1.TileHeader_builder{AccentColor: proto.String(color)}.Build())
			if err := protovalidate.Validate(tile); err != nil {
				t.Fatalf("unexpected validation error for accent_color = %q: %v", color, err)
			}
		})
	}
}

func TestTileHeader_RejectsOverlongIcon(t *testing.T) {
	tile := validTileInput()
	// 9 bytes, one over the max_len = 8 cap.
	tile.SetHeader(dashboardsv1.TileHeader_builder{Icon: proto.String(strings.Repeat("a", 9))}.Build())
	if err := protovalidate.Validate(tile); err == nil {
		t.Fatal("expected validation error for 9-byte icon")
	}
}

func TestComparePeriod_RejectsUndefined(t *testing.T) {
	tile := validTileInput()
	tile.SetCompare(dashboardsv1.ComparePeriod(99))
	if err := protovalidate.Validate(tile); err == nil {
		t.Fatal("expected validation error for undefined compare period")
	}
}

func TestVisualizationOptions_RejectsUndefinedYAxisFormat(t *testing.T) {
	tile := validTileInput()
	tile.SetVisualization(dashboardsv1.VisualizationOptions_builder{
		YAxisFormat: dashboardsv1.VisualizationOptions_YAxisFormat(99).Enum(),
	}.Build())
	if err := protovalidate.Validate(tile); err == nil {
		t.Fatal("expected validation error for undefined y_axis_format")
	}
}

func TestVisualizationOptions_DecimalsAndAffixes(t *testing.T) {
	cases := []struct {
		name string
		opts *dashboardsv1.VisualizationOptions
		ok   bool
	}{
		{"zero decimals", dashboardsv1.VisualizationOptions_builder{Decimals: proto.Int32(0)}.Build(), true},
		{"eight decimals", dashboardsv1.VisualizationOptions_builder{Decimals: proto.Int32(8)}.Build(), true},
		{"nine decimals", dashboardsv1.VisualizationOptions_builder{Decimals: proto.Int32(9)}.Build(), false},
		{"negative decimals", dashboardsv1.VisualizationOptions_builder{Decimals: proto.Int32(-1)}.Build(), false},
		{"affixes at the cap", dashboardsv1.VisualizationOptions_builder{Prefix: proto.String("~"), Suffix: proto.String(" users/12ch")}.Build(), true},
		{"suffix past the cap", dashboardsv1.VisualizationOptions_builder{Suffix: proto.String(" requests/sec")}.Build(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tile := validTileInput()
			tile.SetVisualization(tc.opts)
			err := protovalidate.Validate(tile)
			if (err == nil) != tc.ok {
				t.Fatalf("ok = %v, err = %v", tc.ok, err)
			}
		})
	}
}

func TestVisualizationOptions_Analysis(t *testing.T) {
	goal := func(value float64, label string) *dashboardsv1.GoalLine {
		return dashboardsv1.GoalLine_builder{Value: proto.Float64(value), Label: proto.String(label)}.Build()
	}
	goals := func(n int) []*dashboardsv1.GoalLine {
		return slices.Repeat([]*dashboardsv1.GoalLine{goal(100, "")}, n)
	}
	cases := []struct {
		name string
		opts *dashboardsv1.VisualizationOptions
		ok   bool
	}{
		{"shortest window", dashboardsv1.VisualizationOptions_builder{RollingWindow: proto.Int32(2)}.Build(), true},
		{"longest window", dashboardsv1.VisualizationOptions_builder{RollingWindow: proto.Int32(90)}.Build(), true},
		{"window of one bucket", dashboardsv1.VisualizationOptions_builder{RollingWindow: proto.Int32(1)}.Build(), false},
		{"window of no buckets", dashboardsv1.VisualizationOptions_builder{RollingWindow: proto.Int32(0)}.Build(), false},
		{"window past the cap", dashboardsv1.VisualizationOptions_builder{RollingWindow: proto.Int32(91)}.Build(), false},
		{"running total", dashboardsv1.VisualizationOptions_builder{RunningTotal: proto.Bool(true)}.Build(), true},
		{"running total of a rolling average", dashboardsv1.VisualizationOptions_builder{RunningTotal: proto.Bool(true), RollingWindow: proto.Int32(7)}.Build(), false},
		{"rolling average with the running total off", dashboardsv1.VisualizationOptions_builder{RunningTotal: proto.Bool(false), RollingWindow: proto.Int32(7)}.Build(), true},
		{"five goals", dashboardsv1.VisualizationOptions_builder{GoalLines: goals(5)}.Build(), true},
		{"six goals", dashboardsv1.VisualizationOptions_builder{GoalLines: goals(6)}.Build(), false},
		{"goal at zero", dashboardsv1.VisualizationOptions_builder{GoalLines: []*dashboardsv1.GoalLine{goal(0, "Break even")}}.Build(), true},
		{"goal with no value", dashboardsv1.VisualizationOptions_builder{GoalLines: []*dashboardsv1.GoalLine{dashboardsv1.GoalLine_builder{Label: proto.String("Target")}.Build()}}.Build(), false},
		{"goal at infinity", dashboardsv1.VisualizationOptions_builder{GoalLines: []*dashboardsv1.GoalLine{goal(math.Inf(1), "")}}.Build(), false},
		{"label at the cap", dashboardsv1.VisualizationOptions_builder{GoalLines: []*dashboardsv1.GoalLine{goal(1, strings.Repeat("a", 40))}}.Build(), true},
		{"label past the cap", dashboardsv1.VisualizationOptions_builder{GoalLines: []*dashboardsv1.GoalLine{goal(1, strings.Repeat("a", 41))}}.Build(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tile := validTileInput()
			tile.SetVisualization(tc.opts)
			err := protovalidate.Validate(tile)
			if (err == nil) != tc.ok {
				t.Fatalf("ok = %v, err = %v", tc.ok, err)
			}
		})
	}
}

// ----- Session stats can't be stored in a tile ----------------------------

func violatesRule(err error, ruleID string) bool {
	var ve *protovalidate.ValidationError
	if !errors.As(err, &ve) {
		return false
	}
	for _, v := range ve.Violations {
		if v.Proto.GetRuleId() == ruleID {
			return true
		}
	}
	return false
}

func sessionStatsSpec() *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS.Enum(),
		Session: insightsv1.SessionQuery_builder{
			Metrics: []insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_SESSIONS},
		}.Build(),
	}.Build()
}

func TestInsightTileContent_RejectsSessionStats(t *testing.T) {
	err := protovalidate.Validate(dashboardsv1.InsightTileContent_builder{Spec: sessionStatsSpec()}.Build())
	if !violatesRule(err, "insight_tile.no_session_stats") {
		t.Fatalf("expected insight_tile.no_session_stats, got %v", err)
	}
}

func TestInsightTileContent_RejectsUsualRange(t *testing.T) {
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
		}.Build()},
	}.Build()
	err := protovalidate.Validate(dashboardsv1.InsightTileContent_builder{Spec: spec}.Build())
	if !violatesRule(err, "insight_tile.no_usual_range") {
		t.Fatalf("expected insight_tile.no_usual_range, got %v", err)
	}
}

// A page that doesn't know after and before drops them as it reads a tile, and saves the board without them.
func TestInsightTileContent_TakesNoUserFlowAtAnEvent(t *testing.T) {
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
			spec := insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(), UserFlow: tc.flow}.Build()
			err := protovalidate.Validate(dashboardsv1.InsightTileContent_builder{Spec: spec}.Build())
			if (err != nil) != tc.refused || err != nil && !violatesRule(err, "insight_tile.user_flow_drawable") {
				t.Errorf("got %v, want it refused: %t", err, tc.refused)
			}
		})
	}
}

func TestInsightTileContent_AcceptsHowOftenAndWeekdayHour(t *testing.T) {
	for _, insightType := range []insightsv1.InsightType{insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN, insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR} {
		spec := insightsv1.InsightQuerySpec_builder{
			InsightType: insightType.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
			}.Build()},
		}.Build()
		if err := protovalidate.Validate(dashboardsv1.InsightTileContent_builder{Spec: spec}.Build()); err != nil {
			t.Errorf("%s: %v", insightType, err)
		}
	}
}

func TestInsightTileContent_RejectsSessionMetricsOnTrends(t *testing.T) {
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Session: insightsv1.SessionQuery_builder{
			Metric:  insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum(),
			Metrics: []insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE},
		}.Build(),
	}.Build()
	err := protovalidate.Validate(dashboardsv1.InsightTileContent_builder{Spec: spec}.Build())
	if !violatesRule(err, "insight_query_spec.session_metrics_only_for_session_stats") {
		t.Fatalf("expected insight_query_spec.session_metrics_only_for_session_stats, got %v", err)
	}
}

// An upsert carrying a session stats tile is refused by request validation, so
// it never reaches the handler or the tile's Encode.
func TestUpsertRequest_RejectsSessionStatsTile(t *testing.T) {
	req := dashboardsv1.DashboardsServiceUpsertRequest_builder{
		Id:          proto.String("dash_123"),
		DisplayName: proto.String("Board"),
		Tiles: []*dashboardsv1.DashboardTileInput{dashboardsv1.DashboardTileInput_builder{
			DisplayName: proto.String("Stats"),
			Insight:     dashboardsv1.InsightTileContent_builder{Spec: sessionStatsSpec()}.Build(),
		}.Build()},
	}.Build()
	if err := protovalidate.Validate(req); !violatesRule(err, "insight_tile.no_session_stats") {
		t.Fatalf("expected insight_tile.no_session_stats, got %v", err)
	}
}
