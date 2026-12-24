package goals

import (
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	goalsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/goals/v1"
)

// TestRequestRules checks the rules protovalidate enforces, each on a request that is valid but for one change.
func TestRequestRules(t *testing.T) {
	event := func(source commonv1.PropertySource) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String("signup"), Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("plan"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(), Source: source.Enum(),
		}.Build()}}.Build()
	}
	byEvent, byProfile := event(commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM), event(commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)
	for _, c := range []struct {
		what  string
		event *commonv1.EventFilter
		ok    bool
	}{
		{"an event filtered by its own property", byEvent, true},
		{"an event filtered by a property of no source", event(commonv1.PropertySource_PROPERTY_SOURCE_UNSPECIFIED), true},
		{"an event filtered by a profile's property", byProfile, false},
		{"an event of no kind", &commonv1.EventFilter{}, false},
	} {
		for _, r := range []proto.Message{
			goalsv1.PreviewRequest_builder{Event: c.event}.Build(),
			goalsv1.CreateRequest_builder{DisplayName: proto.String("Signed up"), Event: c.event}.Build(),
			goalsv1.UpdateRequest_builder{Id: proto.String(strings.Repeat("0", 20)), Etag: proto.String("1"), Event: c.event}.Build(),
		} {
			if err := protovalidate.Validate(r); (err == nil) != c.ok {
				t.Errorf("%T with %s: %v, want valid = %t", r, c.what, err, c.ok)
			}
		}
	}

	for _, c := range []struct {
		name string
		ok   bool
	}{
		{"Signed up", true},
		{" Signed up ", true},
		{"\u767b\u9332", true}, // letters outside ASCII
		{"", false},
		{"   ", false},
		{"\u00a0\u3000", false}, // spaces, too
		{"Signed\nup", false},
		{"Signed\x00up", false},
		{"Signed\u2028up", false}, // a line break, and so is the next
		{"Signed\u2029up", false},
	} {
		for _, r := range []proto.Message{
			goalsv1.CreateRequest_builder{DisplayName: proto.String(c.name), Event: byEvent}.Build(),
			goalsv1.UpdateRequest_builder{Id: proto.String(strings.Repeat("0", 20)), Etag: proto.String("1"), DisplayName: proto.String(c.name)}.Build(),
		} {
			if err := protovalidate.Validate(r); (err == nil) != c.ok {
				t.Errorf("%T with the name %q: %v, want valid = %t", r, c.name, err, c.ok)
			}
		}
	}

	for _, c := range []struct {
		what string
		r    proto.Message
	}{
		{"a goal with no event", goalsv1.CreateRequest_builder{DisplayName: proto.String("Signed up")}.Build()},
		{"a goal with no name", goalsv1.CreateRequest_builder{Event: byEvent}.Build()},
		{"a preview of nothing", &goalsv1.PreviewRequest{}},
		{"an update to nothing", goalsv1.UpdateRequest_builder{Id: proto.String(strings.Repeat("0", 20)), Etag: proto.String("1")}.Build()},
		{"an update with no etag", goalsv1.UpdateRequest_builder{Id: proto.String(strings.Repeat("0", 20)), DisplayName: proto.String("Signed up")}.Build()},
		{"a removal with no etag", goalsv1.DeleteRequest_builder{Id: proto.String(strings.Repeat("0", 20))}.Build()},
		{"a list in an unknown view", goalsv1.ListRequest_builder{View: goalsv1.GoalView(9).Enum()}.Build()},
	} {
		if err := protovalidate.Validate(c.r); err == nil {
			t.Errorf("%s is valid, want it refused", c.what)
		}
	}
}
