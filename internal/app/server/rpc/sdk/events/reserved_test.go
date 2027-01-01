package events

import (
	"maps"
	"slices"
	"testing"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	coreevents "github.com/pug-sh/pug/internal/core/events"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// A name that starts with '$' is pug's own, and none of them costs the event. Whoever sends events without an SDK can put
// $passive among their own properties.
func TestBatchCreateKeepsEventsWithReservedNames(t *testing.T) {
	type props = map[string]*commonv1.PropertyValue
	passive, active := boolValue(true), boolValue(false)

	for _, tt := range []struct {
		name         string
		auto, custom props
		mark         *commonv1.PropertyValue // the $passive that is stored in auto_properties
		own          []string                // the names that are stored in custom_properties
		leftOut      int64
	}{
		{name: "passive", custom: props{"$passive": passive, "plan": propValue("pro")}, mark: passive, own: []string{"plan"}},
		{name: "active", custom: props{"$passive": active}, mark: active},
		{name: "where SDKs put it", auto: props{"$passive": passive}, mark: passive},
		{name: "both", auto: props{"$passive": active}, custom: props{"$passive": passive}, mark: active, leftOut: 1},
		{name: "text", custom: props{"$passive": propValue("true")}, leftOut: 1},
		{name: "text where SDKs put it", auto: props{"$passive": propValue("true")}, leftOut: 1},
		{name: "text there, and right among the own", auto: props{"$passive": propValue("no")}, custom: props{"$passive": passive}, mark: passive, leftOut: 1},
		{name: "no value", custom: props{"$passive": {}}, leftOut: 1},
		{name: "other names", custom: props{"$plan": propValue("pro"), "$browser": propValue("Mosaic"), "plan": propValue("free")}, own: []string{"plan"}, leftOut: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			projectID := "reserved " + tt.name
			ctx := authn.SetInfo(t.Context(), &rpc.Principal{AuthType: rpc.AuthTypePublicKey, Project: &dbread.Project{ID: projectID}})
			reader := metricReader(t)
			js := &stubJetStream{}
			s := &Server{publisher: coreevents.NewPublisher(js), geoProvider: stubProvider{}}
			e := testConsentedEvent("u1")
			e.SetAutoProperties(tt.auto)
			e.SetCustomProperties(tt.custom)

			resp, err := s.BatchCreate(ctx, connect.NewRequest(eventsv1.BatchCreateRequest_builder{Events: []*eventsv1.Event{e}}.Build()))
			if err != nil {
				t.Fatalf("BatchCreate: %v", err)
			}
			if resp.Msg.GetAccepted() != 1 || resp.Msg.GetDropped() != 0 {
				t.Fatalf("accepted %d and dropped %d: %v", resp.Msg.GetAccepted(), resp.Msg.GetDropped(), resp.Msg.GetInvalidEvents())
			}
			stored := published(t, js)[0]
			if got := stored.GetAutoProperties()["$passive"]; !proto.Equal(got, tt.mark) {
				t.Errorf("stored $passive %v, want %v", got, tt.mark)
			}
			if got := slices.Sorted(maps.Keys(stored.GetCustomProperties())); !slices.Equal(got, tt.own) {
				t.Errorf("stored the own properties %q, want %q", got, tt.own)
			}

			var rm metricdata.ResourceMetrics
			if err := reader.Collect(ctx, &rm); err != nil {
				t.Fatal(err)
			}
			if got := leftOut(rm, projectID); got != tt.leftOut {
				t.Errorf("counted %d names, want %d", got, tt.leftOut)
			}
		})
	}
}

// leftOut is how many names events.reserved_name_left_out_total counts for the project.
func leftOut(rm metricdata.ResourceMetrics, projectID string) (n int64) {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "events.reserved_name_left_out_total" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if p, _ := dp.Attributes.Value("project_id"); p.AsString() == projectID {
					n += dp.Value
				}
			}
		}
	}
	return n
}
