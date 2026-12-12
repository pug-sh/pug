package seed

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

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
	f := newSessionFactory()
	end := testNow
	dayStart := utcDay(end).Add(-oneDay)
	sources := map[string][]event{}

	// Every journey on every device, with and without an AI referral, so no
	// step depends on the draw.
	for _, prof := range deviceProfiles {
		journeys := append([]journeyDef{webSignupJourney}, webJourneys...)
		if isApp(prof.platform) {
			journeys = append([]journeyDef{appInstallJourney}, appJourneys...)
		}
		u := f.users[0]
		u.member = true
		u.devices = []deviceProfile{prof}
		for _, jd := range journeys {
			for _, aiShare := range []float64{0, 1} {
				sources["journeys"] = append(sources["journeys"], buildSession(&u, prof, jd, dayStart, end, f.memory(&u), aiShare)...)
			}
		}
	}
	// The backfill's own draw, which adds bot crawls and the sessions only a
	// user's history leads to, such as a trial converting.
	for range 3000 {
		sources["backfill"] = append(sources["backfill"], f.session(t.Context(), backfillFrom(end), end)...)
	}
	sources["AI visits"] = f.aiVisitsOn(t.Context(), dayStart, dayStart.Add(oneDay), 2000, everyNthUser(3))
	sources["crawler requests"] = crawlerDay("proj", dayStart, dayStart.Add(oneDay), time.Time{})

	g := NewLiveGenerator()
	for range 200 {
		live := g.LiveSession(end)
		live = append(live, g.LiveBotSession(end)...)
		live = append(live, LiveCrawlerRequest("proj", end))
		for _, e := range live {
			sources["live"] = append(sources["live"], event{
				eventID:          e.EventID,
				distinctID:       e.DistinctID,
				sessionID:        e.SessionID,
				kind:             e.Kind,
				occurTime:        e.OccurTime,
				autoProperties:   e.AutoProperties,
				customProperties: e.CustomProperties,
			})
		}
	}

	for _, name := range slices.Sorted(maps.Keys(sources)) {
		events := sources[name]
		if len(events) == 0 {
			t.Errorf("%s: no events generated", name)
			continue
		}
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
