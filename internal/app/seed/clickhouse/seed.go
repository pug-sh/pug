package seed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/pug-sh/pug/internal/autoprop"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

// nonFiniteWarned rate-limits the non-finite-float warning to one log per
// property key so a future generator formula that starts emitting NaN/Inf
// surfaces without flooding the insert path.
var nonFiniteWarned sync.Map

// autoAnyMapToVariantMap wraps a map[string]any into the chcol.Variant map
// shape the clickhouse-go driver expects for Map(String, Variant(...)) columns.
// Type-routing is by Go static type. String values for $-prefixed auto-property
// keys are routed through autoprop.Variant for typed inference; custom keys
// fall through to the String slot.
func autoAnyMapToVariantMap(ctx context.Context, projectID string, props map[string]any) map[string]chcol.Variant {
	if len(props) == 0 {
		return nil
	}
	out := make(map[string]chcol.Variant, len(props))
	for k, v := range props {
		switch x := v.(type) {
		case string:
			out[k] = autoprop.Variant(ctx, projectID, k, x)
		case bool:
			out[k] = chcol.NewVariantWithType(x, "Bool")
		case int:
			out[k] = chcol.NewVariantWithType(int64(x), "Int64")
		case int64:
			out[k] = chcol.NewVariantWithType(x, "Int64")
		case float64:
			// ClickHouse Float64 carries nan/inf natively, so keep the Float64
			// slot: coercing to String would flip the column type per-value. No
			// current generator formula produces a non-finite float; warn once
			// per key so a future one that does surfaces instead of silently
			// storing nan.
			if math.IsNaN(x) || math.IsInf(x, 0) {
				if _, seen := nonFiniteWarned.LoadOrStore(k, struct{}{}); !seen {
					slog.WarnContext(ctx, "non-finite demo property",
						slog.String("key", k), slog.String("value", fmt.Sprint(x)))
				}
			}
			out[k] = chcol.NewVariantWithType(x, "Float64")
		default:
			out[k] = chcol.NewVariantWithType(fmt.Sprint(x), "String")
		}
	}
	return out
}

// liveEventArgs is e as one EventsInsertStmt row.
func liveEventArgs(ctx context.Context, projectID string, e LiveEvent) []any {
	promoted, restAuto := chq.SplitPromotedAutoAnyProperties(e.Kind, e.AutoProperties)
	args := []any{
		e.EventID,
		projectID,
		e.DistinctID,
		e.Kind,
		autoAnyMapToVariantMap(ctx, projectID, restAuto),
		autoAnyMapToVariantMap(ctx, projectID, e.CustomProperties),
	}
	args = append(args, promoted.AppendArgs()...)
	return append(args, e.OccurTime, e.SessionID)
}

// LiveProfile is one state of somebody's profile.
type LiveProfile struct {
	ID         string
	ExternalID string
	Properties map[string]any
	CreateTime time.Time
	UpdateTime time.Time
}

// profileArgs is p as one ProfilesInsertStmt row.
func profileArgs(projectID string, p LiveProfile) ([]any, error) {
	properties, err := json.Marshal(p.Properties)
	if err != nil {
		return nil, fmt.Errorf("marshal properties: %w", err)
	}
	return []any{p.ID, projectID, p.ExternalID, string(properties), uint8(0), p.CreateTime, p.UpdateTime}, nil
}
