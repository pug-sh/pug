package profiles

import (
	"errors"
	"slices"
	"testing"

	"buf.build/go/protovalidate"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"google.golang.org/protobuf/proto"
)

// TestListRequest_SortValidation pins the rules the sort fields carry, which
// the validate interceptor enforces before List runs. A property sort without
// its property, or a property on a column sort, is refused rather than served
// as some other order. A property is a trait or a summary auto property, never
// an event's custom property, which a profile does not carry.
func TestListRequest_SortValidation(t *testing.T) {
	property := func(name string, source commonv1.PropertySource) *profilesv1.ProfileListSortProperty {
		return &profilesv1.ProfileListSortProperty{Property: proto.String(name), Source: source.Enum()}
	}
	propertySort := profilesv1.ProfileListSort_PROFILE_LIST_SORT_PROPERTY.Enum()
	profile := commonv1.PropertySource_PROPERTY_SOURCE_PROFILE

	for _, tc := range []struct {
		name string
		req  *profilesv1.ListRequest
		// wantErr is empty for a valid request, otherwise the rule id or field
		// path of the violation it must raise.
		wantErr string
	}{
		{"empty", &profilesv1.ListRequest{}, ""},
		{"ascending alone", &profilesv1.ListRequest{
			SortDirection: profilesv1.ProfileListSortDirection_PROFILE_LIST_SORT_DIRECTION_ASCENDING.Enum(),
		}, ""},
		{"profile property", &profilesv1.ListRequest{Sort: propertySort, SortProperty: property("plan", profile)}, ""},
		{"auto property", &profilesv1.ListRequest{
			Sort:         propertySort,
			SortProperty: property("$browser", commonv1.PropertySource_PROPERTY_SOURCE_AUTO),
		}, ""},
		{"property sort without a property", &profilesv1.ListRequest{Sort: propertySort}, "list_request.sort_property"},
		{"column sort with a property", &profilesv1.ListRequest{
			Sort:         profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_SEEN.Enum(),
			SortProperty: property("plan", profile),
		}, "list_request.sort_property"},
		{"custom source", &profilesv1.ListRequest{
			Sort:         propertySort,
			SortProperty: property("plan", commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM),
		}, "sort_property.source"},
		{"unset source", &profilesv1.ListRequest{
			Sort:         propertySort,
			SortProperty: &profilesv1.ProfileListSortProperty{Property: proto.String("plan")},
		}, "sort_property.source"},
		{"empty path segment", &profilesv1.ListRequest{Sort: propertySort, SortProperty: property("a..b", profile)}, "sort_property.property"},
		{"undefined direction", &profilesv1.ListRequest{
			SortDirection: profilesv1.ProfileListSortDirection(99).Enum(),
		}, "sort_direction"},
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
