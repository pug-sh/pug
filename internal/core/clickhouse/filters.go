package clickhouse

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

// profilePropertyNamePattern mirrors the regex on common.v1.PropertyFilter.property
// and common.v1.GetPropertyValuesRequest.property_key. Kept in lockstep with the
// proto definitions so direct callers bypassing the RPC interceptor get the same
// validation as RPC callers. The SAFETY contract on profilePropertyPath relies
// on this exact pattern (no backticks, no whitespace, no empty segments).
var profilePropertyNamePattern = regexp.MustCompile(`^\$?[a-zA-Z0-9_-]+(\.[a-zA-Z0-9_-]+)*$`)

// PropertyExpr returns the string expression for an event property: a $ key via
// AutoPropertyProjectionFor, any other key from custom_properties alone (see
// insights.md, Insights Filter Model). An absent key reads as the empty string.
// A key in copiedPropertyColumns, screenName or $appVersion, reads the column
// ClickHouse copies it into instead, which holds the same text.
//
// SAFETY: The name is interpolated directly into SQL (not parameterized) because ClickHouse
// map key access requires it. Callers MUST ensure name is validated before calling this function.
// At the RPC boundary, proto validation enforces the pattern ^\$?[a-zA-Z0-9_.-]+$ which
// prevents SQL injection characters. Internal callers outside the RPC chain must validate separately.
func PropertyExpr(name string) string {
	return propertyExpr(name, "")
}

// PropertyExprAliased is PropertyExpr with event table column references
// prefixed by the given table alias. Used in JOINed CTEs where bare column
// names are ambiguous. The same SAFETY contract as PropertyExpr applies.
func PropertyExprAliased(name, alias string) string {
	return propertyExpr(name, alias)
}

// propertyExpr reads a key with a copied column (copiedPropertyColumns) from
// that column, whose text is the map read's, and any other key from where
// ingest stores it (mapPropertyExpr).
func propertyExpr(name, alias string) string {
	if col, ok := copiedPropertyColumns[name]; ok {
		return tablePrefix(alias) + col
	}
	return mapPropertyExpr(name, alias)
}

// mapPropertyExpr is propertyExpr without the copied columns: a $ key from its
// promoted column or the auto_properties map, any other key from
// custom_properties. Each copied column is MATERIALIZED with exactly this read.
func mapPropertyExpr(name, alias string) string {
	if strings.HasPrefix(name, "$") {
		return AutoPropertyProjectionFor(name, alias).StringSQL
	}
	// toString would turn an absent key into a display placeholder, not NULL.
	return fmt.Sprintf("ifNull(CAST(%scustom_properties['%s'] AS Nullable(String)), '')", tablePrefix(alias), name)
}

// propertyNumericExpr returns a Nullable(Float64) expression for numeric
// operators. A $ key with no numeric form, a promoted bool, falls through to
// custom_properties, which never holds a $ key, so it reads NULL.
//
// A key in copiedPropertyColumns reads its map here too: its column holds
// text, and with precise_float_parsing off, ClickHouse's default before 26.7,
// a number's text can read back as another Float64 (1.7091 as
// 1.7090999999999998), while the map's typed slot holds the number itself
// (TestIntegrationCopiedKeysNumericFilters).
func propertyNumericExpr(name, alias string) string {
	if proj := AutoPropertyProjectionFor(name, alias); proj.NumericSQL != "" {
		return proj.NumericSQL
	}
	prefix := tablePrefix(alias)
	return fmt.Sprintf(
		"coalesce(CAST(variantElement(%scustom_properties['%s'], 'Float64') AS Nullable(Float64)), CAST(variantElement(%scustom_properties['%s'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(%scustom_properties['%s'] AS Nullable(String))))",
		prefix, name, prefix, name, prefix, name,
	)
}

// ValidateProfilePropertyName rejects names that would produce malformed or
// unsafe SQL when interpolated into profilePropertyPath. Mirrors the regex on
// common.v1.PropertyFilter.property byte-for-byte so direct callers (workers,
// scripts) bypassing the proto interceptor get the same defense the RPC layer
// provides. The SAFETY contract on profilePropertyPath depends on this
// equivalence holding.
func ValidateProfilePropertyName(name string) error {
	if name == "" {
		return errors.New("profile property name must not be empty")
	}
	if !profilePropertyNamePattern.MatchString(name) {
		return fmt.Errorf("profile property name %q does not match %s", name, profilePropertyNamePattern)
	}
	return nil
}

// profilePropertyPath splits `name` on `.` and joins with backtick-quoted
// segments under `properties.` (e.g. "address.city" becomes properties.`address`.`city`).
//
// Backticks are required because the proto pattern permits characters ($, -)
// that CH's bare-identifier parser rejects or misinterprets ('-' as subtraction).
// Bracket access (properties['k']) is not used on JSON-typed columns; dot-path
// access is the documented mechanism for reading typed/dynamic subcolumns.
//
// SAFETY: segments are interpolated inside backtick delimiters. The proto regex
// forbids backticks in property names. Callers MUST validate `name` via
// ValidateProfilePropertyName (or the proto regex on PropertyFilter.property /
// GetPropertyValuesRequest.property_key) before calling.
func profilePropertyPath(name string) string {
	segments := strings.Split(name, ".")
	for i, s := range segments {
		segments[i] = "`" + s + "`"
	}
	return "properties." + strings.Join(segments, ".")
}

// ProfilePropertyExpr returns the string-projecting ClickHouse expression for
// a profile property. profilePropertyOperatorCondition routes operators
// between this and ProfilePropertyNumericExpr.
//
// CAST to Nullable(String) coerces typed subcolumns (Float64, Int64, Bool) to
// their string representation; the empty-string coalesce maps missing paths
// (subcolumn NULL) back to empty so IS_NOT_SET still matches absent keys.
func ProfilePropertyExpr(name string) string {
	return fmt.Sprintf("coalesce(CAST(%s AS Nullable(String)), '')", profilePropertyPath(name))
}

// ProfilePropertyNumericExpr returns the Nullable(Float64) projection of a
// profile property for numeric operators. JSON typed subcolumns (.:Float64,
// .:Int64, .:String) are strict: they return the value only if the path is
// stored as exactly that type, NULL otherwise.
//
// The coalesce ladder mirrors propertyNumericExpr's leniency for events:
// Float64 storage wins, then Int64 cast up to Float64, then a final re-parse of
// String-stored numerics (for clients that stringify numbers like
// {"ltv": "1234"}). The strict typed projections intentionally exclude Bool:
// a property stored as true/false is not meaningfully comparable to a numeric
// threshold, and CH's direct CAST(JSON AS Float64) would coerce Bool to 1/0
// with surprising filter results.
func ProfilePropertyNumericExpr(name string) string {
	path := profilePropertyPath(name)
	return fmt.Sprintf(
		"coalesce(%s.:Float64, CAST(%s.:Int64 AS Nullable(Float64)), toFloat64OrNull(%s.:String))",
		path, path, path,
	)
}

func autoPropertyMapExpr(mapExpr, name string) string {
	return fmt.Sprintf("coalesce(CAST(%s['%s'] AS Nullable(String)), '')", mapExpr, name)
}

func autoPropertyMapNumericExpr(mapExpr, name string) string {
	return fmt.Sprintf(
		"coalesce(CAST(variantElement(%s['%s'], 'Float64') AS Nullable(Float64)), CAST(variantElement(%s['%s'], 'Int64') AS Nullable(Float64)), toFloat64OrNull(CAST(%s['%s'] AS Nullable(String))))",
		mapExpr, name, mapExpr, name, mapExpr, name,
	)
}

// EscapeLike escapes ClickHouse LIKE metacharacters in a value.
func EscapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// PropertyCondition builds a typed query Condition for a PropertyFilter.
// Dispatches to profileFilterCondition when source is PROPERTY_SOURCE_PROFILE.
// For profile filters, projectID is required to build the IN subquery. It fails
// for a filter by an event's session (OfSession), which needs a SessionLookUp.
func PropertyCondition(f *commonv1.PropertyFilter, projectID string) (Condition, error) {
	return propertyCondition(f, projectID, "")
}

// PropertyConditionAliased builds a typed query Condition for a PropertyFilter,
// prefixing event column references with the given table alias.
// Dispatches to profileFilterCondition when source is PROPERTY_SOURCE_PROFILE.
func PropertyConditionAliased(f *commonv1.PropertyFilter, projectID, alias string) (Condition, error) {
	return propertyCondition(f, projectID, alias)
}

// ProfilePropertyCondition builds a Condition for profile JSON properties stored
// in the ClickHouse profiles table. Only PROFILE and UNSPECIFIED sources are
// accepted.
func ProfilePropertyCondition(f *commonv1.PropertyFilter) (Condition, error) {
	// The case list is the allowlist; anything else is rejected.
	//exhaustive:ignore
	switch f.GetSource() {
	case commonv1.PropertySource_PROPERTY_SOURCE_UNSPECIFIED, commonv1.PropertySource_PROPERTY_SOURCE_PROFILE:
	default:
		return Condition{}, fmt.Errorf("unsupported profile filter source: %v", f.GetSource())
	}
	if err := ValidateProfilePropertyName(f.GetProperty()); err != nil {
		return Condition{}, err
	}
	return profilePropertyOperatorCondition(f)
}

// profilePropertyOperatorCondition routes profile property operators to typed
// expressions via routeOperator. Numeric operators read the Nullable(Float64)
// projection directly; everything else flows through the string-coalesced
// projection used for =/LIKE/IN/IS_SET semantics.
func profilePropertyOperatorCondition(f *commonv1.PropertyFilter) (Condition, error) {
	return routeOperator(f, ProfilePropertyExpr(f.GetProperty()), ProfilePropertyNumericExpr(f.GetProperty()))
}

// AutoPropertyConditionForMap builds a Condition for auto-properties already
// materialized into a Map(String, Variant(...)) column on a user/profile summary row.
func AutoPropertyConditionForMap(f *commonv1.PropertyFilter, mapExpr string) (Condition, error) {
	// The case list is the allowlist; anything else is rejected.
	//exhaustive:ignore
	switch f.GetSource() {
	case commonv1.PropertySource_PROPERTY_SOURCE_UNSPECIFIED, commonv1.PropertySource_PROPERTY_SOURCE_AUTO:
	default:
		return Condition{}, fmt.Errorf("unsupported auto filter source: %v", f.GetSource())
	}
	return routeOperator(f, autoPropertyMapExpr(mapExpr, f.GetProperty()), autoPropertyMapNumericExpr(mapExpr, f.GetProperty()))
}

// AutoPropertyConditionForColumns builds a Condition for auto-properties that
// have already been materialized into dedicated string / numeric expressions.
// numericExpr may be empty for fields that have no numeric projection
// (e.g. $browser); numeric operators against such fields return an error.
func AutoPropertyConditionForColumns(f *commonv1.PropertyFilter, stringExpr, numericExpr string) (Condition, error) {
	// The case list is the allowlist; anything else is rejected.
	//exhaustive:ignore
	switch f.GetSource() {
	case commonv1.PropertySource_PROPERTY_SOURCE_UNSPECIFIED, commonv1.PropertySource_PROPERTY_SOURCE_AUTO:
	default:
		return Condition{}, fmt.Errorf("unsupported auto filter source: %v", f.GetSource())
	}
	if isNumericOperator(f.GetOperator()) && numericExpr == "" {
		return Condition{}, fmt.Errorf("numeric auto filter is not supported for property %q", f.GetProperty())
	}
	return routeOperator(f, stringExpr, numericExpr)
}

func propertyCondition(f *commonv1.PropertyFilter, projectID, alias string) (Condition, error) {
	if f.GetSource() == commonv1.PropertySource_PROPERTY_SOURCE_PROFILE {
		return profileFilterCondition(projectID, f, alias)
	}
	if OfSession(f) {
		// Read off the event, it would silently keep other events than it asks for.
		return Condition{}, errors.New("an event alone doesn't say where its session began or ended")
	}
	return eventPropertyCondition(f, alias)
}

// eventPropertyCondition builds a Condition for auto/custom event property filters.
func eventPropertyCondition(f *commonv1.PropertyFilter, alias string) (Condition, error) {
	return routeOperator(f, propertyExpr(f.GetProperty(), alias), propertyNumericExpr(f.GetProperty(), alias))
}

// isNumericOperator reports whether op routes to a typed numeric projection
// (LTE/GTE/LT/GT, BETWEEN, NOT_BETWEEN). All other operators (=, !=, LIKE,
// IN, IS_SET, ...) use the string-coalesced projection.
func isNumericOperator(op commonv1.FilterOperator) bool {
	switch op {
	case commonv1.FilterOperator_FILTER_OPERATOR_LTE,
		commonv1.FilterOperator_FILTER_OPERATOR_GTE,
		commonv1.FilterOperator_FILTER_OPERATOR_LT,
		commonv1.FilterOperator_FILTER_OPERATOR_GT,
		commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN:
		return true
	case commonv1.FilterOperator_FILTER_OPERATOR_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_SET,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET,
		commonv1.FilterOperator_FILTER_OPERATOR_IN,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN:
		return false
	}
	return false
}

// routeOperator dispatches a PropertyFilter to either the numeric (typed) or
// string (coalesced) condition builders based on the operator class. Callers
// pre-compute both projections; adding a new FilterOperator only requires
// updating isNumericOperator and this switch (or operatorCondition for string
// operators), not every per-source caller.
func routeOperator(f *commonv1.PropertyFilter, stringExpr, numericExpr string) (Condition, error) {
	switch f.GetOperator() {
	case commonv1.FilterOperator_FILTER_OPERATOR_LTE,
		commonv1.FilterOperator_FILTER_OPERATOR_GTE,
		commonv1.FilterOperator_FILTER_OPERATOR_LT,
		commonv1.FilterOperator_FILTER_OPERATOR_GT:
		return numericCond(numericExpr, numericSQLComparator(f.GetOperator()), f, false)
	case commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN:
		return betweenCond(numericExpr, f, false)
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN:
		return betweenCond(numericExpr, f, true)
	case commonv1.FilterOperator_FILTER_OPERATOR_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_SET,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET,
		commonv1.FilterOperator_FILTER_OPERATOR_IN,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN:
		return operatorCondition(stringExpr, f)
	default:
		return operatorCondition(stringExpr, f)
	}
}

// profileFilterCondition builds a Condition that filters events by matching profile properties.
// The alias only prefixes the outer distinct_id reference; subquery columns reference
// profiles/profile_aliases tables directly and are unaffected by the alias.
//
// A filter that matches somebody without the property, such as "is not", matches
// somebody without a profile too, as it does in a list of people. No lookup finds
// them, so it looks up who doesn't match and leaves those out: NOT IN, over
// NOT <prop_op>. So a filter and its opposite share everybody out between them.
//
// The set is the full identity set of every profile it looks up: id,
// external_id, and alias ids. It restates profiles.IdentityUnionCTE's id
// sources rather than referencing it: a Condition is a self-contained fragment
// with no CTE to register against, and the property predicate filters profiles
// before the union. Keep the id sources in step.
//
// Like the CTE, it reads a profile's latest row and an alias's latest profile.
// The rows they replaced stay in the tables, a profile's until the parts merge
// and an alias's for good, and would count somebody by what they were.
//
// Of an id that is one profile's external_id and another's alias, the profile
// with the smaller id is the owner, as in the CTE. An alias always starts with
// "anon-", so only such external ids are looked up beside the aliases. An alias
// of a deleted profile still claims its id here until the erasure deletes it,
// where the CTE ignores it at once.
//
// It generates: [alias.]distinct_id [NOT] IN (
//
//	SELECT dist_id FROM (
//	    SELECT [p.id, if(startsWith(p.external_id, 'anon-'), '', p.external_id)] AS dist_ids
//	    FROM profiles p FINAL WHERE p.project_id=? AND p.is_deleted=0 AND <prop_op>
//	) ARRAY JOIN dist_ids AS dist_id WHERE dist_id != ''
//	UNION ALL
//	SELECT dist_id FROM (
//	    SELECT pa.alias_id AS dist_id, argMax(pa.profile_id, pa.insert_time) AS profile_id
//	    FROM profile_aliases pa WHERE pa.project_id=? GROUP BY pa.alias_id
//	    UNION ALL
//	    SELECT p.external_id, p.id
//	    FROM profiles p FINAL WHERE p.project_id=? AND p.is_deleted=0 AND startsWith(p.external_id, 'anon-')
//	) GROUP BY dist_id HAVING min(profile_id) IN (
//	    SELECT p.id FROM profiles p FINAL WHERE p.project_id=? AND p.is_deleted=0 AND <prop_op>
//	)
//
// )
//
// The non-empty guard goes by id, mirroring IdentityUnionCTE's per-value
// arrayFilter: an anonymous profile (empty external_id) still resolves through
// its own id and aliases. The two ids of a row take the ARRAY JOIN clause, since
// ClickHouse refuses the arrayJoin() function in a query that it may cache.
func profileFilterCondition(projectID string, f *commonv1.PropertyFilter, alias string) (Condition, error) {
	if projectID == "" {
		return Condition{}, errors.New("profile property filter requires a non-empty project ID")
	}

	innerCond, err := profilePropertyOperatorCondition(f)
	if err != nil {
		return Condition{}, err
	}
	membership := "IN"
	if MatchesNoValue(f) {
		membership, innerCond = "NOT IN", RawCond("NOT ("+innerCond.SQL()+")", innerCond.Args()...)
	}

	distinctIDCol := "distinct_id"
	if alias != "" {
		distinctIDCol = alias + ".distinct_id"
	}

	sql := fmt.Sprintf(`%[1]s %[2]s (
		SELECT dist_id FROM (
			SELECT [p.id, if(startsWith(p.external_id, 'anon-'), '', p.external_id)] AS dist_ids
			FROM profiles p FINAL WHERE p.project_id = ? AND p.is_deleted = 0 AND %[3]s
		) ARRAY JOIN dist_ids AS dist_id WHERE dist_id != ''
		UNION ALL
		SELECT dist_id FROM (
			SELECT pa.alias_id AS dist_id, argMax(pa.profile_id, pa.insert_time) AS profile_id
			FROM profile_aliases pa WHERE pa.project_id = ? GROUP BY pa.alias_id
			UNION ALL
			SELECT p.external_id, p.id
			FROM profiles p FINAL WHERE p.project_id = ? AND p.is_deleted = 0 AND startsWith(p.external_id, 'anon-')
		) GROUP BY dist_id HAVING min(profile_id) IN (
			SELECT p.id FROM profiles p FINAL WHERE p.project_id = ? AND p.is_deleted = 0 AND %[3]s
		)
	)`, distinctIDCol, membership, innerCond.SQL())
	args := slices.Concat([]any{projectID}, innerCond.Args(), []any{projectID, projectID, projectID}, innerCond.Args())

	if n := strings.Count(sql, "?"); n != len(args) {
		return Condition{}, fmt.Errorf("internal: filter placeholder count mismatch (%d != %d)", n, len(args))
	}
	return RawCond(sql, args...), nil
}

// MatchesNoValue reports whether f matches somebody without the property, who reads as the empty
// string. The proto rules allow an empty string in a list of values and refuse one as the only value.
func MatchesNoValue(f *commonv1.PropertyFilter) bool {
	switch f.GetOperator() {
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET:
		return true
	case commonv1.FilterOperator_FILTER_OPERATOR_IN:
		return slices.Contains(f.GetValues(), "")
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN:
		return !slices.Contains(f.GetValues(), "")
	case commonv1.FilterOperator_FILTER_OPERATOR_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_SET,
		commonv1.FilterOperator_FILTER_OPERATOR_LTE,
		commonv1.FilterOperator_FILTER_OPERATOR_GTE,
		commonv1.FilterOperator_FILTER_OPERATOR_LT,
		commonv1.FilterOperator_FILTER_OPERATOR_GT,
		commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN:
		return false
	}
	return false
}

// NeverBoth reports whether no event can pass both f and g, since they want two things of the same property. It
// doesn't compare numbers, and what it can't tell it takes for possible.
func NeverBoth(f, g *commonv1.PropertyFilter) bool {
	if f.GetProperty() != g.GetProperty() || !OfEvent(f) || !OfEvent(g) {
		return false
	}
	return passesNoneOf(f, g) || passesNoneOf(g, f)
}

// passesNoneOf reports whether f passes none of the values that g does.
func passesNoneOf(f, g *commonv1.PropertyFilter) bool {
	switch g.GetOperator() {
	case commonv1.FilterOperator_FILTER_OPERATOR_EQUALS:
		return !Passes(f, g.GetValue())
	case commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET:
		return !Passes(f, "")
	case commonv1.FilterOperator_FILTER_OPERATOR_IN:
		return !slices.ContainsFunc(g.GetValues(), func(value string) bool { return Passes(f, value) })
	case commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS:
		return f.GetOperator() == commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS && strings.Contains(g.GetValue(), f.GetValue())
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_SET,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN,
		commonv1.FilterOperator_FILTER_OPERATOR_LTE,
		commonv1.FilterOperator_FILTER_OPERATOR_GTE,
		commonv1.FilterOperator_FILTER_OPERATOR_LT,
		commonv1.FilterOperator_FILTER_OPERATOR_GT,
		commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN:
		return false
	}
	return false
}

// Passes reports whether an event whose property is value, "" for one without it, passes f, as operatorCondition has
// ClickHouse do. A filter by numbers passes every value here.
func Passes(f *commonv1.PropertyFilter, value string) bool {
	switch f.GetOperator() {
	case commonv1.FilterOperator_FILTER_OPERATOR_EQUALS:
		return value == f.GetValue()
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS:
		return value != f.GetValue()
	case commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS:
		return strings.Contains(value, f.GetValue())
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS:
		return !strings.Contains(value, f.GetValue())
	case commonv1.FilterOperator_FILTER_OPERATOR_IS_SET:
		return value != ""
	case commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET:
		return value == ""
	case commonv1.FilterOperator_FILTER_OPERATOR_IN:
		return slices.Contains(f.GetValues(), value)
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN:
		return !slices.Contains(f.GetValues(), value)
	case commonv1.FilterOperator_FILTER_OPERATOR_LTE,
		commonv1.FilterOperator_FILTER_OPERATOR_GTE,
		commonv1.FilterOperator_FILTER_OPERATOR_LT,
		commonv1.FilterOperator_FILTER_OPERATOR_GT,
		commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN:
		return true
	}
	return true
}

func numericSQLComparator(op commonv1.FilterOperator) string {
	switch op {
	case commonv1.FilterOperator_FILTER_OPERATOR_LTE:
		return "<="
	case commonv1.FilterOperator_FILTER_OPERATOR_GTE:
		return ">="
	case commonv1.FilterOperator_FILTER_OPERATOR_LT:
		return "<"
	case commonv1.FilterOperator_FILTER_OPERATOR_GT:
		return ">"
	case commonv1.FilterOperator_FILTER_OPERATOR_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS,
		commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_SET,
		commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET,
		commonv1.FilterOperator_FILTER_OPERATOR_IN,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN,
		commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN,
		commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN:
		return ""
	default:
		return ""
	}
}

// numericCond parses the filter value as float64 and builds a numeric comparison.
// An empty prop or op would splice into malformed SQL and surface as an internal
// error at query time, so reject it here instead.
func numericCond(prop, op string, f *commonv1.PropertyFilter, parse bool) (Condition, error) {
	if prop == "" || op == "" {
		return Condition{}, fmt.Errorf("no numeric expression for operator %v", f.GetOperator())
	}
	n, err := strconv.ParseFloat(f.GetValue(), 64)
	if err != nil {
		return Condition{}, fmt.Errorf("invalid numeric value %q for operator %v: %w", f.GetValue(), f.GetOperator(), err)
	}
	if parse {
		prop = "toFloat64OrNull(" + prop + ")"
	}
	return RawCond(prop+" "+op+" ?", n), nil
}

func betweenCond(prop string, f *commonv1.PropertyFilter, negate bool) (Condition, error) {
	opName := "BETWEEN"
	if negate {
		opName = "NOT_BETWEEN"
	}
	if len(f.GetValues()) != 2 {
		return Condition{}, fmt.Errorf("%s operator requires exactly 2 values for property %q, got %d", opName, f.GetProperty(), len(f.GetValues()))
	}

	min, err := strconv.ParseFloat(f.GetValues()[0], 64)
	if err != nil {
		return Condition{}, fmt.Errorf("invalid numeric value %q for operator %v: %w", f.GetValues()[0], f.GetOperator(), err)
	}
	max, err := strconv.ParseFloat(f.GetValues()[1], 64)
	if err != nil {
		return Condition{}, fmt.Errorf("invalid numeric value %q for operator %v: %w", f.GetValues()[1], f.GetOperator(), err)
	}

	if negate {
		return RawCond("("+prop+" < ? OR "+prop+" > ?)", min, max), nil
	}
	return RawCond("("+prop+" >= ? AND "+prop+" <= ?)", min, max), nil
}

// operatorCondition builds a Condition for the given SQL expression and PropertyFilter operator.
//
// Upstream validation: callers via the RPC handler chain pass through `validate.NewInterceptor()`,
// which enforces the full set of PropertyFilter CEL rules (operator enum defined_only/not_in:[0],
// value_required, values_required, values_not_allowed, value_not_allowed_for_set_operators,
// numeric_value_required, between_requires_two_values, between_ordered_values).
//
// This function retains two non-validation concerns:
//   - BETWEEN/NOT_BETWEEN length check: prevents an index-out-of-range panic on direct callers
//     that bypass the interceptor before strconv.ParseFloat is called on values[0]/[1].
//   - strconv.ParseFloat: converts the string representation to float64 for the ClickHouse
//     parameter binding (toFloat64OrNull(prop) >= ?). This is a conversion, not a validation.
//
// Direct callers (workers, scripts) bypassing the interceptor must pre-validate or risk invalid SQL.
func operatorCondition(prop string, f *commonv1.PropertyFilter) (Condition, error) {
	switch f.GetOperator() {
	case commonv1.FilterOperator_FILTER_OPERATOR_EQUALS:
		return RawCond(prop+" = ?", f.GetValue()), nil
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS:
		return RawCond(prop+" != ?", f.GetValue()), nil
	case commonv1.FilterOperator_FILTER_OPERATOR_CONTAINS:
		return RawCond(prop+" LIKE ?", "%"+EscapeLike(f.GetValue())+"%"), nil
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_CONTAINS:
		return RawCond(prop+" NOT LIKE ?", "%"+EscapeLike(f.GetValue())+"%"), nil
	case commonv1.FilterOperator_FILTER_OPERATOR_IS_SET:
		return RawCond(prop + " != ''"), nil
	case commonv1.FilterOperator_FILTER_OPERATOR_IS_NOT_SET:
		return RawCond(prop + " = ''"), nil
	case commonv1.FilterOperator_FILTER_OPERATOR_LTE:
		return numericCond(prop, "<=", f, true)
	case commonv1.FilterOperator_FILTER_OPERATOR_GTE:
		return numericCond(prop, ">=", f, true)
	case commonv1.FilterOperator_FILTER_OPERATOR_LT:
		return numericCond(prop, "<", f, true)
	case commonv1.FilterOperator_FILTER_OPERATOR_GT:
		return numericCond(prop, ">", f, true)
	case commonv1.FilterOperator_FILTER_OPERATOR_IN:
		args := make([]any, len(f.GetValues()))
		for i, v := range f.GetValues() {
			args[i] = v
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(args)), ", ")
		return RawCond(prop+" IN ("+placeholders+")", args...), nil
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN:
		args := make([]any, len(f.GetValues()))
		for i, v := range f.GetValues() {
			args[i] = v
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(args)), ", ")
		return RawCond(prop+" NOT IN ("+placeholders+")", args...), nil
	case commonv1.FilterOperator_FILTER_OPERATOR_BETWEEN:
		return betweenCond("toFloat64OrNull("+prop+")", f, false)
	case commonv1.FilterOperator_FILTER_OPERATOR_NOT_BETWEEN:
		return betweenCond("toFloat64OrNull("+prop+")", f, true)
	}
	return Condition{}, fmt.Errorf("unsupported filter operator: %v", f.GetOperator())
}

// IsSavedEvent reports whether kind stands for a saved event's events: "@" and its id. No event has such a kind, so a
// condition on it would match nothing.
func IsSavedEvent(kind string) bool { return strings.HasPrefix(kind, "@") }

// EventCondition builds a typed query Condition from event filters.
// Empty input returns a zero-value Condition (no-op).
// projectID is required for profile-source property filters within event filters.
func EventCondition(events []*commonv1.EventFilter, projectID string) (Condition, error) {
	return eventCondition(events, projectID, "")
}

// EventConditionAliased builds a typed query Condition from event filters,
// prefixing event table column references (kind, auto_properties, custom_properties) with
// the given table alias. Used in JOINed CTEs where bare column names are ambiguous.
func EventConditionAliased(events []*commonv1.EventFilter, projectID, alias string) (Condition, error) {
	return eventCondition(events, projectID, alias)
}

func eventCondition(events []*commonv1.EventFilter, projectID, alias string) (Condition, error) {
	if len(events) == 0 {
		return Condition{}, nil
	}
	if len(events) == 1 {
		return singleEventCondition(events[0], projectID, -1, alias)
	}

	conds := make([]Condition, 0, len(events))
	for i, ev := range events {
		cond, err := singleEventCondition(ev, projectID, i, alias)
		if err != nil {
			return Condition{}, err
		}
		conds = append(conds, cond)
	}
	return Or(conds...), nil
}

func singleEventCondition(ev *commonv1.EventFilter, projectID string, idx int, alias string) (Condition, error) {
	if ev == nil {
		if idx >= 0 {
			return Condition{}, fmt.Errorf("event[%d]: event filter is nil", idx)
		}
		return Condition{}, errors.New("event filter is nil")
	}

	kindCol := "kind"
	if alias != "" {
		kindCol = alias + ".kind"
	}
	if IsSavedEvent(ev.GetKind()) {
		return Condition{}, fmt.Errorf("the saved event %s isn't filled in", ev.GetKind())
	}

	var conds []Condition
	if ev.GetKind() != "" {
		conds = append(conds, Eq(kindCol, ev.GetKind()))
	}
	for j, f := range ev.GetFilters() {
		cond, err := propertyCondition(f, projectID, alias)
		if err != nil {
			if idx >= 0 {
				return Condition{}, fmt.Errorf("event[%d]: filters[%d]: %w", idx, j, err)
			}
			return Condition{}, fmt.Errorf("event filter: filters[%d]: %w", j, err)
		}
		conds = append(conds, cond)
	}

	if len(conds) == 0 {
		if idx >= 0 {
			return Condition{}, fmt.Errorf("event[%d]: empty event filter in multi-event query", idx)
		}
		return Condition{}, nil
	}

	return And(conds...), nil
}
