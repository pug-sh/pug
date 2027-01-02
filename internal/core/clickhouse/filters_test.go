package clickhouse_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"google.golang.org/protobuf/proto"
)

func TestPropertyExpr(t *testing.T) {
	got := clickhouse.PropertyExpr("$country")
	want := "coalesce(country, '')"
	if got != want {
		t.Errorf("PropertyExpr($country) = %q, want %q", got, want)
	}
}

// TestPropertyExprCopiedColumns pins the keys that read a column migration 020
// copies them into, and near misses of their names, which read their maps as
// any other key does (see copiedPropertyColumns).
func TestPropertyExprCopiedColumns(t *testing.T) {
	tests := []struct{ name, alias, want string }{
		{"screenName", "", "screen_name"},
		{"screenName", "e", "e.screen_name"},
		{"$appVersion", "", "app_version"},
		{"$appVersion", "e", "e.app_version"},
	}
	for _, tt := range tests {
		if got := clickhouse.PropertyExprAliased(tt.name, tt.alias); got != tt.want {
			t.Errorf("PropertyExprAliased(%q, %q) = %q, want %q", tt.name, tt.alias, got, tt.want)
		}
	}
	if got := clickhouse.PropertyExpr("screenName"); got != "screen_name" {
		t.Errorf("PropertyExpr(screenName) = %q, want screen_name", got)
	}
	for _, name := range []string{"screen_name", "appVersion", "$screenName"} {
		for _, alias := range []string{"", "e"} {
			if got, want := clickhouse.PropertyExprAliased(name, alias), clickhouse.MapPropertyExpr(name, alias); got != want {
				t.Errorf("PropertyExprAliased(%q, %q) = %q, want the map read %q", name, alias, got, want)
			}
		}
	}
}

// TestProfilePropertyExpr covers the characters that force backtick quoting:
// the $ auto-property prefix, dashes (CH would parse subtraction), and dots
// (split into nested subcolumn segments).
func TestProfilePropertyExpr(t *testing.T) {
	tests := []struct {
		name string
		key  string
		want string
	}{
		{
			name: "simple key",
			key:  "country",
			want: "coalesce(CAST(properties.`country` AS Nullable(String)), '')",
		},
		{
			name: "auto-property dollar prefix",
			key:  "$browser",
			want: "coalesce(CAST(properties.`$browser` AS Nullable(String)), '')",
		},
		{
			name: "dash in key",
			key:  "my-key",
			want: "coalesce(CAST(properties.`my-key` AS Nullable(String)), '')",
		},
		{
			name: "nested path",
			key:  "address.city",
			want: "coalesce(CAST(properties.`address`.`city` AS Nullable(String)), '')",
		},
		{
			name: "nested path with dash",
			key:  "user-profile.first-name",
			want: "coalesce(CAST(properties.`user-profile`.`first-name` AS Nullable(String)), '')",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := clickhouse.ProfilePropertyExpr(tt.key)
			if got != tt.want {
				t.Errorf("ProfilePropertyExpr(%q) =\n  got:  %q\n  want: %q", tt.key, got, tt.want)
			}
		})
	}
}

func TestProfilePropertyNumericExpr(t *testing.T) {
	tests := []struct {
		name string
		key  string
		want string
	}{
		{
			name: "simple key",
			key:  "ltv",
			want: "coalesce(properties.`ltv`.:Float64, CAST(properties.`ltv`.:Int64 AS Nullable(Float64)), toFloat64OrNull(properties.`ltv`.:String))",
		},
		{
			name: "auto-property dollar prefix",
			key:  "$session_duration",
			want: "coalesce(properties.`$session_duration`.:Float64, CAST(properties.`$session_duration`.:Int64 AS Nullable(Float64)), toFloat64OrNull(properties.`$session_duration`.:String))",
		},
		{
			name: "dash in key",
			key:  "lifetime-value",
			want: "coalesce(properties.`lifetime-value`.:Float64, CAST(properties.`lifetime-value`.:Int64 AS Nullable(Float64)), toFloat64OrNull(properties.`lifetime-value`.:String))",
		},
		{
			name: "nested path",
			key:  "subscription.monthly_revenue",
			want: "coalesce(properties.`subscription`.`monthly_revenue`.:Float64, CAST(properties.`subscription`.`monthly_revenue`.:Int64 AS Nullable(Float64)), toFloat64OrNull(properties.`subscription`.`monthly_revenue`.:String))",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := clickhouse.ProfilePropertyNumericExpr(tt.key)
			if got != tt.want {
				t.Errorf("ProfilePropertyNumericExpr(%q) =\n  got:  %q\n  want: %q", tt.key, got, tt.want)
			}
		})
	}
}

func TestEscapeLike(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"hello", "hello"},
		{"100%", `100\%`},
		{"under_score", `under\_score`},
		{`back\slash`, `back\\slash`},
		{`a%b_c\d`, `a\%b\_c\\d`},
	}
	for _, tt := range tests {
		got := clickhouse.EscapeLike(tt.input)
		if got != tt.want {
			t.Errorf("EscapeLike(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestPropertyCondition_Equals(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String("US"),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "coalesce(country, '') = ?"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 1 || cond.Args()[0] != "US" {
		t.Errorf("unexpected args: %v", cond.Args())
	}
}

func TestPropertyCondition_Contains(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("name"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS.Enum(),
		Value:    proto.String("test%val"),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "ifNull(CAST(custom_properties['name'] AS Nullable(String)), '') LIKE ?"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 1 || cond.Args()[0] != `%test\%val%` {
		t.Errorf("unexpected args: %v (expected escaped LIKE value)", cond.Args())
	}
}

func TestPropertyCondition_IsSet(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("email"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "ifNull(CAST(custom_properties['email'] AS Nullable(String)), '') != ''"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 0 {
		t.Errorf("expected no args for IS_SET, got: %v", cond.Args())
	}
}

func TestPropertyCondition_GTE_Numeric(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_GTE.Enum(),
		Value:    proto.String("42.5"),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "coalesce(CAST(variantElement(custom_properties['score'], 'Float64') AS Nullable(Float64)), CAST(variantElement(custom_properties['score'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(custom_properties['score'] AS Nullable(String)))) >= ?"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 1 || cond.Args()[0] != 42.5 {
		t.Errorf("unexpected args: %v", cond.Args())
	}
}

func TestPropertyCondition_GTE_InvalidNumeric(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_GTE.Enum(),
		Value:    proto.String("not-a-number"),
	}.Build()
	if _, err := clickhouse.PropertyCondition(f, "proj1"); err == nil {
		t.Fatal("expected error for non-numeric value with GTE operator")
	}
}

func TestPropertyCondition_In(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(),
		Values:   []string{"US", "UK", "CA"},
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "coalesce(country, '') IN (?, ?, ?)"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 3 {
		t.Errorf("expected 3 args, got %d: %v", len(cond.Args()), cond.Args())
	}
}

func TestPropertyCondition_NotEquals(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("status"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS.Enum(),
		Value:    proto.String("inactive"),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "ifNull(CAST(custom_properties['status'] AS Nullable(String)), '') != ?"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 1 || cond.Args()[0] != "inactive" {
		t.Errorf("unexpected args: %v", cond.Args())
	}
}

func TestPropertyCondition_NotContains(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("url"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS.Enum(),
		Value:    proto.String("admin"),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "ifNull(CAST(custom_properties['url'] AS Nullable(String)), '') NOT LIKE ?"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 1 || cond.Args()[0] != "%admin%" {
		t.Errorf("unexpected args: %v", cond.Args())
	}
}

func TestPropertyCondition_IsNotSet(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("email"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET.Enum(),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "ifNull(CAST(custom_properties['email'] AS Nullable(String)), '') = ''"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 0 {
		t.Errorf("expected no args for IS_NOT_SET, got: %v", cond.Args())
	}
}

func TestPropertyCondition_LTE(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("age"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_LTE.Enum(),
		Value:    proto.String("30"),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "coalesce(CAST(variantElement(custom_properties['age'], 'Float64') AS Nullable(Float64)), CAST(variantElement(custom_properties['age'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(custom_properties['age'] AS Nullable(String)))) <= ?"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 1 || cond.Args()[0] != float64(30) {
		t.Errorf("unexpected args: %v", cond.Args())
	}
}

func TestPropertyCondition_LT(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_LT.Enum(),
		Value:    proto.String("100"),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "coalesce(CAST(variantElement(custom_properties['score'], 'Float64') AS Nullable(Float64)), CAST(variantElement(custom_properties['score'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(custom_properties['score'] AS Nullable(String)))) < ?"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
}

func TestPropertyCondition_GT(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("revenue"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_GT.Enum(),
		Value:    proto.String("0"),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "coalesce(CAST(variantElement(custom_properties['revenue'], 'Float64') AS Nullable(Float64)), CAST(variantElement(custom_properties['revenue'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(custom_properties['revenue'] AS Nullable(String)))) > ?"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 1 || cond.Args()[0] != float64(0) {
		t.Errorf("unexpected args: %v", cond.Args())
	}
}

func TestPropertyCondition_NotIn(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN.Enum(),
		Values:   []string{"CN", "RU"},
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "coalesce(country, '') NOT IN (?, ?)"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 2 {
		t.Errorf("expected 2 args, got %d: %v", len(cond.Args()), cond.Args())
	}
}

func TestPropertyCondition_Unsupported(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("x"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_UNSPECIFIED.Enum(),
	}.Build()
	if _, err := clickhouse.PropertyCondition(f, "proj1"); err == nil {
		t.Fatal("expected error for unsupported operator")
	}
}

// bySession is a filter on $pathname that goes by where an event's session began or ended.
func bySession(source commonv1.PropertySource) *commonv1.PropertyFilter {
	return commonv1.PropertyFilter_builder{
		Property: proto.String("$pathname"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String("/pricing"),
		Source:   source.Enum(),
	}.Build()
}

// Of one event alone, a filter by its session can't be told. What doesn't look the sessions up has to say so: the event's
// own page would be another question, and nobody would notice.
func TestConditionsOfAnEvent_RefuseItsSession(t *testing.T) {
	for _, source := range []commonv1.PropertySource{
		commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY, commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT,
	} {
		f := bySession(source)
		own := []*commonv1.EventFilter{commonv1.EventFilter_builder{Kind: proto.String("purchase"), Filters: []*commonv1.PropertyFilter{f}}.Build()}
		for name, build := range map[string]func() (clickhouse.Condition, error){
			"PropertyCondition":               func() (clickhouse.Condition, error) { return clickhouse.PropertyCondition(f, "proj1") },
			"PropertyConditionAliased":        func() (clickhouse.Condition, error) { return clickhouse.PropertyConditionAliased(f, "proj1", "e") },
			"EventCondition":                  func() (clickhouse.Condition, error) { return clickhouse.EventCondition(own, "proj1") },
			"EventConditionAliased":           func() (clickhouse.Condition, error) { return clickhouse.EventConditionAliased(own, "proj1", "e") },
			"ProfilePropertyCondition":        func() (clickhouse.Condition, error) { return clickhouse.ProfilePropertyCondition(f) },
			"AutoPropertyConditionForMap":     func() (clickhouse.Condition, error) { return clickhouse.AutoPropertyConditionForMap(f, "m") },
			"AutoPropertyConditionForColumns": func() (clickhouse.Condition, error) { return clickhouse.AutoPropertyConditionForColumns(f, "c", "") },
		} {
			t.Run(name+"/"+source.String(), func(t *testing.T) {
				if cond, err := build(); err == nil {
					t.Errorf("got the condition %s, want an error", cond.SQL())
				}
			})
		}
	}
}

func TestNeverBoth(t *testing.T) {
	const (
		auto    = commonv1.PropertySource_PROPERTY_SOURCE_AUTO
		profile = commonv1.PropertySource_PROPERTY_SOURCE_PROFILE
		entry   = commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY
		exit    = commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT
	)
	onPage := func(path string, source commonv1.PropertySource) *commonv1.PropertyFilter {
		f := bySession(source)
		f.SetValue(path)
		return f
	}
	for _, tc := range []struct {
		name string
		f, g *commonv1.PropertyFilter
		want bool
	}{
		{"two pages of one event", onPage("/pricing", auto), onPage("/docs", auto), true},
		{"one page", onPage("/pricing", auto), onPage("/pricing", auto), false},
		{"of an event and of a person", onPage("/pricing", auto), onPage("/docs", profile), false},
		// A session that began on one page goes on to the other.
		{"of an event and of its session's first page", onPage("/pricing", auto), onPage("/docs", entry), false},
		{"of its session's last page and of an event", onPage("/pricing", exit), onPage("/docs", auto), false},
		{"of its session's two ends", onPage("/pricing", entry), onPage("/docs", exit), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := clickhouse.NeverBoth(tc.f, tc.g); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPropertyCondition_ProfileSource_Equals(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("plan"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String("pro"),
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql := cond.SQL()
	if !strings.Contains(sql, "distinct_id IN (") {
		t.Errorf("expected profile subquery, got: %s", sql)
	}
	// Post-identify events are keyed by external_id, so the identity set needs it.
	if !strings.Contains(sql, "SELECT [p.id, if(startsWith(p.external_id, 'anon-'), '', p.external_id)] AS dist_ids") {
		t.Errorf("expected both ids of a profile, got: %s", sql)
	}
	if !strings.Contains(sql, "UNION ALL") {
		t.Errorf("expected UNION ALL for aliases, got: %s", sql)
	}
	if !strings.Contains(sql, "SELECT pa.alias_id AS dist_id, argMax(pa.profile_id, pa.insert_time) AS profile_id") {
		t.Errorf("expected profile_aliases subquery, got: %s", sql)
	}
	if !strings.Contains(sql, "coalesce(CAST(properties.`plan` AS Nullable(String)), '')") {
		t.Errorf("expected JSON subcolumn read for profile property, got: %s", sql)
	}
	// Every read of profiles leaves a deleted one out, or an erased profile's
	// events would be back in every profile-filtered insight. The two that read the
	// property don't ask for an external_id: a profile without one still resolves by
	// its id and aliases, and only the empty id itself is dropped.
	const liveProfiles = "FROM profiles p FINAL WHERE p.project_id = ? AND p.is_deleted = 0 AND "
	if n := strings.Count(sql, liveProfiles+"coalesce(CAST(properties.`plan` AS Nullable(String)), '') = ?\n"); n != 2 {
		t.Errorf("expected 2 reads of the live profiles on the plan, got %d: %s", n, sql)
	}
	if !strings.Contains(sql, liveProfiles+"startsWith(p.external_id, 'anon-')\n") {
		t.Errorf("expected the external ids that can be an alias too, got: %s", sql)
	}
	if !strings.Contains(sql, "ARRAY JOIN dist_ids AS dist_id WHERE dist_id != ''") {
		t.Errorf("expected the empty id to be dropped, got: %s", sql)
	}
	// Exact args: [projectID, filterValue, projectID, projectID, projectID, filterValue]
	// Maps to: a profile's own ids (p.project_id=?, ...plan=?), aliases
	// (pa.project_id=?), external ids that can be one too (p.project_id=?), and
	// the owners of both (p.project_id=?, ...plan=?).
	args := cond.Args()
	wantArgs := []any{"proj_abc", "pro", "proj_abc", "proj_abc", "proj_abc", "pro"}
	if len(args) != len(wantArgs) {
		t.Fatalf("expected %d args, got %d: %v", len(wantArgs), len(args), args)
	}
	for i := range wantArgs {
		if args[i] != wantArgs[i] {
			t.Errorf("arg[%d] = %v, want %v", i, args[i], wantArgs[i])
		}
	}
}

func TestPropertyCondition_ProfileSource_IsSet(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("email"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(),
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql := cond.SQL()
	if !strings.Contains(sql, "distinct_id IN (") {
		t.Errorf("expected profile subquery, got: %s", sql)
	}
	if !strings.Contains(sql, "coalesce(CAST(properties.`email` AS Nullable(String)), '') != ''") {
		t.Errorf("expected IS_SET condition for profile property, got: %s", sql)
	}
	// Zero-arg operator: args are only projectIDs, one for each table read.
	args := cond.Args()
	wantArgs := []any{"proj_abc", "proj_abc", "proj_abc", "proj_abc"}
	if len(args) != len(wantArgs) {
		t.Fatalf("expected %d args, got %d: %v", len(wantArgs), len(args), args)
	}
	for i := range wantArgs {
		if args[i] != wantArgs[i] {
			t.Errorf("arg[%d] = %v, want %v", i, args[i], wantArgs[i])
		}
	}
}

// Somebody without the property, or without a profile, matches these four operators and no other.
// No lookup finds them, so the condition leaves out whoever doesn't match instead.
func TestPropertyCondition_ProfileSource_WithoutTheProperty(t *testing.T) {
	matched := []commonv1.FilterOperator{
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET,
	}
	for number, name := range commonv1.FilterOperator_name {
		operator := commonv1.FilterOperator(number)
		if operator == commonv1.FilterOperator_FILTER_OPERATOR_UNSPECIFIED {
			continue
		}
		t.Run(name, func(t *testing.T) {
			cond, err := clickhouse.PropertyConditionAliased(commonv1.PropertyFilter_builder{
				Property: proto.String("plan"), Operator: operator.Enum(), Value: proto.String("1"), Values: []string{"1", "2"},
				Source: commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
			}.Build(), "proj_abc", "e")
			if err != nil {
				t.Fatalf("PropertyConditionAliased: %v", err)
			}
			want := "e.distinct_id IN ("
			if slices.Contains(matched, operator) {
				want = "e.distinct_id NOT IN ("
			}
			if !strings.HasPrefix(cond.SQL(), want) {
				t.Errorf("doesn't start with %q: %s", want, cond.SQL())
			}
		})
	}
}

func TestPropertyCondition_ProfileSource_In(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("plan"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(),
		Values:   []string{"pro", "enterprise"},
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql := cond.SQL()
	if !strings.Contains(sql, "distinct_id IN (") {
		t.Errorf("expected profile subquery, got: %s", sql)
	}
	if !strings.Contains(sql, "coalesce(CAST(properties.`plan` AS Nullable(String)), '') IN (?, ?)") {
		t.Errorf("expected IN condition for profile property, got: %s", sql)
	}
	// Multi-value operator: (projectID, val1, val2) for a profile's own ids and
	// for the owners, with the aliases' and external ids' projectIDs in between.
	args := cond.Args()
	wantArgs := []any{"proj_abc", "pro", "enterprise", "proj_abc", "proj_abc", "proj_abc", "pro", "enterprise"}
	if len(args) != len(wantArgs) {
		t.Fatalf("expected %d args, got %d: %v", len(wantArgs), len(args), args)
	}
	for i := range wantArgs {
		if args[i] != wantArgs[i] {
			t.Errorf("arg[%d] = %v, want %v", i, args[i], wantArgs[i])
		}
	}
}

func TestPropertyCondition_ProfileSource_GTE(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_GTE.Enum(),
		Value:    proto.String("42.5"),
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql := cond.SQL()
	if !strings.Contains(sql, "distinct_id IN (") {
		t.Errorf("expected profile subquery, got: %s", sql)
	}
	if !strings.Contains(sql, "coalesce(properties.`score`.:Float64, CAST(properties.`score`.:Int64 AS Nullable(Float64)), toFloat64OrNull(properties.`score`.:String)) >= ?") {
		t.Errorf("expected typed numeric condition for profile property, got: %s", sql)
	}
	// Numeric operator: the same places, with the value as a number.
	args := cond.Args()
	wantArgs := []any{"proj_abc", 42.5, "proj_abc", "proj_abc", "proj_abc", 42.5}
	if len(args) != len(wantArgs) {
		t.Fatalf("expected %d args, got %d: %v", len(wantArgs), len(args), args)
	}
	for i := range wantArgs {
		if args[i] != wantArgs[i] {
			t.Errorf("arg[%d] = %v, want %v", i, args[i], wantArgs[i])
		}
	}
}

func TestPropertyCondition_ProfileSource_EmptyProjectID(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("plan"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String("pro"),
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
	}.Build()
	_, err := clickhouse.PropertyCondition(f, "")
	if err == nil {
		t.Fatal("expected error for empty projectID with profile source")
	}
	if !strings.Contains(err.Error(), "non-empty project ID") {
		t.Errorf("expected project ID error, got: %v", err)
	}
}

func TestPropertyCondition_ProfileSource_Aliased(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("plan"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String("pro"),
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
	}.Build()
	cond, err := clickhouse.PropertyConditionAliased(f, "proj_abc", "e")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql := cond.SQL()
	if !strings.Contains(sql, "e.distinct_id IN (") {
		t.Errorf("expected aliased profile subquery, got: %s", sql)
	}
	if !strings.Contains(sql, "SELECT p.id FROM profiles p FINAL WHERE") {
		t.Errorf("expected profile.id selection with alias, got: %s", sql)
	}
}

func TestAutoPropertyConditionForMap_Equals(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String("IN"),
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_AUTO.Enum(),
	}.Build()
	cond, err := clickhouse.AutoPropertyConditionForMap(f, "activity_summary.latest_auto_properties")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "coalesce(CAST(activity_summary.latest_auto_properties['$country'] AS Nullable(String)), '') = ?"
	if cond.SQL() != want {
		t.Fatalf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 1 || cond.Args()[0] != "IN" {
		t.Fatalf("unexpected args: %v", cond.Args())
	}
}

func TestAutoPropertyConditionForMap_GTE(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("$bot_score"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_GTE.Enum(),
		Value:    proto.String("30"),
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_AUTO.Enum(),
	}.Build()
	cond, err := clickhouse.AutoPropertyConditionForMap(f, "activity_summary.latest_auto_properties")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "coalesce(CAST(variantElement(activity_summary.latest_auto_properties['$bot_score'], 'Float64') AS Nullable(Float64)), CAST(variantElement(activity_summary.latest_auto_properties['$bot_score'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(activity_summary.latest_auto_properties['$bot_score'] AS Nullable(String)))) >= ?"
	if cond.SQL() != want {
		t.Fatalf("unexpected SQL: %s", cond.SQL())
	}
	if len(cond.Args()) != 1 || cond.Args()[0] != float64(30) {
		t.Fatalf("unexpected args: %v", cond.Args())
	}
}

func TestAutoPropertyConditionForMap_RejectsNonAutoSource(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String("IN"),
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM.Enum(),
	}.Build()
	if _, err := clickhouse.AutoPropertyConditionForMap(f, "activity_summary.latest_auto_properties"); err == nil {
		t.Fatal("expected error for unsupported source")
	}
}

func TestPropertyConditionAliased(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("$country"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String("US"),
	}.Build()
	cond, err := clickhouse.PropertyConditionAliased(f, "proj1", "e")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(cond.SQL(), "e.country") {
		t.Errorf("expected aliased promoted column, got: %s", cond.SQL())
	}
	if len(cond.Args()) != 1 || cond.Args()[0] != "US" {
		t.Errorf("unexpected args: %v", cond.Args())
	}
}

func TestEventCondition_NilSlice(t *testing.T) {
	cond, err := clickhouse.EventCondition(nil, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cond.IsZero() {
		t.Errorf("expected zero Condition for nil input, got SQL: %s", cond.SQL())
	}
}

func TestEventCondition_EmptySlice(t *testing.T) {
	cond, err := clickhouse.EventCondition([]*commonv1.EventFilter{}, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cond.IsZero() {
		t.Errorf("expected zero Condition for empty input, got SQL: %s", cond.SQL())
	}
}

func TestEventCondition_SingleKindOnly(t *testing.T) {
	cond, err := clickhouse.EventCondition([]*commonv1.EventFilter{commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()}, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(cond.SQL(), "kind = ?") {
		t.Errorf("expected kind clause, got: %s", cond.SQL())
	}
	if len(cond.Args()) != 1 || cond.Args()[0] != "page_view" {
		t.Errorf("expected [page_view], got: %v", cond.Args())
	}
}

func TestEventCondition_MultipleEvents(t *testing.T) {
	cond, err := clickhouse.EventCondition([]*commonv1.EventFilter{
		commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
		commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build(),
	}, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(cond.SQL(), " OR ") {
		t.Errorf("expected OR separator, got: %s", cond.SQL())
	}
	if strings.Count(cond.SQL(), "kind = ?") != 2 {
		t.Errorf("expected 2 kind clauses, got: %s", cond.SQL())
	}
	if len(cond.Args()) != 2 {
		t.Errorf("expected 2 args, got %d: %v", len(cond.Args()), cond.Args())
	}
}

func TestEventCondition_NilEvent(t *testing.T) {
	if _, err := clickhouse.EventCondition([]*commonv1.EventFilter{nil}, "proj1"); err == nil {
		t.Fatal("expected error for nil EventFilter")
	} else if !strings.Contains(err.Error(), "event filter is nil") {
		t.Errorf("expected nil event filter error, got: %v", err)
	}
}

func TestEventCondition_MultipleWithEmptyFilter(t *testing.T) {
	if _, err := clickhouse.EventCondition([]*commonv1.EventFilter{
		commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
		{},
	}, "proj1"); err == nil {
		t.Fatal("expected error for empty EventFilter in multi-event list")
	} else if !strings.Contains(err.Error(), "event[1]") {
		t.Errorf("expected error to include event index, got: %v", err)
	}
}

func TestEventConditionAliased(t *testing.T) {
	cond, err := clickhouse.EventConditionAliased([]*commonv1.EventFilter{
		commonv1.EventFilter_builder{
			Kind: proto.String("page_view"),
			Filters: []*commonv1.PropertyFilter{
				commonv1.PropertyFilter_builder{Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("US")}.Build(),
			},
		}.Build(),
	}, "proj1", "e")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql := cond.SQL()
	if !strings.Contains(sql, "e.kind = ?") {
		t.Errorf("expected aliased kind 'e.kind = ?', got: %s", sql)
	}
	if !strings.Contains(sql, "e.country") {
		t.Errorf("expected aliased promoted column 'e.country', got: %s", sql)
	}
}

func TestPropertyConditionAliased_NotBetween(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("amount"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN.Enum(),
		Values:   []string{"10", "50"},
	}.Build()
	cond, err := clickhouse.PropertyConditionAliased(f, "proj1", "e")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "(coalesce(CAST(variantElement(e.custom_properties['amount'], 'Float64') AS Nullable(Float64)), CAST(variantElement(e.custom_properties['amount'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(e.custom_properties['amount'] AS Nullable(String)))) < ? OR coalesce(CAST(variantElement(e.custom_properties['amount'], 'Float64') AS Nullable(Float64)), CAST(variantElement(e.custom_properties['amount'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(e.custom_properties['amount'] AS Nullable(String)))) > ?)"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL:\n got: %s\nwant: %s", cond.SQL(), want)
	}
	if len(cond.Args()) != 2 {
		t.Fatalf("expected 2 args, got %d: %v", len(cond.Args()), cond.Args())
	}
	if cond.Args()[0] != float64(10) || cond.Args()[1] != float64(50) {
		t.Errorf("args = %v, want [10 50]", cond.Args())
	}
}

func TestPropertyCondition_Between(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("amount"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN.Enum(),
		Values:   []string{"10", "50"},
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "(coalesce(CAST(variantElement(custom_properties['amount'], 'Float64') AS Nullable(Float64)), CAST(variantElement(custom_properties['amount'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(custom_properties['amount'] AS Nullable(String)))) >= ? AND coalesce(CAST(variantElement(custom_properties['amount'], 'Float64') AS Nullable(Float64)), CAST(variantElement(custom_properties['amount'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(custom_properties['amount'] AS Nullable(String)))) <= ?)"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL:\n got: %s\nwant: %s", cond.SQL(), want)
	}
	if len(cond.Args()) != 2 {
		t.Fatalf("expected 2 args, got %d: %v", len(cond.Args()), cond.Args())
	}
	if cond.Args()[0] != float64(10) || cond.Args()[1] != float64(50) {
		t.Errorf("args = %v, want [10 50]", cond.Args())
	}
}

func TestPropertyCondition_NotBetween(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("amount"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN.Enum(),
		Values:   []string{"10", "50"},
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "(coalesce(CAST(variantElement(custom_properties['amount'], 'Float64') AS Nullable(Float64)), CAST(variantElement(custom_properties['amount'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(custom_properties['amount'] AS Nullable(String)))) < ? OR coalesce(CAST(variantElement(custom_properties['amount'], 'Float64') AS Nullable(Float64)), CAST(variantElement(custom_properties['amount'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(custom_properties['amount'] AS Nullable(String)))) > ?)"
	if cond.SQL() != want {
		t.Errorf("unexpected SQL:\n got: %s\nwant: %s", cond.SQL(), want)
	}
	if len(cond.Args()) != 2 {
		t.Fatalf("expected 2 args, got %d: %v", len(cond.Args()), cond.Args())
	}
	if cond.Args()[0] != float64(10) || cond.Args()[1] != float64(50) {
		t.Errorf("args = %v, want [10 50]", cond.Args())
	}
}

func TestPropertyCondition_Between_Errors(t *testing.T) {
	tests := []struct {
		name        string
		operator    commonv1.FilterOperator
		values      []string
		wantErrFrag string
	}{
		{
			name:        "between_too_few",
			operator:    commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN,
			values:      []string{"10"},
			wantErrFrag: "exactly 2 values",
		},
		{
			name:        "between_too_many",
			operator:    commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN,
			values:      []string{"10", "50", "90"},
			wantErrFrag: "exactly 2 values",
		},
		{
			name:        "between_invalid_min",
			operator:    commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN,
			values:      []string{"abc", "99"},
			wantErrFrag: "invalid numeric value",
		},
		{
			name:        "between_invalid_max",
			operator:    commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN,
			values:      []string{"10", "xyz"},
			wantErrFrag: "invalid numeric value",
		},
		{
			name:        "not_between_too_few",
			operator:    commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN,
			values:      []string{},
			wantErrFrag: "exactly 2 values",
		},
		{
			name:        "not_between_too_many",
			operator:    commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN,
			values:      []string{"10", "50", "90"},
			wantErrFrag: "exactly 2 values",
		},
		{
			name:        "not_between_invalid_min",
			operator:    commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN,
			values:      []string{"abc", "99"},
			wantErrFrag: "invalid numeric value",
		},
		{
			name:        "not_between_invalid_max",
			operator:    commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN,
			values:      []string{"10", "xyz"},
			wantErrFrag: "invalid numeric value",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := commonv1.PropertyFilter_builder{
				Property: proto.String("amount"),
				Operator: tt.operator.Enum(),
				Values:   tt.values,
			}.Build()
			_, err := clickhouse.PropertyCondition(f, "proj1")
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErrFrag)
			}
			if !strings.Contains(err.Error(), tt.wantErrFrag) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tt.wantErrFrag)
			}
		})
	}
}

// TestPropertyCondition_ProfileSource_OperatorRouting exercises every
// FilterOperator against PROFILE source to pin profilePropertyOperatorCondition's
// routing table. Numeric operators (LT/GT/LTE/GTE/BETWEEN/NOT_BETWEEN) must
// route to the typed JSON subcolumn projection; string-shaped operators
// (NOT_EQUALS/CONTAINS/NOT_CONTAINS/NOT_IN) must route to the
// Nullable(String)-coalesced projection.
func TestPropertyCondition_ProfileSource_OperatorRouting(t *testing.T) {
	const stringExpr = "coalesce(CAST(properties.`p` AS Nullable(String)), '')"
	const numericExpr = "coalesce(properties.`p`.:Float64, CAST(properties.`p`.:Int64 AS Nullable(Float64)), toFloat64OrNull(properties.`p`.:String))"

	tests := []struct {
		name     string
		operator commonv1.FilterOperator
		value    string
		values   []string
		// fragment that must appear in the produced inner SQL.
		wantFragment string
	}{
		{
			name:         "NOT_EQUALS routes to string projection",
			operator:     commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS,
			value:        "free",
			wantFragment: stringExpr + " != ?",
		},
		{
			name:         "CONTAINS routes to string projection",
			operator:     commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS,
			value:        "ent",
			wantFragment: stringExpr + " LIKE ?",
		},
		{
			name:         "NOT_CONTAINS routes to string projection",
			operator:     commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS,
			value:        "ent",
			wantFragment: stringExpr + " NOT LIKE ?",
		},
		{
			name:         "NOT_IN routes to string projection",
			operator:     commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN,
			values:       []string{"a", "b"},
			wantFragment: stringExpr + " NOT IN (?, ?)",
		},
		{
			name:         "LT routes to typed numeric projection",
			operator:     commonv1.FilterOperator_FILTER_OPERATOR_LT,
			value:        "10",
			wantFragment: numericExpr + " < ?",
		},
		{
			name:         "GT routes to typed numeric projection",
			operator:     commonv1.FilterOperator_FILTER_OPERATOR_GT,
			value:        "10",
			wantFragment: numericExpr + " > ?",
		},
		{
			name:         "LTE routes to typed numeric projection",
			operator:     commonv1.FilterOperator_FILTER_OPERATOR_LTE,
			value:        "10",
			wantFragment: numericExpr + " <= ?",
		},
		{
			name:         "NOT_BETWEEN routes to typed numeric projection",
			operator:     commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN,
			values:       []string{"10", "50"},
			wantFragment: "(" + numericExpr + " < ? OR " + numericExpr + " > ?)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := commonv1.PropertyFilter_builder{
				Property: proto.String("p"),
				Operator: tt.operator.Enum(),
				Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
			}.Build()
			if tt.value != "" {
				f.SetValue(tt.value)
			}
			if tt.values != nil {
				f.SetValues(tt.values)
			}
			cond, err := clickhouse.PropertyCondition(f, "proj_abc")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			sql := cond.SQL()
			if !strings.Contains(sql, tt.wantFragment) {
				t.Errorf("expected fragment %q in:\n%s", tt.wantFragment, sql)
			}
		})
	}
}

func TestPropertyCondition_ProfileSource_Between(t *testing.T) {
	f := commonv1.PropertyFilter_builder{
		Property: proto.String("score"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN.Enum(),
		Values:   []string{"10", "50"},
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
	}.Build()
	cond, err := clickhouse.PropertyCondition(f, "proj_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sql := cond.SQL()
	if !strings.Contains(sql, "distinct_id IN (") {
		t.Errorf("expected profile subquery, got: %s", sql)
	}
	if !strings.Contains(sql, "coalesce(properties.`score`.:Float64, CAST(properties.`score`.:Int64 AS Nullable(Float64)), toFloat64OrNull(properties.`score`.:String))") {
		t.Errorf("expected typed numeric condition for profile property, got: %s", sql)
	}
	args := cond.Args()
	wantArgs := []any{"proj_abc", float64(10), float64(50), "proj_abc", "proj_abc", "proj_abc", float64(10), float64(50)}
	if len(args) != len(wantArgs) {
		t.Fatalf("expected %d args, got %d: %v", len(wantArgs), len(args), args)
	}
	for i := range wantArgs {
		if args[i] != wantArgs[i] {
			t.Errorf("arg[%d] = %v, want %v", i, args[i], wantArgs[i])
		}
	}
}
