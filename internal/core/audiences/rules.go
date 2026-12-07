package audiences

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	audiencesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/audiences/v1"
)

var ErrInvalidRules = errors.New("invalid audience rules")

const (
	maxRuleSetBytes = 32 << 10
	// Leave room below ClickHouse's default 256 KiB query size limit.
	maxPreviewQueryBytes = 192 << 10
	// Match the raw Insights threshold for per-person aggregations.
	previewSpillThresholdBytes = 1 << 30
)

func buildPreviewQuery(projectID string, rules *audiencesv1.AudienceRuleSet, asOf time.Time) (string, []any, error) {
	members, err := membersQuery(projectID, rules, asOf)
	if err != nil {
		return "", nil, err
	}
	query, args, err := chq.NewQuery().
		With("audience_members", members).
		Select("count()", "groupArraySorted(20)(id)").
		From("audience_members").
		WithSpillThreshold(previewSpillThresholdBytes).
		Build()
	if err != nil {
		return "", nil, fmt.Errorf("build audience preview: %w", err)
	}
	// The driver binds values into the SQL. Allow for quotes and each string
	// byte being escaped, or the longest numeric literal used by these rules.
	size := len(query)
	for _, arg := range args {
		if value, ok := arg.(string); ok {
			size += len(value)*2 + 2
		} else {
			size += 48
		}
	}
	if size > maxPreviewQueryBytes {
		return "", nil, fmt.Errorf("%w: simplify the audience by reducing the number or length of its filters", ErrInvalidRules)
	}
	return query, args, nil
}

// membersQuery evaluates every rule against an identified profile. Aggregate
// event counts before joining so a person is visited only once, including
// people who have no events in any of the configured windows.
func membersQuery(projectID string, rules *audiencesv1.AudienceRuleSet, asOf time.Time) (*chq.Query, error) {
	if rules == nil || proto.Size(rules) > maxRuleSetBytes {
		return nil, fmt.Errorf("%w: provide a rule set of at most %d bytes", ErrInvalidRules, maxRuleSetBytes)
	}
	if err := protovalidate.Validate(rules); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRules, err)
	}

	events := chq.NewQuery().Select("i.profile_id AS profile_id")
	var eventRanges []chq.Condition
	groups := make([]chq.Condition, 0, len(rules.GetGroups()))
	for groupIndex, group := range rules.GetGroups() {
		conditions := make([]chq.Condition, 0, len(group.GetRules()))
		for ruleIndex, rule := range group.GetRules() {
			var condition chq.Condition
			var err error
			if trait := rule.GetProfileTrait(); trait != nil {
				condition, err = traitCondition(trait)
			} else {
				var eventRange chq.Condition
				condition, eventRange, err = addEventRule(events, projectID, rule.GetEventCount(), asOf, len(eventRanges))
				eventRanges = append(eventRanges, eventRange)
			}
			if err != nil {
				return nil, fmt.Errorf("%w: groups[%d].rules[%d]: %w", ErrInvalidRules, groupIndex, ruleIndex, err)
			}
			conditions = append(conditions, condition)
		}
		groups = append(groups, combine(group.GetOperator(), conditions))
	}

	query := chq.NewQuery().Select("p.id AS id")
	if len(eventRanges) == 0 {
		query.With("latest_profiles", profiles.LatestProfilesCTE(projectID)).
			From("latest_profiles p")
	} else {
		events.
			From(profiles.IdentityJoinedEvents()).
			Where(
				chq.Eq("e.project_id", projectID),
				chq.Neq("i.profile_id", ""),
				chq.RawCond("e.bot = 0"),
				chq.RawCond("NOT startsWith(e.distinct_id, 'cookieless-')"),
				chq.Or(eventRanges...),
			).
			GroupBy("i.profile_id")
		profiles.WithIdentityUnion(query, projectID).
			With("audience_activity", events).
			From("latest_profiles p LEFT JOIN audience_activity ON audience_activity.profile_id = p.id")
	}
	// Historic anonymous profile rows can still be present in latest_profiles.
	return query.Where(
		chq.RawCond("p.is_deleted = 0"),
		chq.Neq("p.external_id", ""),
		combine(rules.GetGroupsOperator(), groups),
	), nil
}

func combine(op commonv1.LogicalOperator, conditions []chq.Condition) chq.Condition {
	if op == commonv1.LogicalOperator_LOGICAL_OPERATOR_OR {
		return chq.Or(conditions...)
	}
	return chq.And(conditions...)
}

func traitCondition(filter *commonv1.PropertyFilter) (chq.Condition, error) {
	if err := validatePropertyValues(filter); err != nil {
		return chq.Condition{}, err
	}
	return chq.ProfilePropertyCondition(filter)
}

func validatePropertyValues(filter *commonv1.PropertyFilter) error {
	hasNUL := func(s string) bool { return strings.IndexByte(s, 0) >= 0 }
	if hasNUL(filter.GetValue()) || slices.ContainsFunc(filter.GetValues(), hasNUL) {
		return errors.New("property values must not contain a null byte")
	}
	return nil
}

func validateEventPropertySource(filter *commonv1.PropertyFilter) error {
	source := filter.GetSource()
	if source == commonv1.PropertySource_PROPERTY_SOURCE_PROFILE {
		return errors.New("use a profile trait rule for profile properties")
	}
	auto := strings.HasPrefix(filter.GetProperty(), "$")
	if (auto && source == commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM) ||
		(!auto && source == commonv1.PropertySource_PROPERTY_SOURCE_AUTO) {
		return errors.New("automatic event properties start with '$' and custom properties use an unprefixed key")
	}
	return nil
}

func addEventRule(query *chq.Query, projectID string, rule *audiencesv1.EventCountRule, asOf time.Time, index int) (chq.Condition, chq.Condition, error) {
	event := rule.GetEvent()
	if event.GetKind() == "" || len(event.GetFilters()) > 10 {
		return chq.Condition{}, chq.Condition{}, errors.New("specify an event name and at most 10 event property filters")
	}
	for _, filter := range event.GetFilters() {
		if err := validateEventPropertySource(filter); err != nil {
			return chq.Condition{}, chq.Condition{}, err
		}
		if err := validatePropertyValues(filter); err != nil {
			return chq.Condition{}, chq.Condition{}, err
		}
	}
	eventFilter, err := chq.EventConditionAliased([]*commonv1.EventFilter{event}, projectID, "e")
	if err != nil {
		return chq.Condition{}, chq.Condition{}, err
	}
	from, to := asOf.Add(-time.Duration(rule.GetLookbackSeconds())*time.Second), asOf
	if fixed := rule.GetTimeRange(); fixed != nil {
		from, to = fixed.GetFrom().AsTime(), fixed.GetTo().AsTime()
		if to.Sub(from) > 365*24*time.Hour {
			return chq.Condition{}, chq.Condition{}, errors.New("event windows must be at most 365 days")
		}
	}
	// Round each boundary up to the next representable event timestamp so
	// [from, to) keeps its meaning when the input has sub-millisecond precision.
	window := chq.RawCond("e.occur_time >= fromUnixTimestamp64Milli(?) AND e.occur_time < fromUnixTimestamp64Milli(?)",
		ceilUnixMilli(from), ceilUnixMilli(to))
	filter := chq.And(window, eventFilter)
	column := fmt.Sprintf("event_count_%d", index)
	query.SelectExpr("uniqExactIf(e.event_id, "+filter.SQL()+") AS "+column, filter.Args()...)

	// ClickHouse normally fills a missing LEFT JOIN row with the data type's
	// zero value. Coalesce also covers deployments using join_use_nulls.
	count := "coalesce(audience_activity." + column + ", toUInt64(0))"
	eventRange := chq.And(window, chq.Eq("e.kind", event.GetKind()))
	if minimum, ok := rule.GetCount().(*audiencesv1.EventCountRule_AtLeast); ok {
		return chq.Gte(count, minimum.AtLeast), eventRange, nil
	}
	return chq.Lte(count, rule.GetAtMost()), eventRange, nil
}

func ceilUnixMilli(t time.Time) int64 {
	millis := t.UnixMilli()
	if t.Nanosecond()%int(time.Millisecond) != 0 {
		return millis + 1
	}
	return millis
}
