package ideas

import (
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

// TestRequestRules checks the rules protovalidate enforces, each on a request that is valid but for one change.
func TestRequestRules(t *testing.T) {
	filtered := func(source commonv1.PropertySource) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String("search"), Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("plan"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(), Source: source.Enum(),
		}.Build()}}.Build()
	}
	back := ideasv1.Outcome_builder{SecondWeekReturn: &ideasv1.SecondWeekReturn{}}.Build()
	create := func(event *commonv1.EventFilter, outcome *ideasv1.Outcome) *ideasv1.CreateRequest {
		return ideasv1.CreateRequest_builder{Event: event, Outcome: outcome}.Build()
	}
	for _, c := range []struct {
		what  string
		event *commonv1.EventFilter
		ok    bool
	}{
		{"any event of a kind", does("search"), true},
		{"an event filtered by its own property", filtered(commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM), true},
		{"an event filtered by a property of no source", filtered(commonv1.PropertySource_PROPERTY_SOURCE_UNSPECIFIED), true},
		{"an event filtered by a profile's property", filtered(commonv1.PropertySource_PROPERTY_SOURCE_PROFILE), false},
		{"an event of no kind", &commonv1.EventFilter{}, false},
		{"no event", nil, false},
	} {
		if err := protovalidate.Validate(create(c.event, back)); (err == nil) != c.ok {
			t.Errorf("an idea about %s: %v, want valid = %t", c.what, err, c.ok)
		}
		sameDay := ideasv1.Outcome_builder{SameDayEvent: ideasv1.SameDayEvent_builder{Event: c.event}.Build()}.Build()
		if err := protovalidate.Validate(create(does("invite_sent"), sameDay)); (err == nil) != c.ok {
			t.Errorf("an outcome that is %s: %v, want valid = %t", c.what, err, c.ok)
		}
	}
	for what, outcome := range map[string]*ideasv1.Outcome{"no outcome": nil, "an empty outcome": {}} {
		if err := protovalidate.Validate(create(does("search"), outcome)); err == nil {
			t.Errorf("an idea with %s is valid, want it refused", what)
		}
	}

	id := strings.Repeat("0", 20)
	rename := func(name *string) *ideasv1.UpdateRequest {
		return ideasv1.UpdateRequest_builder{Id: &id, DisplayName: name}.Build()
	}
	for _, c := range []struct {
		name string
		ok   bool
	}{
		{"Invite a friend", true},
		{" Invite a friend ", true},
		{"", true},                           // takes the name away
		{strings.Repeat("\u767b", 40), true}, // 40 characters, not bytes
		{strings.Repeat("a", 41), false},
		{"   ", false},
		{"\u00a0\u3000", false}, // spaces, too
		{"Invite\na friend", false},
		{"Invite\x00a friend", false},
		{"Invite\u2028a friend", false}, // a line break, and so is the next
		{"Invite\u2029a friend", false},
	} {
		if err := protovalidate.Validate(rename(&c.name)); (err == nil) != c.ok {
			t.Errorf("the name %q: %v, want valid = %t", c.name, err, c.ok)
		}
	}
	if err := protovalidate.Validate(rename(nil)); err == nil {
		t.Error("a new name that isn't there is valid, want it refused")
	}

	for _, c := range []struct {
		id string
		ok bool
	}{
		{id, true},
		{"", false},
		{id[1:], false},
		{id + "0", false},
		{strings.Repeat("A", 20), false},
	} {
		for _, r := range []proto.Message{
			ideasv1.UpdateRequest_builder{Id: &c.id, DisplayName: proto.String("Invite a friend")}.Build(),
			ideasv1.DeleteRequest_builder{Id: &c.id}.Build(),
			ideasv1.TestRequest_builder{Id: &c.id}.Build(),
			ideasv1.StartTryRequest_builder{Id: &c.id}.Build(),
			ideasv1.StopTryRequest_builder{Id: &c.id, TryId: &id}.Build(),
			ideasv1.StopTryRequest_builder{Id: &id, TryId: &c.id}.Build(),
		} {
			if err := protovalidate.Validate(r); (err == nil) != c.ok {
				t.Errorf("%T with the id %q: %v, want valid = %t", r, c.id, err, c.ok)
			}
		}
	}
	if err := protovalidate.Validate(ideasv1.StopTryRequest_builder{Id: &id}.Build()); err == nil {
		t.Error("the end of a try that isn't named is valid, want it refused")
	}
	for _, c := range []struct {
		replaced string
		ok       bool
	}{
		{id, true},
		{"", true}, // nothing else runs
		{id[1:], false},
		{id + "0", false},
		{strings.Repeat("A", 20), false},
	} {
		if err := protovalidate.Validate(ideasv1.StartTryRequest_builder{Id: &id, ReplacedTryId: &c.replaced}.Build()); (err == nil) != c.ok {
			t.Errorf("a try in place of %q: %v, want valid = %t", c.replaced, err, c.ok)
		}
	}

	for _, c := range []struct {
		what    string
		outcome *ideasv1.Outcome
		size    int32
		token   string
		ok      bool
	}{
		{"journeys", back, 0, "", true},
		{"a page of 20", back, 20, "", true},
		{"a page of 21", back, 21, "", false},
		{"a page of -1", back, -1, "", false},
		{"the next page", back, 0, "1772600000_4", true},
		{"the last one there can be", back, 0, "999999999999_99", true},
		{"a token of something else", back, 0, "4", false},
		{"a token with more behind it", back, 0, "1772600000_4 ", false},
		{"a token with a line break", back, 0, "1772600000_4\n", false},
		{"a position no list has", back, 0, "1772600000_100", false},
		{"journeys to no outcome", nil, 0, "", false},
		{"journeys to an empty outcome", &ideasv1.Outcome{}, 0, "", false},
	} {
		r := ideasv1.ListJourneysRequest_builder{Outcome: c.outcome, PageSize: &c.size, PageToken: &c.token}.Build()
		if err := protovalidate.Validate(r); (err == nil) != c.ok {
			t.Errorf("%s: %v, want valid = %t", c.what, err, c.ok)
		}
	}
}
