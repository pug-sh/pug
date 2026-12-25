package trackinghealth

import (
	"fmt"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	sharedhealthv1 "github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1"
)

const sharedProto = "proto/shared/trackinghealth/v1/tracking_health.proto"

// What a person reads on the app's page, their assistant reads too. Each field gets a value of its own, so one copied
// from the wrong field shows.
func TestEveryFieldReachesAssistants(t *testing.T) {
	details := (&healthv1.TrackingCheck{}).ProtoReflect().Descriptor().Oneofs().ByName("details")
	for i := range details.Fields().Len() {
		kind := details.Fields().Get(i)
		t.Run(string(kind.Name()), func(t *testing.T) {
			var n int64
			var fill func(protoreflect.Message)
			value := func(f protoreflect.FieldDescriptor, empty protoreflect.Value) protoreflect.Value {
				if f.Message() != nil {
					fill(empty.Message())
					return empty
				}
				n++
				of, ok := valueOf[f.Kind()]
				if !ok {
					t.Fatalf("%s is a %s: give valueOf that kind", f.FullName(), f.Kind())
				}
				return of(n)
			}
			fill = func(m protoreflect.Message) {
				for i := range m.Descriptor().Fields().Len() {
					f := m.Descriptor().Fields().Get(i)
					if f.ContainingOneof() == details && f != kind {
						continue
					}
					if f.IsList() {
						list := m.Mutable(f).List()
						list.Append(value(f, list.NewElement()))
						list.Append(value(f, list.NewElement()))
						continue
					}
					m.Set(f, value(f, m.NewField(f)))
				}
			}
			app := &healthv1.GetTrackingHealthResponse{}
			fill(app.ProtoReflect())
			if got, want := responseToRPC(app), asShared(t, app); !proto.Equal(got, want) {
				t.Errorf("assistants read\n%v\nwant\n%v", got, want)
			}
		})
	}
}

// valueOf makes the nth value of each kind of field the answer has so far.
var valueOf = map[protoreflect.Kind]func(n int64) protoreflect.Value{
	protoreflect.BoolKind:   func(int64) protoreflect.Value { return protoreflect.ValueOfBool(true) },
	protoreflect.DoubleKind: func(n int64) protoreflect.Value { return protoreflect.ValueOfFloat64(float64(n)) },
	protoreflect.EnumKind:   func(int64) protoreflect.Value { return protoreflect.ValueOfEnum(1) },
	protoreflect.Int32Kind:  func(n int64) protoreflect.Value { return protoreflect.ValueOfInt32(int32(n)) },
	protoreflect.Int64Kind:  protoreflect.ValueOfInt64,
	protoreflect.StringKind: func(n int64) protoreflect.Value { return protoreflect.ValueOfString(fmt.Sprint("text ", n)) },
}

// asShared reads the app's answer as the assistants' one, which works because both use the same names.
func asShared(t *testing.T, app *healthv1.GetTrackingHealthResponse) *sharedhealthv1.GetTrackingHealthResponse {
	t.Helper()
	b, err := protojson.Marshal(app)
	if err != nil {
		t.Fatalf("marshal the app's answer: %v", err)
	}
	shared := &sharedhealthv1.GetTrackingHealthResponse{}
	if err := protojson.Unmarshal(b, shared); err != nil {
		t.Fatalf("assistants can't read it: %v. Add it to %s, run make rpc, and set it in this package's types.go.", err, sharedProto)
	}
	return shared
}

// A field nobody set is one Pug couldn't tell, so it must not reach assistants as 0.
func TestUnsetStaysUnset(t *testing.T) {
	for _, c := range []*healthv1.TrackingCheck{
		{},
		healthv1.TrackingCheck_builder{OldBrowserSdk: healthv1.OldBrowserSdkDetails_builder{
			Versions: []*healthv1.SdkVersionCount{{}},
		}.Build()}.Build(),
		healthv1.TrackingCheck_builder{EmailAddresses: healthv1.EmailAddressDetails_builder{
			Places: []*healthv1.EmailAddressPlace{{}},
		}.Build()}.Build(),
		healthv1.TrackingCheck_builder{ClocksAhead: &healthv1.ClocksAheadDetails{}}.Build(),
		healthv1.TrackingCheck_builder{BeforeProject: &healthv1.BeforeProjectDetails{}}.Build(),
		healthv1.TrackingCheck_builder{StoppedEvents: healthv1.StoppedEventDetails_builder{
			Events: []*healthv1.StoppedEvent{{}},
		}.Build()}.Build(),
		healthv1.TrackingCheck_builder{NonstandardNames: healthv1.NonstandardNameDetails_builder{
			Events:     []*healthv1.NonstandardEventName{{}},
			Properties: []*healthv1.NonstandardPropertyName{{}},
		}.Build()}.Build(),
	} {
		app := healthv1.GetTrackingHealthResponse_builder{Checks: []*healthv1.TrackingCheck{c}}.Build()
		if got, want := responseToRPC(app), asShared(t, app); !proto.Equal(got, want) {
			t.Errorf("assistants read %v, want %v", got, want)
		}
	}
}

func TestEveryEnumValueReachesAssistants(t *testing.T) {
	for _, c := range []struct{ app, shared protoreflect.EnumDescriptor }{
		{healthv1.TrackingCheckKind(0).Descriptor(), sharedhealthv1.TrackingCheckKind(0).Descriptor()},
		{healthv1.TrackingCheckState(0).Descriptor(), sharedhealthv1.TrackingCheckState(0).Descriptor()},
		{healthv1.EmailAddressPlaceKind(0).Descriptor(), sharedhealthv1.EmailAddressPlaceKind(0).Descriptor()},
	} {
		for i := range c.app.Values().Len() {
			v := c.app.Values().Get(i)
			if s := c.shared.Values().ByNumber(v.Number()); s == nil || s.Name() != v.Name() {
				t.Errorf("%s = %d has no twin in %s. Add it there and run make rpc.", v.Name(), v.Number(), sharedProto)
			}
		}
	}
}
