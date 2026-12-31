package dashboards

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"sync"

	"buf.build/go/protovalidate"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
)

// TilePayload is the canonical input for a tile write: everything stored on a
// dashboard_tiles row except identity (id) and timestamps. UpsertDashboard
// accepts this. Encode() produces the (DB columns, payload_hash) tuple.
type TilePayload struct {
	DisplayName   string
	Description   string
	Content       TileContent
	ViewMode      dashboardsv1.DashboardTileViewMode
	Compare       dashboardsv1.ComparePeriod
	Thresholds    []*dashboardsv1.ThresholdRule
	Header        *dashboardsv1.TileHeader
	Visualization *dashboardsv1.VisualizationOptions
	Position      *dashboardsv1.GridPosition
}

// EncodedTilePayload is the DB-ready projection of a TilePayload. All map and
// slice fields are non-nil so the corresponding NOT NULL jsonb / bytea columns
// receive a valid value.
type EncodedTilePayload struct {
	Kind          TileKind
	ViewMode      string
	InsightQuery  map[string]any
	MarkdownBody  pgtype.Text
	Compare       string
	Thresholds    []byte
	Header        map[string]any
	Visualization map[string]any
	Position      map[string]any
	PayloadHash   []byte
}

// Encode prepares the payload for storage: normalizes view_mode + compare,
// translates nested messages to their column-shaped forms, and computes the
// content hash that Upsert uses to short-circuit no-op writes. All errors
// come from proto marshaling; each is wrapped with the offending sub-field so
// operators can triage without re-reading the diff.
func (p TilePayload) Encode() (EncodedTilePayload, error) {
	p, _ = p.pairView()
	contentEnc, err := p.Content.Encode()
	if err != nil {
		return EncodedTilePayload{}, fmt.Errorf("encode content: %w", err)
	}
	viewMode := normalizedTileViewModeProto(contentEnc.Kind, p.ViewMode)
	compare := normalizedComparePeriod(p.Compare)

	thresholdsBytes, err := marshalThresholds(p.Thresholds)
	if err != nil {
		return EncodedTilePayload{}, fmt.Errorf("marshal thresholds: %w", err)
	}
	headerMap, err := messageToMap(p.Header)
	if err != nil {
		return EncodedTilePayload{}, fmt.Errorf("marshal header: %w", err)
	}
	visualizationMap, err := messageToMap(p.Visualization)
	if err != nil {
		return EncodedTilePayload{}, fmt.Errorf("marshal visualization: %w", err)
	}
	positionMap, err := messageToMap(p.Position)
	if err != nil {
		return EncodedTilePayload{}, fmt.Errorf("marshal position: %w", err)
	}

	hash, err := computeTilePayloadHash(p, viewMode, compare)
	if err != nil {
		return EncodedTilePayload{}, fmt.Errorf("compute payload hash: %w", err)
	}

	return EncodedTilePayload{
		Kind:          contentEnc.Kind,
		ViewMode:      viewMode.String(),
		InsightQuery:  contentEnc.InsightQuery,
		MarkdownBody:  contentEnc.MarkdownBody,
		Compare:       compare.String(),
		Thresholds:    thresholdsBytes,
		Header:        headerMap,
		Visualization: visualizationMap,
		Position:      positionMap,
		PayloadHash:   hash,
	}, nil
}

// pairView returns p with a spec that goes with its view: as pairNesting has it, and
// without include_usual_range unless the view is a line or an area, which alone draw
// one. The error is pairNesting's.
func (p TilePayload) pairView() (TilePayload, error) {
	if insight, ok := p.Content.(InsightTile); ok && insight.Spec.GetIncludeUsualRange() && !p.isLine() {
		spec := proto.CloneOf(insight.Spec)
		spec.ClearIncludeUsualRange()
		p.Content = InsightTile{Spec: spec}
	}
	return p.pairNesting()
}

// isLine reports whether p is saved as a line or an area chart.
func (p TilePayload) isLine() bool {
	view := normalizedTileViewModeProto(TileKindInsight, p.ViewMode)
	return view == dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_LINE ||
		view == dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_AREA
}

// pairNesting returns p with its spec's nest_breakdowns on if its view is the
// sunburst, and off if it is any other: a sunburst has nothing else to draw, and no
// other view draws nested totals. The error says why the spec of a sunburst can't
// have it, and p then stays as it is.
func (p TilePayload) pairNesting() (TilePayload, error) {
	insight, ok := p.Content.(InsightTile)
	sunburst := p.ViewMode == dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_SUNBURST
	if !ok || insight.Spec.GetNestBreakdowns() == sunburst {
		return p, nil
	}
	spec := proto.CloneOf(insight.Spec)
	if sunburst {
		spec.SetNestBreakdowns(true)
		if err := protovalidate.Validate(spec, protovalidate.WithFailFast()); err != nil {
			return p, err
		}
	} else {
		spec.ClearNestBreakdowns()
	}
	p.Content = InsightTile{Spec: spec}
	return p, nil
}

// checkQuery refuses an insight tile whose spec is over the size limit as Encode
// saves it, so with the nest_breakdowns that a sunburst gets, or has a formula that
// checkFormulas refuses. label names the tile.
func (p TilePayload) checkQuery(label string) error {
	p, _ = p.pairView()
	insight, ok := p.Content.(InsightTile)
	if !ok {
		return nil
	}
	if err := coreinsights.CheckSpecSize(insight.Spec); err != nil {
		return &TileQueryError{Message: fmt.Sprintf("%s: %v", label, err)}
	}
	return checkFormulas(insight.Spec, label)
}

// keepStored is what to save for a stored tile whose content the call doesn't
// change: all of row, with the name, description and position of p. A nil position
// keeps the stored one.
func keepStored(row dbread.DashboardTile, p TilePayload) (EncodedTilePayload, error) {
	enc := EncodedTilePayload{
		Kind:          TileKind(row.Kind),
		ViewMode:      row.ViewMode,
		InsightQuery:  row.InsightQuery,
		MarkdownBody:  row.MarkdownBody,
		Compare:       row.Compare,
		Thresholds:    row.Thresholds,
		Header:        row.Header,
		Visualization: row.Visualization,
		Position:      row.Position,
		PayloadHash:   row.PayloadHash, // so that an unchanged tile isn't written
	}
	var stored dashboardsv1.GridPosition
	moved := p.Position != nil && (MapToMessage(row.Position, &stored) != nil || !proto.Equal(&stored, p.Position))
	if !moved && p.DisplayName == row.DisplayName && p.Description == row.Description {
		return enc, nil
	}
	if moved {
		position, err := messageToMap(p.Position)
		if err != nil {
			return EncodedTilePayload{}, fmt.Errorf("marshal position: %w", err)
		}
		enc.Position = position
	}
	// It can't be the content's hash, as the server may not be able to read that. It
	// only has to differ from the stored one, or the update would write nothing.
	hash := sha256.Sum256(row.PayloadHash)
	enc.PayloadHash = hash[:]
	return enc, nil
}

// computeTilePayloadHash returns sha256 of the deterministic-marshaled
// DashboardTileInput built from the normalized payload. The id field is left
// empty: the hash represents content, not identity. Upsert's short-circuit
// relies on this hash being a function of the *stored* form, not the input
// form: zero-valued nested messages (header, visualization, position) collapse
// to nil. messageToMap maps both nil and &Empty{} to `{}` for storage, and the
// read path returns nil for an empty map, so a client echoing back what Get
// returned computes the same hash that was stored, preserving the no-op
// short-circuit. Hashing each nested message whole (rather than field-by-field)
// also means new sub-fields are covered automatically.
func computeTilePayloadHash(p TilePayload, viewMode dashboardsv1.DashboardTileViewMode, compare dashboardsv1.ComparePeriod) ([]byte, error) {
	header := p.Header
	if header != nil && proto.Equal(header, &dashboardsv1.TileHeader{}) {
		header = nil
	}
	visualization := p.Visualization
	if visualization != nil && proto.Equal(visualization, &dashboardsv1.VisualizationOptions{}) {
		visualization = nil
	}
	position := p.Position
	if position != nil && proto.Equal(position, &dashboardsv1.GridPosition{}) {
		position = nil
	}

	input := dashboardsv1.DashboardTileInput_builder{
		DisplayName:   proto.String(p.DisplayName),
		Description:   proto.String(p.Description),
		Position:      position,
		ViewMode:      viewMode.Enum(),
		Compare:       compare.Enum(),
		Thresholds:    p.Thresholds,
		Header:        header,
		Visualization: visualization,
	}.Build()
	switch c := p.Content.(type) {
	case InsightTile:
		input.SetInsight(dashboardsv1.InsightTileContent_builder{Spec: c.Spec}.Build())
	case MarkdownTile:
		input.SetMarkdown(dashboardsv1.MarkdownTileContent_builder{Body: proto.String(c.Body)}.Build())
	}

	bytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(input)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(bytes)
	return sum[:], nil
}

// normalizedTileViewModeProto is the view-mode normalizer used at write time.
// Markdown tiles always normalize to UNSPECIFIED; insight tiles default
// unknown / UNSPECIFIED values to LINE.
func normalizedTileViewModeProto(kind TileKind, viewMode dashboardsv1.DashboardTileViewMode) dashboardsv1.DashboardTileViewMode {
	switch kind {
	case TileKindInsight:
		switch viewMode {
		case dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_LINE,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_AREA,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_BAR_GROUPED,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_BAR_STACKED,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_TABLE,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_KPI,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_SANKEY,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_PIE,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_MAP,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_HOW_OFTEN,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_WEEKDAY_HOUR,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_SUNBURST,
			dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_NEW_AND_LOST:
			return viewMode
		default:
			return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_LINE
		}
	case TileKindMarkdown:
		return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_UNSPECIFIED
	default:
		return dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_UNSPECIFIED
	}
}

// normalizedComparePeriod defaults unknown values to UNSPECIFIED so future
// enum additions on the client can't write invalid strings to the column.
func normalizedComparePeriod(c dashboardsv1.ComparePeriod) dashboardsv1.ComparePeriod {
	switch c {
	case dashboardsv1.ComparePeriod_COMPARE_PERIOD_PRIOR:
		return c
	default:
		return dashboardsv1.ComparePeriod_COMPARE_PERIOD_UNSPECIFIED
	}
}

// ComparePeriodFromDB returns the enum for a DB-stored proto enum name,
// defaulting unknown / UNSPECIFIED back to UNSPECIFIED. Unknown non-empty names
// (proto rename, manual DB edit, or schema drift) are logged once per process
// so the silent fallback doesn't mask a deploy-time bug.
func ComparePeriodFromDB(ctx context.Context, name string) dashboardsv1.ComparePeriod {
	value, ok := dashboardsv1.ComparePeriod_value[name]
	if !ok {
		if name != "" {
			LogUnknownEnumOnce(ctx, "ComparePeriod", "dashboard_tiles.compare", name)
		}
		return dashboardsv1.ComparePeriod_COMPARE_PERIOD_UNSPECIFIED
	}
	return normalizedComparePeriod(dashboardsv1.ComparePeriod(value))
}

// unknownEnumSeen dedups schema-drift warnings: once a given (enumType, column,
// value) combination has been logged, subsequent reads of the same bad value
// stay silent for the lifetime of the process. The bad value would otherwise
// fire on every single dashboard read, flooding logs without adding signal.
var unknownEnumSeen sync.Map

// LogUnknownEnumOnce emits a single WARN per (enumType, column, value)
// combination for the lifetime of the process. Used by FromDB-style normalizers
// in this package and in the handler package when an unknown name is read from
// a DB column that should hold a proto enum name, typically the symptom of a
// proto rename / cross-deploy schema drift. ctx is threaded through to
// telemetry so the error is recorded on the originating request's span and the
// log line carries request correlation.
func LogUnknownEnumOnce(ctx context.Context, enumType, column, value string) {
	key := enumType + "|" + column + "|" + value
	if _, loaded := unknownEnumSeen.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	err := fmt.Errorf("unknown %s enum name in %s: %q", enumType, column, value)
	slog.WarnContext(ctx,
		"unknown enum name in DB (schema drift?)",
		slog.String("enum", enumType),
		slog.String("column", column),
		slog.String("value", value))
	telemetry.RecordError(ctx, err)
}

// unreadableTileSeen dedups LogUnreadableTileOnce by tile, for the same reason as
// unknownEnumSeen.
var unreadableTileSeen sync.Map

// LogUnreadableTileOnce warns that a stored tile can't be read, once per process:
// per chart kind the server doesn't know, however many tiles have it, and per tile
// for anything else.
func LogUnreadableTileOnce(ctx context.Context, tileID string, insightQuery map[string]any, err error) {
	if kind, ok := insightQuery["insightType"].(string); ok {
		if _, known := insightsv1.InsightType_value[kind]; !known {
			LogUnknownEnumOnce(ctx, "InsightType", "dashboard_tiles.insight_query", kind)
			return
		}
	}
	if _, loaded := unreadableTileSeen.LoadOrStore(tileID, struct{}{}); loaded {
		return
	}
	slog.WarnContext(ctx, "can't read a stored dashboard tile", slogx.Error(err), slog.String("tile_id", tileID))
	telemetry.RecordError(ctx, err)
}

func marshalThresholds(rules []*dashboardsv1.ThresholdRule) ([]byte, error) {
	if len(rules) == 0 {
		return []byte("[]"), nil
	}
	parts := make([]json.RawMessage, 0, len(rules))
	for _, r := range rules {
		b, err := protojson.Marshal(r)
		if err != nil {
			return nil, err
		}
		parts = append(parts, b)
	}
	return json.Marshal(parts)
}

// UnmarshalThresholds parses the stored jsonb array back into the proto
// repeated field. An empty / nil / `[]` / `null` input yields a nil slice so
// the read path matches the proto3 "absent" default.
func UnmarshalThresholds(data []byte) ([]*dashboardsv1.ThresholdRule, error) {
	if len(data) == 0 {
		return nil, nil
	}
	s := string(data)
	if s == "[]" || s == "null" {
		return nil, nil
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	opts := protojson.UnmarshalOptions{DiscardUnknown: true}
	out := make([]*dashboardsv1.ThresholdRule, 0, len(raw))
	for _, item := range raw {
		var r dashboardsv1.ThresholdRule
		if err := opts.Unmarshal(item, &r); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, nil
}

// messageToMap protojson-marshals msg, then unmarshals as map[string]any so
// the resulting value can be stored in a jsonb column via sqlc's default
// mapping. Nil input (or a typed-nil pointer wrapped in the interface) maps
// to an empty map: every NOT NULL jsonb column needs a non-nil value.
func messageToMap(msg proto.Message) (map[string]any, error) {
	if msg == nil {
		return map[string]any{}, nil
	}
	if v := reflect.ValueOf(msg); v.Kind() == reflect.Pointer && v.IsNil() {
		return map[string]any{}, nil
	}
	data, err := protojson.Marshal(msg)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// MapToMessage is the inverse of messageToMap. dst must be a non-nil pointer
// to a proto message; an empty map leaves dst at its zero value.
func MapToMessage(data map[string]any, dst proto.Message) error {
	if len(data) == 0 {
		return nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(raw, dst)
}

// MapStoredMessage decodes a stored jsonb message column into dst like
// MapToMessage, but additionally surfaces schema drift: when a non-empty stored
// map decodes to a zero-valued message (every key was discarded as unknown,
// the symptom of a proto field rename or cross-deploy drift on a message
// column), it logs once per column. Decode uses DiscardUnknown, so without this
// such drift would silently zero the field on read; this is the message-column
// analog of LogUnknownEnumOnce for enum columns.
func MapStoredMessage(ctx context.Context, column string, data map[string]any, dst proto.Message) error {
	if err := MapToMessage(data, dst); err != nil {
		return err
	}
	if len(data) > 0 && proto.Equal(dst, dst.ProtoReflect().New().Interface()) {
		logEmptyMessageDecodeOnce(ctx, column)
	}
	return nil
}

// emptyDecodeSeen dedups MapStoredMessage's drift warning so a drifted column
// doesn't fire on every dashboard read for the process lifetime. Same
// rationale as unknownEnumSeen.
var emptyDecodeSeen sync.Map

func logEmptyMessageDecodeOnce(ctx context.Context, column string) {
	if _, loaded := emptyDecodeSeen.LoadOrStore(column, struct{}{}); loaded {
		return
	}
	err := fmt.Errorf("stored jsonb message in %s decoded to empty (all keys unknown)", column)
	slog.WarnContext(ctx, "stored jsonb message decoded to empty (schema drift?)",
		slog.String("column", column))
	telemetry.RecordError(ctx, err)
}
