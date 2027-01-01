package clickhouse_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

func opp(o commonv1.FilterOperator) *commonv1.FilterOperator { return &o }

// hasRule returns true if err is a *protovalidate.ValidationError and any of
// its violations has a rule id matching the given substring (e.g. "between_ordered_values"
// matches "property_filter.between_ordered_values"; "not_in" matches "enum.not_in").
//
// Falls back to substring match against err.Error() for the case where a CEL
// expression (e.g. `double(x)` on a non-numeric string) raises a runtime error:
// protovalidate wraps these as plain errors, not ValidationError, but the
// failing rule id appears in the message text.
func hasRule(err error, ruleSubstring string) bool {
	if ve, ok := errors.AsType[*protovalidate.ValidationError](err); ok {
		for _, v := range ve.Violations {
			if strings.Contains(v.Proto.GetRuleId(), ruleSubstring) {
				return true
			}
		}
		return false
	}
	return strings.Contains(err.Error(), ruleSubstring)
}

// assertValid asserts that the given PropertyFilter passes proto validation.
func assertValid(t *testing.T, name string, f *commonv1.PropertyFilter) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		if err := protovalidate.Validate(f); err != nil {
			t.Errorf("expected valid, got error: %v", err)
		}
	})
}

// assertInvalid asserts that the given PropertyFilter fails proto validation.
// If expectedRule is supplied, one of the violations must have a matching rule id
// (guards against an unrelated CEL rule firing instead and silently masking a removed/renamed rule).
func assertInvalid(t *testing.T, name string, f *commonv1.PropertyFilter, expectedRule ...string) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		err := protovalidate.Validate(f)
		if err == nil {
			t.Fatal("expected validation error, got nil")
		}
		if len(expectedRule) > 0 && !hasRule(err, expectedRule[0]) {
			t.Errorf("expected rule id %q among violations, got: %v", expectedRule[0], err)
		}
	})
}

// TestFilterOperatorValidation exercises the required + defined_only + not_in:[0] constraints on FilterOperator.
func TestFilterOperatorValidation(t *testing.T) {
	assertInvalid(t, "unspecified_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_UNSPECIFIED),
		Value:    proto.String("US"),
	}.Build(), "not_in")
	assertInvalid(t, "undefined_value_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: opp(999),
		Value:    proto.String("US"),
	}.Build(), "defined_only")
	assertValid(t, "valid_equals", commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_EQUALS),
		Value:    proto.String("US"),
	}.Build())
}

// TestPropertyFilterValidation exercises all CEL validation rules on PropertyFilter:
// value_required, numeric_value_required, values_required, values_not_allowed,
// between_requires_two_values, between_ordered_values, and value_not_allowed_for_set_operators.
func TestPropertyFilterValidation(t *testing.T) {
	// --- values_not_allowed regression: operators that use values[] must be accepted ---

	assertValid(t, "IN_with_values", commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_IN),
		Values:   []string{"US", "UK"},
	}.Build())
	assertValid(t, "NOT_IN_with_values", commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN),
		Values:   []string{"CN"},
	}.Build())
	assertValid(t, "BETWEEN_with_two_numeric_values", commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"10", "50"},
	}.Build())
	assertValid(t, "NOT_BETWEEN_with_two_numeric_values", commonv1.PropertyFilter_builder{
		Property: proto.String("amount"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN),
		Values:   []string{"0", "100"},
	}.Build())

	// --- values_not_allowed: operators that don't use values[] must reject non-empty values[] ---

	assertInvalid(t, "EQUALS_with_values_not_allowed", commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_EQUALS),
		Value:    proto.String("US"),
		Values:   []string{"extra"},
	}.Build(), "values_not_allowed")
	assertInvalid(t, "GTE_with_values_not_allowed", commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_GTE),
		Value:    proto.String("5"),
		Values:   []string{"1", "2"},
	}.Build(), "values_not_allowed")

	// --- value_required: operators that use values[] must not require a singular value ---

	assertValid(t, "BETWEEN_no_singular_value_required", commonv1.PropertyFilter_builder{
		Property: proto.String("price"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"1", "9"},
	}.Build())
	assertValid(t, "IN_no_singular_value_required", commonv1.PropertyFilter_builder{
		Property: proto.String("status"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_IN),
		Values:   []string{"active"},
	}.Build())

	// --- numeric_value_required: LTE/GTE/LT/GT use singular value, not values[] ---

	assertValid(t, "LTE_singular_numeric_value", commonv1.PropertyFilter_builder{
		Property: proto.String("age"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_LTE),
		Value:    proto.String("30"),
	}.Build())
	assertValid(t, "GTE_singular_numeric_value", commonv1.PropertyFilter_builder{
		Property: proto.String("age"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_GTE),
		Value:    proto.String("18"),
	}.Build())
	assertInvalid(t, "LTE_non_numeric_value_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("age"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_LTE),
		Value:    proto.String("not-a-number"),
	}.Build(), "numeric_value_required")
	assertInvalid(t, "BETWEEN_non_numeric_values_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"abc", "50"},
	}.Build(), "numeric_value_required")

	// --- between_requires_two_values ---

	assertInvalid(t, "BETWEEN_requires_exactly_two_values", commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"10"},
	}.Build(), "between_requires_two_values")
	assertInvalid(t, "NOT_BETWEEN_requires_exactly_two_values", commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN),
		Values:   []string{},
	}.Build(), "between_requires_two_values")
	assertInvalid(t, "BETWEEN_three_values_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"10", "50", "90"},
	}.Build(), "between_requires_two_values")
	assertInvalid(t, "NOT_BETWEEN_three_values_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN),
		Values:   []string{"10", "50", "90"},
	}.Build(), "between_requires_two_values")

	// --- between_ordered_values: values[0] must be <= values[1] ---

	assertValid(t, "BETWEEN_equal_values_accepted", commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"50", "50"},
	}.Build())
	assertInvalid(t, "BETWEEN_reversed_values_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"100", "10"},
	}.Build(), "between_ordered_values")
	assertInvalid(t, "NOT_BETWEEN_reversed_values_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("amount"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN),
		Values:   []string{"99.5", "1.5"},
	}.Build(), "between_ordered_values")
	assertValid(t, "NOT_BETWEEN_ordered_values_accepted", commonv1.PropertyFilter_builder{
		Property: proto.String("amount"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN),
		Values:   []string{"1.5", "99.5"},
	}.Build())

	// --- numeric_value_required: NOT_BETWEEN coverage ---

	assertInvalid(t, "NOT_BETWEEN_non_numeric_values_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("amount"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN),
		Values:   []string{"abc", "50"},
	}.Build(), "numeric_value_required")
	assertInvalid(t, "BETWEEN_second_value_non_numeric_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"50", "abc"},
	}.Build(), "numeric_value_required")
	assertInvalid(t, "NOT_BETWEEN_second_value_non_numeric_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("amount"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN),
		Values:   []string{"50", "abc"},
	}.Build(), "numeric_value_required")

	// --- value_not_allowed_for_set_operators ---

	assertValid(t, "IS_SET_no_value", commonv1.PropertyFilter_builder{
		Property: proto.String("email"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_IS_SET),
	}.Build())
	assertInvalid(t, "IS_SET_with_value_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("email"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_IS_SET),
		Value:    proto.String("something"),
	}.Build(), "value_not_allowed_for_set_operators")
	assertValid(t, "IS_NOT_SET_no_value", commonv1.PropertyFilter_builder{
		Property: proto.String("email"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET),
	}.Build())

	// --- value_required: scalar operators must reject empty value ---

	assertInvalid(t, "EQUALS_empty_value_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_EQUALS),
		Value:    proto.String(""),
	}.Build(), "value_required")
	assertInvalid(t, "NOT_EQUALS_empty_value_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS),
		Value:    proto.String(""),
	}.Build(), "value_required")
	assertInvalid(t, "CONTAINS_empty_value_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("email"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS),
		Value:    proto.String(""),
	}.Build(), "value_required")
	assertInvalid(t, "LTE_empty_value_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("age"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_LTE),
		Value:    proto.String(""),
	}.Build(), "value_required")

	// --- values_required: collection operators must reject empty values[] ---

	assertInvalid(t, "IN_empty_values_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_IN),
		Values:   []string{},
	}.Build(), "values_required")
	assertInvalid(t, "NOT_IN_empty_values_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN),
	}.Build(), "values_required")

	// --- between_ordered_values: negative and mixed-sign edges ---

	assertValid(t, "BETWEEN_negative_ordered_accepted", commonv1.PropertyFilter_builder{
		Property: proto.String("delta"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"-10", "-5"},
	}.Build())
	assertInvalid(t, "BETWEEN_negative_descending_rejected", commonv1.PropertyFilter_builder{
		Property: proto.String("delta"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"-5", "-10"},
	}.Build(), "between_ordered_values")
	assertValid(t, "BETWEEN_mixed_sign_ordered_accepted", commonv1.PropertyFilter_builder{
		Property: proto.String("delta"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"-5", "10"},
	}.Build())
	assertValid(t, "BETWEEN_zero_pair_accepted", commonv1.PropertyFilter_builder{
		Property: proto.String("delta"),
		Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN),
		Values:   []string{"0", "0"},
	}.Build())
}

// An event's own filters are about that event, so none goes by where its session began or ended. Of more filters than an
// event may have, max_items is what says no: the rule runs before it and would otherwise walk a list of any length.
func TestEventFilterValidation_NotOfItsSession(t *testing.T) {
	by := func(source commonv1.PropertySource) *commonv1.PropertyFilter {
		return commonv1.PropertyFilter_builder{
			Property: proto.String("$pathname"), Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_EQUALS), Value: proto.String("/pricing"),
			Source: source.Enum(),
		}.Build()
	}
	entry, exit := by(commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY), by(commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT)
	const rule = "event_filter.not_of_session"
	for _, tc := range []struct {
		name     string
		filters  []*commonv1.PropertyFilter
		wantRule string // empty for valid filters
	}{
		{"none", nil, ""},
		{"of the event", []*commonv1.PropertyFilter{by(commonv1.PropertySource_PROPERTY_SOURCE_AUTO), by(commonv1.PropertySource_PROPERTY_SOURCE_UNSPECIFIED)}, ""},
		{"of a person", []*commonv1.PropertyFilter{by(commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)}, ""},
		{"where the session began", []*commonv1.PropertyFilter{entry}, rule},
		{"where it ended", []*commonv1.PropertyFilter{exit}, rule},
		{"beside another", []*commonv1.PropertyFilter{by(commonv1.PropertySource_PROPERTY_SOURCE_AUTO), exit}, rule},
		{"more than an event may have", slices.Repeat([]*commonv1.PropertyFilter{entry}, 51), "repeated.max_items"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := protovalidate.Validate(commonv1.EventFilter_builder{Kind: proto.String("page_view"), Filters: tc.filters}.Build(), protovalidate.WithFailFast())
			switch {
			case tc.wantRule == "" && err != nil:
				t.Errorf("expected valid, got %v", err)
			case tc.wantRule != "" && (err == nil || !hasRule(err, tc.wantRule)):
				t.Errorf("got %v, want %s", err, tc.wantRule)
			}
		})
	}
}

// TestPropertyNamePatternValidation pins the PropertyFilter.property regex.
// The tightened pattern requires non-empty segments between dots so the SQL
// builder cannot produce malformed CH identifiers from empty-segment input
// (e.g. "a..b" would otherwise produce an empty backtick-quoted identifier).
//
//	^\$?[a-zA-Z0-9_-]+(\.[a-zA-Z0-9_-]+)*$
func TestPropertyNamePatternValidation(t *testing.T) {
	valid := []string{
		"plan",
		"$browser",
		"my-key",
		"address.city",
		"user-profile.first-name",
		"$session.duration",
		"a.b.c",
	}
	for _, name := range valid {
		assertValid(t, "valid_"+name, commonv1.PropertyFilter_builder{
			Property: proto.String(name),
			Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_EQUALS),
			Value:    proto.String("v"),
		}.Build())
	}

	invalid := []string{
		".",       // single dot
		"..",      // consecutive dots
		".a",      // leading dot
		"a.",      // trailing dot
		"a..b",    // empty middle segment
		"a.b.",    // trailing dot after nested
		".a.b",    // leading dot before nested
		"foo bar", // whitespace
		"a/b",     // slash
		"a`b",     // backtick (would break identifier quoting)
	}
	for _, name := range invalid {
		assertInvalid(t, "invalid_"+name, commonv1.PropertyFilter_builder{
			Property: proto.String(name),
			Operator: opp(commonv1.FilterOperator_FILTER_OPERATOR_EQUALS),
			Value:    proto.String("v"),
		}.Build(), "string.pattern")
	}
}

// TestValidateProfilePropertyName_MirrorsProtoRegex pins the Go-side validator
// to the same accept/reject set as the proto regex. Direct callers (workers,
// scripts) bypassing the RPC interceptor get identical validation; a future
// drift between the two would break the SAFETY contract on profilePropertyPath.
func TestValidateProfilePropertyName_MirrorsProtoRegex(t *testing.T) {
	valid := []string{
		"plan", "$browser", "my-key", "address.city",
		"user-profile.first-name", "$session.duration", "a.b.c",
	}
	for _, name := range valid {
		t.Run("valid_"+name, func(t *testing.T) {
			if err := chq.ValidateProfilePropertyName(name); err != nil {
				t.Errorf("expected valid, got %v", err)
			}
		})
	}

	invalid := []string{
		"", ".", "..", ".a", "a.", "a..b", "a.b.", ".a.b",
		"foo bar", "a/b", "a`b", "a;b", "a'b", "a\"b",
	}
	for _, name := range invalid {
		t.Run("invalid_"+name, func(t *testing.T) {
			if err := chq.ValidateProfilePropertyName(name); err == nil {
				t.Errorf("expected error for %q, got nil", name)
			}
		})
	}
}
