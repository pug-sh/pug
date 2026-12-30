package selfanalytics

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/durationpb"

	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/wellknown"
)

// samples has a value for each type a field of a standard event can have, and the property it becomes.
var samples = map[protoreflect.Kind]struct {
	value    protoreflect.Value
	property *commonv1.PropertyValue
}{
	protoreflect.StringKind:  {protoreflect.ValueOfString("a"), commonv1.PropertyValue_builder{StringValue: proto.String("a")}.Build()},
	protoreflect.BoolKind:    {protoreflect.ValueOfBool(false), commonv1.PropertyValue_builder{BoolValue: proto.Bool(false)}.Build()},
	protoreflect.DoubleKind:  {protoreflect.ValueOfFloat64(0), commonv1.PropertyValue_builder{DoubleValue: proto.Float64(0)}.Build()},
	protoreflect.Int32Kind:   {protoreflect.ValueOfInt32(0), commonv1.PropertyValue_builder{IntValue: proto.Int64(0)}.Build()},
	protoreflect.Int64Kind:   {protoreflect.ValueOfInt64(0), commonv1.PropertyValue_builder{IntValue: proto.Int64(0)}.Build()},
	protoreflect.MessageKind: {protoreflect.ValueOfMessage(second.ProtoReflect()), commonv1.PropertyValue_builder{DurationValue: second}.Build()},
}

var second = durationpb.New(time.Second)

// Every standard event can be sent, with each field under the name that SDKs send it under. A zero that was set counts: a call
// without an error says so, or a breakdown by is_error would show it as not set.
func TestFieldsOfEveryStandardEvent(t *testing.T) {
	for kind, md := range wellknown.Events() {
		mt, err := protoregistry.GlobalTypes.FindMessageByName(md.FullName())
		if err != nil {
			t.Fatal(err)
		}
		m, want := mt.New(), map[string]*commonv1.PropertyValue{}
		if got, err := fields(m); err != nil || len(got) != 0 {
			t.Errorf("%s without a field set has %v, %v", kind, got, err)
		}
		for i := range md.Fields().Len() {
			fd := md.Fields().Get(i)
			sample, found := samples[fd.Kind()]
			if md := fd.Message(); !found || fd.IsList() || fd.IsMap() || md != nil && md.FullName() != second.ProtoReflect().Descriptor().FullName() {
				t.Fatalf("%s is a %s, which can't be sent yet", fd.FullName(), fd.Kind())
			}
			m.Set(fd, sample.value)
			want[fd.JSONName()] = sample.property
		}
		got, err := fields(m)
		if err != nil {
			t.Errorf("%s: %v", kind, err)
		}
		if len(got) != len(want) {
			t.Errorf("%s has the properties %v, want %v", kind, got, want)
		}
		for name, property := range want {
			if !proto.Equal(got[name], property) {
				t.Errorf("%s of %s is %v, want %v", name, kind, got[name], property)
			}
		}
	}
}

func TestStandard(t *testing.T) {
	kind, properties, err := standard(commoneventsv1.SubscriptionStartedProperties_builder{
		SubscriptionId: proto.String("sub"), Amount: proto.Float64(20), Currency: proto.String("USD"),
	}.Build())
	if err != nil || kind != "subscription_started" || len(properties) != 3 || properties["subscriptionId"].GetStringValue() != "sub" {
		t.Errorf("got %q with %v, %v", kind, properties, err)
	}
	for name, m := range map[string]proto.Message{
		"an amount of 0":             commoneventsv1.SubscriptionStartedProperties_builder{SubscriptionId: proto.String("sub"), Amount: proto.Float64(0)}.Build(),
		"no subscription":            &commoneventsv1.SubscriptionStartedProperties{},
		"a message that is no event": &commonv1.PropertyValue{},
	} {
		if kind, properties, err := standard(m); err == nil {
			t.Errorf("%s was taken as %q with %v", name, kind, properties)
		}
	}
}

func TestNewEvent(t *testing.T) {
	at := time.Date(2026, time.December, 30, 23, 59, 59, 123456000, time.UTC)
	e, err := newEvent(eventID("signup", "c1"), "c1", "signup", at, map[string]*commonv1.PropertyValue{"method": text("email")})
	if err != nil {
		t.Fatal(err)
	}
	if e.GetDistinctId() != "c1" || e.GetKind() != "signup" || !e.GetOccurTime().AsTime().Equal(at) || e.GetCustomProperties()["method"].GetStringValue() != "email" {
		t.Errorf("got %v", e)
	}
	if auto := e.GetAutoProperties(); auto["$lib"].GetStringValue() != "pug" || auto["$platform"].GetStringValue() != "server" || len(auto) != 2 {
		t.Errorf("automatic properties = %v", auto)
	}
	for name, broken := range map[string]func() error{
		"no person": func() error { _, err := newEvent(uuid.New(), "", "signup", at, nil); return err },
		"a crawler's id": func() error {
			_, err := newEvent(uuid.New(), "crawler-a", "signup", at, nil)
			return err
		},
		"no kind": func() error { _, err := newEvent(uuid.New(), "c1", "", at, nil); return err },
		"a value that is too long": func() error {
			_, err := newEvent(uuid.New(), "c1", "signup", at, map[string]*commonv1.PropertyValue{"method": text(strings.Repeat("a", 1025))})
			return err
		},
	} {
		if broken() == nil {
			t.Errorf("an event with %s was built", name)
		}
	}
}

// ClickHouse merges a copy of an event only when its id is the same, so an id must never come out differently.
func TestEventID(t *testing.T) {
	if got := eventID("signup", "c1").String(); got != "afbf4622-bf5c-509b-8c4c-be06ca141194" {
		t.Errorf("the id is %s, so an event sent again would be stored twice", got)
	}
	ids := map[uuid.UUID]bool{eventID("signup", "c1"): true, eventID("signup", "c2"): true, eventID("signin", "c1"): true}
	if len(ids) != 3 {
		t.Error("two different events have the same id")
	}
}

// A person has one session on each day in UTC.
func TestSessionID(t *testing.T) {
	day := time.Date(2026, time.December, 30, 0, 0, 0, 0, time.UTC)
	first := sessionID("c1", day)
	if uuid.Validate(first) != nil {
		t.Errorf("%q is no UUID", first)
	}
	if sessionID("c1", day.Add(24*time.Hour-time.Nanosecond)) != first || sessionID("c1", day.In(time.FixedZone("", 5*3600+1800))) != first {
		t.Error("one day has two sessions")
	}
	if sessionID("c1", day.Add(24*time.Hour)) == first || sessionID("c2", day) == first {
		t.Error("two days, or two people, share a session")
	}
}
