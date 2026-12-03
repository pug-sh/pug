package profiles

import (
	"testing"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

func TestBuildSingleProfileFilterCondition_AutoIsNotSetUsesCoalescedExpr(t *testing.T) {
	cond, err := buildSingleProfileFilterCondition(&commonv1.PropertyFilter{
		Property: stringp("$browser"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET.Enum(),
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_AUTO.Enum(),
	})
	if err != nil {
		t.Fatalf("buildSingleProfileFilterCondition: %v", err)
	}
	if got, want := cond.SQL(), "coalesce(activity_summary.latest_browser, '') = ''"; got != want {
		t.Fatalf("SQL = %q, want %q", got, want)
	}
	if args := cond.Args(); len(args) != 0 {
		t.Fatalf("Args = %v, want none", args)
	}
}

func stringp(s string) *string { return &s }
