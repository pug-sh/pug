package profiles

import (
	"errors"
	"slices"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestListRequest_Validation pins the rules ListRequest's fields carry, which
// the validate interceptor enforces before List runs. A property sort without
// its property, or a property on a column sort, is refused rather than served
// as some other order. A property is a trait or a summary auto property, never
// an event's custom property, which a profile does not carry. A page_size over
// the cap is refused rather than cut to it, and 0 passes, since it means unset.
// An event condition needs its event and its dates, while the event may have no
// kind, which means any. A measure needs both its parts, and its property goes
// into the query as text, so a name with a quote is refused.
func TestListRequest_Validation(t *testing.T) {
	property := func(name string, source commonv1.PropertySource) *profilesv1.ProfileListSortProperty {
		return profilesv1.ProfileListSortProperty_builder{Property: proto.String(name), Source: source.Enum()}.Build()
	}
	propertySort := profilesv1.ProfileListSort_PROFILE_LIST_SORT_PROPERTY.Enum()
	profile := commonv1.PropertySource_PROPERTY_SOURCE_PROFILE

	from := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	week := commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(from.AddDate(0, 0, 7))}.Build()
	backwards := commonv1.TimeRange_builder{From: week.GetTo(), To: week.GetFrom()}.Build()
	purchase := commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build()
	eventSort := profilesv1.ProfileListSort_PROFILE_LIST_SORT_EVENT.Enum()
	sum := profilesv1.ProfileListEventAggregation_PROFILE_LIST_EVENT_AGGREGATION_SUM.Enum()
	who := func(did profilesv1.ProfileListEventCondition_builder) *profilesv1.ListRequest {
		return profilesv1.ListRequest_builder{EventCondition: did.Build()}.Build()
	}
	measured := func(m profilesv1.ProfileListEventMeasure_builder) *profilesv1.ListRequest {
		return who(profilesv1.ProfileListEventCondition_builder{Event: purchase, TimeRange: week, Measure: m.Build()})
	}

	for _, tc := range []struct {
		name string
		req  *profilesv1.ListRequest
		// wantErr is empty for a valid request, otherwise the rule id or field
		// path of the violation it must raise.
		wantErr string
	}{
		{"empty", &profilesv1.ListRequest{}, ""},
		{"ascending alone", profilesv1.ListRequest_builder{
			SortDirection: profilesv1.ProfileListSortDirection_PROFILE_LIST_SORT_DIRECTION_ASCENDING.Enum(),
		}.Build(), ""},
		{"profile property", profilesv1.ListRequest_builder{Sort: propertySort, SortProperty: property("plan", profile)}.Build(), ""},
		{"auto property", profilesv1.ListRequest_builder{
			Sort:         propertySort,
			SortProperty: property("$browser", commonv1.PropertySource_PROPERTY_SOURCE_AUTO),
		}.Build(), ""},
		{"property sort without a property", profilesv1.ListRequest_builder{Sort: propertySort}.Build(), "list_request.sort_property"},
		{"column sort with a property", profilesv1.ListRequest_builder{
			Sort:         profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_SEEN.Enum(),
			SortProperty: property("plan", profile),
		}.Build(), "list_request.sort_property"},
		{"custom source", profilesv1.ListRequest_builder{
			Sort:         propertySort,
			SortProperty: property("plan", commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM),
		}.Build(), "sort_property.source"},
		{"unset source", profilesv1.ListRequest_builder{
			Sort:         propertySort,
			SortProperty: profilesv1.ProfileListSortProperty_builder{Property: proto.String("plan")}.Build(),
		}.Build(), "sort_property.source"},
		{"empty path segment", profilesv1.ListRequest_builder{Sort: propertySort, SortProperty: property("a..b", profile)}.Build(), "sort_property.property"},
		{"undefined direction", profilesv1.ListRequest_builder{
			SortDirection: profilesv1.ProfileListSortDirection(99).Enum(),
		}.Build(), "sort_direction"},
		{"zero page_size", profilesv1.ListRequest_builder{PageSize: proto.Int32(0)}.Build(), ""},
		{"largest page_size", profilesv1.ListRequest_builder{PageSize: proto.Int32(1000)}.Build(), ""},
		{"page_size over the cap", profilesv1.ListRequest_builder{PageSize: proto.Int32(1001)}.Build(), "page_size"},
		{"negative page_size", profilesv1.ListRequest_builder{PageSize: proto.Int32(-1)}.Build(), "page_size"},
		{"event", who(profilesv1.ProfileListEventCondition_builder{Event: purchase, TimeRange: week}), ""},
		{"any event", who(profilesv1.ProfileListEventCondition_builder{Event: &commonv1.EventFilter{}, TimeRange: week}), ""},
		{"event measured", measured(profilesv1.ProfileListEventMeasure_builder{Aggregation: sum, Property: proto.String("$scroll.depth")}), ""},
		{"sorted by the event", profilesv1.ListRequest_builder{
			Sort:           eventSort,
			EventCondition: profilesv1.ProfileListEventCondition_builder{Event: purchase, TimeRange: week}.Build(),
		}.Build(), ""},
		{"event sort without an event", profilesv1.ListRequest_builder{Sort: eventSort}.Build(), "list_request.event_sort"},
		{"dates without an event", who(profilesv1.ProfileListEventCondition_builder{TimeRange: week}), "event_condition.event"},
		{"event without dates", who(profilesv1.ProfileListEventCondition_builder{Event: purchase}), "event_condition.time_range"},
		{"dates the wrong way round", who(profilesv1.ProfileListEventCondition_builder{Event: purchase, TimeRange: backwards}), "time_range.from_before_to"},
		{"measure without a property", measured(profilesv1.ProfileListEventMeasure_builder{Aggregation: sum}), "event_condition.measure.property"},
		{"measure without an aggregation", measured(profilesv1.ProfileListEventMeasure_builder{Property: proto.String("amount")}), "event_condition.measure.aggregation"},
		{"measure with the zero aggregation", measured(profilesv1.ProfileListEventMeasure_builder{
			Aggregation: profilesv1.ProfileListEventAggregation_PROFILE_LIST_EVENT_AGGREGATION_UNSPECIFIED.Enum(), Property: proto.String("amount"),
		}), "event_condition.measure.aggregation"},
		{"measured property with a quote", measured(profilesv1.ProfileListEventMeasure_builder{Aggregation: sum, Property: proto.String("a'b")}), "event_condition.measure.property"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := protovalidate.Validate(tc.req)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want valid, got %v", err)
				}
				return
			}
			var ve *protovalidate.ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("want a violation of %q, got %v", tc.wantErr, err)
			}
			if !slices.ContainsFunc(ve.Violations, func(v *protovalidate.Violation) bool {
				return v.Proto.GetRuleId() == tc.wantErr || protovalidate.FieldPathString(v.Proto.GetField()) == tc.wantErr
			}) {
				t.Fatalf("want a violation of %q, got %v", tc.wantErr, err)
			}
		})
	}
}
