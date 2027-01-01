package activity

import (
	"errors"
	"slices"
	"testing"
	"time"

	"buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
)

// violatedRules returns the ids of the rules msg breaks, nil when it is valid.
func violatedRules(t *testing.T, msg proto.Message) []string {
	t.Helper()
	err := protovalidate.Validate(msg)
	if err == nil {
		return nil
	}
	ve, ok := errors.AsType[*protovalidate.ValidationError](err)
	if !ok {
		t.Fatalf("expected a validation error, got %v", err)
	}
	ids := make([]string, 0, len(ve.Violations))
	for _, v := range ve.Violations {
		ids = append(ids, v.Proto.GetRuleId())
	}
	return ids
}

func sortProperty(name string, source commonv1.PropertySource) *activityv1.EventExplorerSortProperty {
	return activityv1.EventExplorerSortProperty_builder{Property: proto.String(name), Source: source.Enum()}.Build()
}

func TestGetEventExplorerRequest_Sort(t *testing.T) {
	var (
		auto     = commonv1.PropertySource_PROPERTY_SOURCE_AUTO
		timeSort = activityv1.EventExplorerSort_EVENT_EXPLORER_SORT_TIME.Enum()
		kindSort = activityv1.EventExplorerSort_EVENT_EXPLORER_SORT_KIND.Enum()
		propSort = activityv1.EventExplorerSort_EVENT_EXPLORER_SORT_PROPERTY.Enum()
		asc      = activityv1.EventExplorerSortDirection_EVENT_EXPLORER_SORT_DIRECTION_ASCENDING.Enum()
		token    = proto.String("t")
	)
	tests := []struct {
		name string
		req  *activityv1.GetEventExplorerRequest
		want []string
	}{
		{"the default order pages", activityv1.GetEventExplorerRequest_builder{PageToken: token, PageSize: proto.Int32(1000)}.Build(), nil},
		{"the time order pages both ways", activityv1.GetEventExplorerRequest_builder{Sort: timeSort, SortDirection: asc, PageToken: token, PageSize: proto.Int32(1000)}.Build(), nil},
		{"the kind order", activityv1.GetEventExplorerRequest_builder{Sort: kindSort, SortDirection: asc, PageSize: proto.Int32(200)}.Build(), nil},
		{"the property order", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: sortProperty("$country", auto)}.Build(), nil},
		{"the kind order takes no token", activityv1.GetEventExplorerRequest_builder{Sort: kindSort, PageToken: token}.Build(), []string{"event_explorer.page_token_time_sort"}},
		{"the property order takes no token", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: sortProperty("$country", auto), PageToken: token}.Build(), []string{"event_explorer.page_token_time_sort"}},
		{"the kind order returns at most 200", activityv1.GetEventExplorerRequest_builder{Sort: kindSort, PageSize: proto.Int32(201)}.Build(), []string{"event_explorer.sort_page_size"}},
		{"the property order returns at most 200", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: sortProperty("$country", auto), PageSize: proto.Int32(201)}.Build(), []string{"event_explorer.sort_page_size"}},
		{"the property order needs a property", activityv1.GetEventExplorerRequest_builder{Sort: propSort}.Build(), []string{"event_explorer.sort_property"}},
		{"a property needs the property order", activityv1.GetEventExplorerRequest_builder{Sort: kindSort, SortProperty: sortProperty("$country", auto)}.Build(), []string{"event_explorer.sort_property"}},
		{"a property alone is refused", activityv1.GetEventExplorerRequest_builder{SortProperty: sortProperty("$country", auto)}.Build(), []string{"event_explorer.sort_property"}},
		{"a property kept in the map is refused", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: sortProperty("$timezone", auto)}.Build(), []string{"string.in"}},
		{"a custom property name is refused", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: sortProperty("plan", auto)}.Build(), []string{"string.in"}},
		{"an empty property name is refused", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: sortProperty("", auto)}.Build(), []string{"string.pattern", "string.in"}},
		{"a quote in a property name is refused", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: sortProperty("$country'", auto)}.Build(), []string{"string.pattern", "string.in"}},
		{"the custom source is refused", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: sortProperty("$country", commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM)}.Build(), []string{"enum.in"}},
		{"the profile source is refused", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: sortProperty("$country", commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)}.Build(), []string{"enum.in"}},
		{"an unspecified source is refused", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: sortProperty("$country", commonv1.PropertySource_PROPERTY_SOURCE_UNSPECIFIED)}.Build(), []string{"enum.in"}},
		{"a missing source is refused", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: activityv1.EventExplorerSortProperty_builder{Property: proto.String("$country")}.Build()}.Build(), []string{"required"}},
		{"a missing property name is refused", activityv1.GetEventExplorerRequest_builder{Sort: propSort, SortProperty: activityv1.EventExplorerSortProperty_builder{Source: auto.Enum()}.Build()}.Build(), []string{"required"}},
		{"an undefined sort is refused", activityv1.GetEventExplorerRequest_builder{Sort: activityv1.EventExplorerSort(9).Enum()}.Build(), []string{"enum.defined_only"}},
		{"an undefined direction is refused", activityv1.GetEventExplorerRequest_builder{SortDirection: activityv1.EventExplorerSortDirection(9).Enum()}.Build(), []string{"enum.defined_only"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := violatedRules(t, tt.req); !slices.Equal(got, tt.want) {
				t.Fatalf("violated rules %q, want %q", got, tt.want)
			}
		})
	}
}

// The plain String columns are the slow ones to sort: their values are stored
// whole in every row, where a LowCardinality column stores a small index.
// Sorting one needs a time range of at most 361 hours, long enough for the
// last 14 days counted from a local midnight; every other column sorts over
// all time.
func TestGetEventExplorerRequest_SortPropertyRange(t *testing.T) {
	capped := []string{"$url", "$pathname", "$referrer", "$pageTitle", "$browserVersion", "$city", "$osVersion"}
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	window := func(d time.Duration) *commonv1.TimeRange {
		return commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(from.Add(d))}.Build()
	}
	const longest = 361 * time.Hour
	// The UI's last 14 days run from local midnight 14 days back to the end of
	// today, and New York's clocks go back on 2026-11-01, a 25-hour day.
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}
	fallBack := commonv1.TimeRange_builder{
		From: timestamppb.New(time.Date(2026, 10, 18, 0, 0, 0, 0, newYork)),
		To:   timestamppb.New(time.Date(2026, 11, 2, 0, 0, 0, 0, newYork)),
	}.Build()
	// The difference of this range overflows a CEL duration (about 292 years).
	centuries := commonv1.TimeRange_builder{
		From: timestamppb.New(time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC)),
		To:   timestamppb.New(from),
	}.Build()
	for _, name := range chq.PromotedAutoProperties() {
		var refused []string
		if slices.Contains(capped, name) {
			refused = []string{"event_explorer.sort_property_range"}
		}
		for _, tc := range []struct {
			label string
			tr    *commonv1.TimeRange
			want  []string
		}{
			{"all time", nil, refused},
			{"361 hours", window(longest), nil},
			{"361 hours and a millisecond", window(longest + time.Millisecond), refused},
			{"the last 14 days on the day New York's clocks go back", fallBack, nil},
			{"since 1500", centuries, refused},
		} {
			t.Run(name+"/"+tc.label, func(t *testing.T) {
				req := activityv1.GetEventExplorerRequest_builder{
					Sort:         activityv1.EventExplorerSort_EVENT_EXPLORER_SORT_PROPERTY.Enum(),
					SortProperty: sortProperty(name, commonv1.PropertySource_PROPERTY_SOURCE_AUTO),
					TimeRange:    tc.tr,
				}.Build()
				if got := violatedRules(t, req); !slices.Equal(got, tc.want) {
					t.Fatalf("violated rules %q, want %q", got, tc.want)
				}
			})
		}
	}
}

// The property sort reads the value from its own column, so it accepts exactly
// the promoted properties: a column promoted later fails this test until it is
// added to the proto's list, and a name the list keeps after its column goes
// fails it too.
func TestEventExplorerSortPropertyListIsPromotedColumns(t *testing.T) {
	fd := (&activityv1.EventExplorerSortProperty{}).ProtoReflect().Descriptor().Fields().ByName("property")
	rules, ok := proto.GetExtension(fd.Options(), validate.E_Field).(*validate.FieldRules)
	if !ok {
		t.Fatal("EventExplorerSortProperty.property has no field rules")
	}
	got := slices.Sorted(slices.Values(rules.GetString().GetIn()))
	want := slices.Sorted(slices.Values(chq.PromotedAutoProperties()))
	if !slices.Equal(got, want) {
		t.Fatalf("sortable properties %q, want the promoted ones %q", got, want)
	}
}

// An auto property key always carries the "$" prefix. A bare one used to pass
// validation and fail in the query builder, which the handler reported as an
// internal error, so a client typo looked like a server fault.
func TestGetPropertyValuesRequest_AutoKeyRequiresDollarPrefix(t *testing.T) {
	const rule = "get_property_values_request.auto_key_dollar_prefix"

	tests := []struct {
		name   string
		key    string
		source commonv1.PropertySource
		ok     bool
	}{
		{"auto key without prefix is rejected", "browser", commonv1.PropertySource_PROPERTY_SOURCE_AUTO, false},
		{"auto key with prefix is accepted", "$browser", commonv1.PropertySource_PROPERTY_SOURCE_AUTO, true},
		{"custom key without prefix is accepted", "plan", commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM, true},
		{"profile key without prefix is accepted", "plan", commonv1.PropertySource_PROPERTY_SOURCE_PROFILE, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := protovalidate.Validate(activityv1.GetPropertyValuesRequest_builder{
				PropertyKey: proto.String(tt.key),
				Source:      tt.source.Enum(),
			}.Build())
			if tt.ok {
				if err != nil {
					t.Fatalf("expected valid, got %v", err)
				}
				return
			}
			ve, isValidation := errors.AsType[*protovalidate.ValidationError](err)
			if !isValidation {
				t.Fatalf("expected a validation error, got %v", err)
			}
			for _, v := range ve.Violations {
				if v.Proto.GetRuleId() == rule {
					return
				}
			}
			t.Fatalf("expected rule %q to fail, got %v", rule, err)
		})
	}
}

// Which sessions began or ended on a page is looked up in the dates that are read, so both lists need some. Of more
// filters than a list takes, max_items is what says no.
func TestEventLists_SessionFilterNeedsDates(t *testing.T) {
	by := func(source commonv1.PropertySource) *commonv1.PropertyFilter {
		return commonv1.PropertyFilter_builder{
			Property: proto.String("$pathname"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(), Source: source.Enum(),
		}.Build()
	}
	day := commonv1.TimeRange_builder{
		From: timestamppb.New(time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)), To: timestamppb.New(time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)),
	}.Build()
	lists := map[string]func(*commonv1.TimeRange, ...*commonv1.PropertyFilter) proto.Message{
		"event_explorer": func(dates *commonv1.TimeRange, filters ...*commonv1.PropertyFilter) proto.Message {
			return activityv1.GetEventExplorerRequest_builder{TimeRange: dates, PropertyFilters: filters}.Build()
		},
		"activity_feed": func(dates *commonv1.TimeRange, filters ...*commonv1.PropertyFilter) proto.Message {
			return activityv1.GetActivityFeedRequest_builder{DistinctId: proto.String("ann"), TimeRange: dates, PropertyFilters: filters}.Build()
		},
	}
	entry, exit := by(commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY), by(commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT)
	for name, list := range lists {
		refused := []string{name + ".session_filter_range"}
		for _, tc := range []struct {
			name    string
			dates   *commonv1.TimeRange
			filters []*commonv1.PropertyFilter
			want    []string
		}{
			{"by the event", nil, []*commonv1.PropertyFilter{by(commonv1.PropertySource_PROPERTY_SOURCE_AUTO)}, nil},
			{"where it began, on a day", day, []*commonv1.PropertyFilter{entry}, nil},
			{"where it ended, on a day", day, []*commonv1.PropertyFilter{exit}, nil},
			{"where it began, ever", nil, []*commonv1.PropertyFilter{entry}, refused},
			{"where it ended, ever, beside another", nil, []*commonv1.PropertyFilter{by(commonv1.PropertySource_PROPERTY_SOURCE_AUTO), exit}, refused},
			{"too many", nil, slices.Repeat([]*commonv1.PropertyFilter{entry}, 21), []string{"repeated.max_items"}},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				if got := violatedRules(t, list(tc.dates, tc.filters...)); !slices.Equal(got, tc.want) {
					t.Errorf("violated rules %q, want %q", got, tc.want)
				}
			})
		}
	}
}

// A property's values are those of events or of people, so a picker for a filter by a session asks for the property's own.
// required only checks presence under editions, so an explicit UNSPECIFIED has to be refused too: without that the request
// reached the service's default case as internal.
func TestGetPropertyValuesRequest_Source(t *testing.T) {
	taken := []commonv1.PropertySource{
		commonv1.PropertySource_PROPERTY_SOURCE_AUTO, commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM, commonv1.PropertySource_PROPERTY_SOURCE_PROFILE,
	}
	for value, name := range commonv1.PropertySource_name {
		t.Run(name, func(t *testing.T) {
			source := commonv1.PropertySource(value)
			err := protovalidate.Validate(activityv1.GetPropertyValuesRequest_builder{PropertyKey: proto.String("$browser"), Source: source.Enum()}.Build())
			if slices.Contains(taken, source) {
				if err != nil {
					t.Errorf("expected valid, got %v", err)
				}
				return
			}
			ve, ok := errors.AsType[*protovalidate.ValidationError](err)
			if !ok || len(ve.Violations) != 1 || ve.Violations[0].Proto.GetRuleId() != "enum.in" {
				t.Errorf("got %v, want only an enum.in violation", err)
			}
		})
	}
}
