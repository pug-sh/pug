package seed

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
)

// TestGeneratedEventsPassEventRules runs what the seed and the demo worker
// write through the rules of eventsv1.Event, which the events worker checks on
// every event it stores. Both write to ClickHouse directly, so this test is the
// only check their events get. Insights read each property key from one map on
// the strength of two of those rules: an auto property key starts with '$' and
// a custom one never does (see chq.PropertyExpr).
func TestGeneratedEventsPassEventRules(t *testing.T) {
	sources := generatedEvents(t)
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		events := sources[name]
		// One report per kind and error, so a key broken on every event
		// doesn't print thousands of lines.
		type failure struct{ kind, err string }
		reported := map[failure]bool{}
		for _, e := range events {
			err := protovalidate.Validate(asEvent(e))
			if err == nil || reported[failure{e.kind, err.Error()}] {
				continue
			}
			reported[failure{e.kind, err.Error()}] = true
			t.Errorf("%s: %s event: %v\nauto keys %v\ncustom keys %v", name, e.kind, err,
				slices.Sorted(maps.Keys(e.autoProperties)), slices.Sorted(maps.Keys(e.customProperties)))
		}
	}
}

// asEvent is e as the eventsv1.Event the events worker would check: every auto
// property in auto_properties, promoted or not, each value in the
// PropertyValue slot the seed's insert gives it.
func asEvent(e event) *eventsv1.Event {
	b := eventsv1.Event_builder{
		EventId:          proto.String(e.eventID),
		Kind:             proto.String(e.kind),
		OccurTime:        timestamppb.New(e.occurTime),
		AutoProperties:   propertyValues(e.autoProperties),
		CustomProperties: propertyValues(e.customProperties),
	}
	// An empty id is left unset, as the server leaves a crawler request's
	// session: a set session_id must be a UUID.
	if e.distinctID != "" {
		b.DistinctId = proto.String(e.distinctID)
	}
	if e.sessionID != "" {
		b.SessionId = proto.String(e.sessionID)
	}
	return b.Build()
}

// propertyValues mirrors autoAnyMapToVariantMap's typing.
func propertyValues(props map[string]any) map[string]*commonv1.PropertyValue {
	out := make(map[string]*commonv1.PropertyValue, len(props))
	for k, v := range props {
		var b commonv1.PropertyValue_builder
		switch x := v.(type) {
		case string:
			b.StringValue = proto.String(x)
		case bool:
			b.BoolValue = proto.Bool(x)
		case int:
			b.IntValue = proto.Int64(int64(x))
		case int64:
			b.IntValue = proto.Int64(x)
		case float64:
			b.DoubleValue = proto.Float64(x)
		default:
			b.StringValue = proto.String(fmt.Sprint(x))
		}
		out[k] = b.Build()
	}
	return out
}
