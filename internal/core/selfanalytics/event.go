package selfanalytics

import (
	"fmt"
	"time"

	"buf.build/go/protovalidate"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/autoprop"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
)

// props are the properties of an event.
type props = map[string]*commonv1.PropertyValue

// namespace makes the ids below. With another one, an event that is sent again would be stored a second time.
var namespace = uuid.MustParse("03cc31c9-74bf-4e9c-9b9e-be95e6caa589")

// eventID is the id of the event of this kind about key, the same on every try.
func eventID(kind, key string) uuid.UUID {
	return uuid.NewSHA1(namespace, []byte("event|"+kind+"|"+key))
}

// sessionID is the customer's one session on the day of at in UTC. Every event needs a session, and most of these come from no
// visit. What an assistant does has sessions of its own (Sender.session).
func sessionID(customerID string, at time.Time) string {
	return uuid.NewSHA1(namespace, []byte("session|"+customerID+"|"+at.UTC().Format(time.DateOnly))).String()
}

// withoutThem are the kinds that tell a person of something that happened without them: pug noticed it, or somebody else did
// it. wellknown.Passive has none of them, since only pug knows that of its own events.
var withoutThem = map[string]bool{
	"first_event_received":   true,
	"free_events_used_up":    true,
	"project_went_quiet":     true,
	"workspace_role_changed": true,
}

// newEvent builds an event about a customer. It is held to every rule that an SDK's event has to pass.
func newEvent(id uuid.UUID, customerID, session, kind string, at time.Time, properties props) (*eventsv1.Event, error) {
	auto := props{
		autoprop.PropLib:      text("pug"),
		autoprop.PropPlatform: text("server"),
	}
	if withoutThem[kind] {
		auto[autoprop.PropPassive] = commonv1.PropertyValue_builder{BoolValue: proto.Bool(true)}.Build()
	}
	e := eventsv1.Event_builder{
		EventId:          proto.String(id.String()),
		DistinctId:       proto.String(customerID),
		SessionId:        proto.String(session),
		Kind:             proto.String(kind),
		OccurTime:        timestamppb.New(at),
		AutoProperties:   auto,
		CustomProperties: properties,
	}.Build()
	if err := protovalidate.Validate(eventsv1.IncomingEvent_builder{Event: e}.Build(), protovalidate.WithFailFast()); err != nil {
		return nil, fmt.Errorf("a %q event breaks a rule: %w", kind, err)
	}
	return e, nil
}

// standard returns the kind and the properties of m, one of the standard events in proto/common/events/v1, as SDKs send them.
func standard(m proto.Message) (string, props, error) {
	md := m.ProtoReflect().Descriptor()
	kind, _ := proto.GetExtension(md.Options(), commoneventsv1.E_Kind).(string)
	if kind == "" {
		return "", nil, fmt.Errorf("%s is no standard event", md.FullName())
	}
	if err := protovalidate.Validate(m, protovalidate.WithFailFast()); err != nil {
		return "", nil, fmt.Errorf("a %q event breaks a rule: %w", kind, err)
	}
	properties, err := fields(m.ProtoReflect())
	return kind, properties, err
}

// fields returns the fields of m that are set, a zero included, each under its JSON name.
func fields(m protoreflect.Message) (props, error) {
	properties := make(props)
	var err error
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		var value commonv1.PropertyValue_builder
		switch x := v.Interface().(type) {
		case string:
			value.StringValue = &x
		case bool:
			value.BoolValue = &x
		case float64:
			value.DoubleValue = &x
		case int32:
			value.IntValue = proto.Int64(int64(x))
		case int64:
			value.IntValue = &x
		case protoreflect.Message:
			value.DurationValue, _ = x.Interface().(*durationpb.Duration)
		}
		p := value.Build()
		if !p.HasValue() {
			err = fmt.Errorf("%s has a type that no property has", fd.FullName())
			return false
		}
		properties[fd.JSONName()] = p
		return true
	})
	return properties, err
}

func text(s string) *commonv1.PropertyValue {
	return commonv1.PropertyValue_builder{StringValue: &s}.Build()
}

func number(n int64) *commonv1.PropertyValue {
	return commonv1.PropertyValue_builder{IntValue: &n}.Build()
}
