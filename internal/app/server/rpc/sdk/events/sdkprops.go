package events

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/pug-sh/pug/internal/autoprop"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/sdkname"
)

var sdkLibCounter metric.Int64Counter

func init() {
	meter := otel.Meter("github.com/pug-sh/pug/internal/app/server/rpc/sdk/events")
	sdkLibCounter, _ = meter.Int64Counter(
		"events.sdk_lib_total",
		metric.WithDescription("Published events by the SDK their $lib names: a published SDK's name, other for any other value, none when the event has none. legacy=true marks an event whose $lib arrived under the SDK's old name, such as pug-go, and was stored under the current one."),
	)
}

// sdkKeys are the auto-properties every pug SDK sets on every event.
var sdkKeys = [...]string{autoprop.PropLib, autoprop.PropSDKVersion}

// normalizeSDK keeps $lib and $sdkVersion strings: a value sent in another slot
// that has a string form becomes that string, so each key keeps one type in the
// filter picker. A value with no string form stays as sent. A $lib that names
// an SDK by its old name, such as pug-go, becomes the current one (sdkname.Lib),
// and the events renamed so are returned for the counter. Nothing here drops an
// event: both keys describe the sender, and nothing in pug decides anything
// from them.
func normalizeSDK(events []*eventsv1.Event) (renamed map[*eventsv1.Event]bool) {
	for _, e := range events {
		props := e.GetAutoProperties()
		for _, key := range sdkKeys {
			pv, ok := props[key]
			if !ok || pv.HasStringValue() {
				continue
			}
			if s, ok := autoprop.String(pv); ok {
				props[key] = stringValue(s)
			}
		}
		pv, ok := props[autoprop.PropLib]
		if !ok || !pv.HasStringValue() {
			continue
		}
		if lib := sdkname.Lib(pv.GetStringValue()); lib != pv.GetStringValue() {
			props[autoprop.PropLib] = stringValue(lib)
			if renamed == nil {
				renamed = make(map[*eventsv1.Event]bool)
			}
			renamed[e] = true
		}
	}
	return renamed
}

// sdkLibSeries is one series of events.sdk_lib_total within a project.
type sdkLibSeries struct {
	lib    string
	legacy bool
}

// countSDKLibs adds published events to events.sdk_lib_total by the SDK their
// $lib names, and whether normalizeSDK renamed it. It runs after the publish,
// since a batch that fails to publish is sent again.
func countSDKLibs(ctx context.Context, projectID string, events []*eventsv1.Event, renamed map[*eventsv1.Event]bool) {
	counts := make(map[sdkLibSeries]int64, 2)
	for _, e := range events {
		counts[sdkLibSeries{lib: sdkLibLabel(e.GetAutoProperties()), legacy: renamed[e]}]++
	}
	for series, n := range counts {
		sdkLibCounter.Add(ctx, n, metric.WithAttributes(
			attribute.String("project_id", projectID),
			attribute.String("lib", series.lib),
			attribute.Bool("legacy", series.legacy),
		))
	}
}

// sdkLibLabel bounds the counter's lib attribute, since a public key can send
// any $lib: a published SDK's name, other for any other value, none for an
// event without one.
func sdkLibLabel(props map[string]*commonv1.PropertyValue) string {
	pv, ok := props[autoprop.PropLib]
	switch {
	case !ok:
		return "none"
	case sdkname.Known(pv.GetStringValue()):
		return pv.GetStringValue()
	default:
		return "other"
	}
}
