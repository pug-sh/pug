// Package autoprop provides server-controlled typed enrichment for
// auto-property values. Maps each known auto-property key to its expected
// typed PropertyValue / Variant slot (bot scores to Int64, lat/long to
// Float64, verified-bot/mobile/bot to Bool) so downstream Variant columns get
// correctly-typed slots and the dashboard's filter UI surfaces the right
// type per property.
//
// When a known typed key receives a value that fails the typed parse,
// PropertyValue and Variant fall back to the String slot AND emit
// events.property_dropped_total{stage="enrichment", reason="parse_failed"}
// against the supplied ctx so the rate is observable. The OTel default
// meter is a no-op when no exporter is wired, so non-production callers
// (CSV/seed playback, tests) can pass context.Background().
package autoprop

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/geo"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	PropBotScore     = "$bot_score"
	PropVerifiedBot  = "$verified_bot"
	PropScreenWidth  = "$screenWidth"
	PropScreenHeight = "$screenHeight"
	PropMobile       = "$mobile"
	PropPlatform     = "$platform"
	PropDeviceModel  = "$deviceModel"
	// Sent by every pug SDK; see docs/architecture/ingestion.md.
	PropLib        = "$lib"
	PropSDKVersion = "$sdkVersion"
	// Server-only: enrichBot strips client-sent values before tagging.
	PropBot       = "$bot"
	PropBotReason = "$bot_reason"
	// Server-only too: set on crawler_request events, and by enrichBot on a known
	// crawler's web events. enrichBot strips every client key with the prefix.
	PropCrawlerPrefix   = "$crawler_"
	PropCrawlerCompany  = PropCrawlerPrefix + "company"
	PropCrawlerCategory = PropCrawlerPrefix + "category"
	PropCrawlerVerified = PropCrawlerPrefix + "verified"
	// The status code the site answered a crawler request with.
	PropStatusCode = "$status_code"
	// Whether the event can come while the person isn't there: true or false, as its
	// sender says. Without it the event's kind decides (wellknown.Passive).
	PropPassive = "$passive"
)

// PlatformWeb is the $platform every browser SDK sends; native and server SDKs
// send their OS name or "server".
const PlatformWeb = "web"

// Lat/long key strings are owned by the geo package. Re-exporting them here
// (instead of redefining) keeps a single source of truth so a rename in geo
// can't silently fall through to autoprop's String default.
const (
	PropLatitude  = geo.PropLatitude
	PropLongitude = geo.PropLongitude
)

var propertyDroppedCounter metric.Int64Counter

func init() {
	meter := otel.Meter("github.com/pug-sh/pug/internal/autoprop")
	propertyDroppedCounter, _ = meter.Int64Counter(
		"events.property_dropped_total",
		metric.WithDescription("Per-property enrichment failures. stage=enrichment, reason=parse_failed when a known typed key's value couldn't be parsed and was coerced to a String slot."),
	)
}

// PropertyValue returns the typed PropertyValue for a known auto-property
// key, or a StringValue fallback. When a known typed key's value fails the
// expected parse, records events.property_dropped_total{reason="parse_failed"}
// against the supplied ctx. It sets the value with a setter rather than a
// builder because ingestion calls it for every auto-property of every event,
// and a builder costs one more allocation.
func PropertyValue(ctx context.Context, projectID, key, value string) *commonv1.PropertyValue {
	pv := &commonv1.PropertyValue{}
	switch key {
	case PropVerifiedBot, PropMobile, PropBot:
		if b, err := strconv.ParseBool(value); err == nil {
			pv.SetBoolValue(b)
			return pv
		}
		recordParseFailed(ctx, projectID, key, value)
	case PropBotScore, PropScreenWidth, PropScreenHeight:
		if n, err := strconv.ParseInt(value, 10, 64); err == nil {
			pv.SetIntValue(n)
			return pv
		}
		recordParseFailed(ctx, projectID, key, value)
	case PropLatitude, PropLongitude:
		if f, err := strconv.ParseFloat(value, 64); err == nil {
			pv.SetDoubleValue(f)
			return pv
		}
		recordParseFailed(ctx, projectID, key, value)
	}

	pv.SetStringValue(value)
	return pv
}

// String renders a PropertyValue as the string the promotion layer stores
// (clickhouse.SplitPromotedAutoProperties) and the ingest enrichers derive
// from (attribution.Derive). Reports false when the value is absent or holds
// no slot. It is the inverse direction of PropertyValue and lives beside it
// for the same reason: two copies would drift silently, and these two callers
// must not disagree: the SDK handler derives $channel/$pathname from this
// string while the storage layer files that same value into a promoted
// column, so a divergence would mean a row whose derived columns describe a
// value the row does not contain.
func String(pv *commonv1.PropertyValue) (string, bool) {
	switch {
	case pv.HasStringValue():
		return pv.GetStringValue(), true
	case pv.HasIntValue():
		return strconv.FormatInt(pv.GetIntValue(), 10), true
	case pv.HasDoubleValue():
		return strconv.FormatFloat(pv.GetDoubleValue(), 'g', -1, 64), true
	case pv.HasBoolValue():
		return strconv.FormatBool(pv.GetBoolValue()), true
	default:
		return "", false
	}
}

// Variant returns the chcol.Variant slot for a known auto-property key.
// Delegates to PropertyValue so the key-to-type mapping has a single source of
// truth, then maps the resulting oneof case to a Variant slot.
func Variant(ctx context.Context, projectID, key, value string) chcol.Variant {
	pv := PropertyValue(ctx, projectID, key, value)
	switch {
	case pv.HasIntValue():
		return chcol.NewVariantWithType(pv.GetIntValue(), "Int64")
	case pv.HasDoubleValue():
		return chcol.NewVariantWithType(pv.GetDoubleValue(), "Float64")
	case pv.HasBoolValue():
		return chcol.NewVariantWithType(pv.GetBoolValue(), "Bool")
	case pv.HasStringValue():
		return chcol.NewVariantWithType(pv.GetStringValue(), "String")
	}
	return chcol.NewVariantWithType(value, "String")
}

func recordParseFailed(ctx context.Context, projectID, key, value string) {
	err := fmt.Errorf("autoprop: parse failed for typed key %q (value=%q), falling back to String slot", key, value)
	slog.WarnContext(ctx, "autoprop: typed key parse failed, coercing to String",
		slogx.Error(err),
		slog.String("project_id", projectID),
		slog.String("property_key", key))
	telemetry.RecordError(ctx, err)
	propertyDroppedCounter.Add(ctx, 1, metric.WithAttributes(
		attribute.String("project_id", projectID),
		attribute.String("stage", "enrichment"),
		attribute.String("reason", "parse_failed"),
	))
}
