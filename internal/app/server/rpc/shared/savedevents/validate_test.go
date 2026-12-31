package savedevents

import (
	"slices"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	savedeventsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/savedevents/v1"
)

// TestRequestRules checks the rules protovalidate enforces, each on a request that is valid but for one change.
func TestRequestRules(t *testing.T) {
	id := proto.String(strings.Repeat("0", 20))
	filtered := func(source commonv1.PropertySource) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String("signup"), Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("plan"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(), Source: source.Enum(),
		}.Build()}}.Build()
	}
	for _, c := range []struct {
		what   string
		events []*commonv1.EventFilter
		ok     bool
	}{
		{"one event", []*commonv1.EventFilter{signup()}, true},
		{"an event twice", []*commonv1.EventFilter{signup(), signup()}, true},
		{"10 events", slices.Repeat([]*commonv1.EventFilter{signup()}, 10), true},
		{"11 events", slices.Repeat([]*commonv1.EventFilter{signup()}, 11), false},
		{"an event filtered by its own property", []*commonv1.EventFilter{filtered(commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM)}, true},
		{"a second event filtered by a profile's", []*commonv1.EventFilter{signup(), filtered(commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)}, false},
		{"a second event of no kind", []*commonv1.EventFilter{signup(), {}}, false},
		{"a saved event", []*commonv1.EventFilter{commonv1.EventFilter_builder{Kind: proto.String("@" + *id)}.Build()}, false},
	} {
		for _, r := range []proto.Message{
			savedeventsv1.PreviewRequest_builder{Events: c.events}.Build(),
			savedeventsv1.CreateRequest_builder{DisplayName: proto.String("Signed up"), Events: c.events}.Build(),
			savedeventsv1.UpdateRequest_builder{Id: id, Etag: proto.String("1"), Events: c.events}.Build(),
		} {
			if err := protovalidate.Validate(r); (err == nil) != c.ok {
				t.Errorf("%T of %s: %v, want valid = %t", r, c.what, err, c.ok)
			}
		}
	}

	for name, ok := range map[string]bool{
		"Signed up":                  true,
		" Signed up ":                true,
		"\u767b\u9332":               true, // letters outside ASCII
		strings.Repeat("\u767b", 40): true,
		strings.Repeat("\u767b", 41): false,
		"":                           false,
		"   ":                        false,
		"\u00a0\u3000":               false, // spaces, too
		"Signed\nup":                 false,
		"Signed\x00up":               false,
		"Signed\u2028up":             false, // a line break, and so is the next
		"Signed\u2029up":             false,
	} {
		for _, r := range []proto.Message{
			savedeventsv1.CreateRequest_builder{DisplayName: proto.String(name), Events: []*commonv1.EventFilter{signup()}}.Build(),
			savedeventsv1.UpdateRequest_builder{Id: id, Etag: proto.String("1"), DisplayName: proto.String(name)}.Build(),
		} {
			if err := protovalidate.Validate(r); (err == nil) != ok {
				t.Errorf("%T with the name %q: %v, want valid = %t", r, name, err, ok)
			}
		}
	}

	for what, r := range map[string]proto.Message{
		"one of no events":       savedeventsv1.CreateRequest_builder{DisplayName: proto.String("Signed up")}.Build(),
		"one with no name":       savedeventsv1.CreateRequest_builder{Events: []*commonv1.EventFilter{signup()}}.Build(),
		"a preview of nothing":   &savedeventsv1.PreviewRequest{},
		"an update to nothing":   savedeventsv1.UpdateRequest_builder{Id: id, Etag: proto.String("1")}.Build(),
		"an update with no etag": savedeventsv1.UpdateRequest_builder{Id: id, DisplayName: proto.String("Signed up")}.Build(),
		"a delete with no etag":  savedeventsv1.DeleteRequest_builder{Id: id}.Build(),
	} {
		if err := protovalidate.Validate(r); err == nil {
			t.Errorf("%s is valid, want it refused", what)
		}
	}
}
