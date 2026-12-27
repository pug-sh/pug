package wellknown

import (
	"slices"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
)

func TestEvents(t *testing.T) {
	events := Events()
	added, found := events["add_to_cart"]
	if !found {
		t.Fatalf("no add_to_cart among %d events", len(events))
	}
	if f := added.Fields().ByName("product_id"); f == nil || f.JSONName() != "productId" {
		t.Errorf("product_id of add_to_cart is %v, want a field that SDKs send as productId", f)
	}
	if md, found := events[""]; found {
		t.Errorf("%s has no kind, so it is no event", md.FullName())
	}
}

// Clients pair the names of ad_spend with $utmSource and so on, and one chart can add up the amounts of ad_impression
// and purchase. What a company spends has no place in an app or on a page.
func TestAdEvents(t *testing.T) {
	for _, c := range []struct {
		kind      string
		fields    []string
		platforms []commoneventsv1.Platform // none for all of them
	}{
		{"ad_spend", []string{"amount", "currency", "source", "medium", "campaign", "term", "content"}, []commoneventsv1.Platform{commoneventsv1.Platform_PLATFORM_SERVER}},
		{"ad_impression", []string{"amount", "currency"}, nil},
		{"purchase", []string{"amount", "currency"}, nil},
	} {
		event, found := Events()[c.kind]
		if !found {
			t.Errorf("no %s", c.kind)
			continue
		}
		for _, name := range c.fields {
			if f := event.Fields().ByName(protoreflect.Name(name)); f == nil || f.JSONName() != name {
				t.Errorf("%s of %s is %v, want a field that SDKs send as %s", name, c.kind, f, name)
			}
		}
		platforms, _ := proto.GetExtension(event.Options(), commoneventsv1.E_Platforms).([]commoneventsv1.Platform)
		if !slices.Equal(platforms, c.platforms) {
			t.Errorf("%s is for %v, want %v", c.kind, platforms, c.platforms)
		}
	}
}

// A correction of what was spent can be below 0, and a test ad earns nothing.
func TestAdAmounts(t *testing.T) {
	for _, c := range []struct {
		event proto.Message
		valid bool
	}{
		{commoneventsv1.AdSpendProperties_builder{Amount: proto.Float64(-5)}.Build(), true},
		{commoneventsv1.AdSpendProperties_builder{Currency: proto.String("USD")}.Build(), false},
		{commoneventsv1.AdImpressionProperties_builder{Amount: proto.Float64(0)}.Build(), true},
		{commoneventsv1.AdImpressionProperties_builder{Amount: proto.Float64(-1)}.Build(), false},
	} {
		if err := protovalidate.Validate(c.event); (err == nil) != c.valid {
			t.Errorf("%s {%v}: %v, want valid %t", c.event.ProtoReflect().Descriptor().Name(), c.event, err, c.valid)
		}
	}
}
