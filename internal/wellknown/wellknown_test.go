package wellknown

import (
	"slices"
	"strings"
	"testing"

	"buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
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

// An event is passive if it can come while the person isn't there. One that only comes while they are isn't, even if they
// did nothing for it.
func TestPassive(t *testing.T) {
	for kind, want := range map[string]bool{
		"notification_received": true, "payment_succeeded": true, "mcp_tools_listed": true,
		"page_view": false, "scroll": false, "ad_impression": false, "app_crashed": false, "mcp_tool_called": false,
		"order_shipped": false, // not in the catalog
	} {
		if got := Passive(kind); got != want {
			t.Errorf("Passive(%q) = %t, want %t", kind, got, want)
		}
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

// Only a server knows what an assistant does with it. Nobody can rename any of these later, and each event names the
// server and the assistant alike, so that one chart can split all of them by either.
func TestMCPEvents(t *testing.T) {
	both := []string{"server_name", "client_name", "client_version"}
	for _, c := range []struct {
		kind     string
		fields   []string
		required string // none for no field
	}{
		{"mcp_tool_called", []string{"tool_name", "is_error", "error_type", "duration", "user_action"}, "tool_name"},
		{"mcp_tools_listed", []string{"tool_count"}, ""},
		{"mcp_resource_read", []string{"resource_name", "is_error", "error_type", "duration"}, "resource_name"},
		{"mcp_prompt_used", []string{"prompt_name"}, "prompt_name"},
		{"mcp_user_input_requested", []string{"tool_name"}, ""},
	} {
		event, found := Events()[c.kind]
		if !found {
			t.Errorf("no %s", c.kind)
			continue
		}
		var fields, required []string
		for i := range event.Fields().Len() {
			f := event.Fields().Get(i)
			fields = append(fields, string(f.Name()))
			if rules, _ := proto.GetExtension(f.Options(), validate.E_Field).(*validate.FieldRules); rules.GetRequired() {
				required = append(required, string(f.Name()))
			}
		}
		if want := slices.Concat(c.fields, both); !slices.Equal(fields, want) {
			t.Errorf("fields of %s are %q, want %q", c.kind, fields, want)
		}
		if got := strings.Join(required, " "); got != c.required {
			t.Errorf("%s requires %q, want %q", c.kind, got, c.required)
		}
		platforms, _ := proto.GetExtension(event.Options(), commoneventsv1.E_Platforms).([]commoneventsv1.Platform)
		if want := []commoneventsv1.Platform{commoneventsv1.Platform_PLATFORM_SERVER}; !slices.Equal(platforms, want) {
			t.Errorf("%s is for %v, want %v", c.kind, platforms, want)
		}
	}
}

// MCP has three answers to a question. Under a second spelling, one of them would be two on a chart.
func TestMCPUserAction(t *testing.T) {
	for action, valid := range map[string]bool{
		"accept": true, "decline": true, "cancel": true,
		"accepted": false, "Decline": false, "canceled": false, "": false,
	} {
		event := commoneventsv1.McpToolCalledProperties_builder{
			ToolName: proto.String("list_orders"), UserAction: proto.String(action),
		}.Build()
		if err := protovalidate.Validate(event); (err == nil) != valid {
			t.Errorf("user_action %q: %v, want valid %t", action, err, valid)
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
