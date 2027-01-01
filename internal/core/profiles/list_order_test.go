package profiles_test

import (
	"errors"
	"testing"

	"github.com/pug-sh/pug/internal/core/profiles"
)

// TestListOrderValidate pins which orders List serves. A property name is
// interpolated into the query, so one that Validate passes must be safe to
// read, and an order Validate refuses must never reach the query.
func TestListOrderValidate(t *testing.T) {
	valid := []profiles.ListOrder{{}}
	for _, sort := range []profiles.ListSort{
		profiles.ListSortCreateTime, profiles.ListSortFirstSeen, profiles.ListSortLastSeen,
		profiles.ListSortLastPassiveEvent, profiles.ListSortLastEvent, profiles.ListSortPageviews, profiles.ListSortTotalEvents, profiles.ListSortSessions,
		profiles.ListSortEventCount, profiles.ListSortEventValue,
	} {
		valid = append(valid, profiles.ListOrder{Sort: sort}, profiles.ListOrder{Sort: sort, Ascending: true})
	}
	valid = append(valid,
		profiles.ListOrder{Sort: profiles.ListSortProperty, Property: profiles.ListProperty{Name: "plan.tier", Source: profiles.PropertySourceProfile}},
		profiles.ListOrder{Sort: profiles.ListSortProperty, Ascending: true, Property: profiles.ListProperty{Name: "$country", Source: profiles.PropertySourceAuto}},
	)
	for _, order := range valid {
		if err := order.Validate(); err != nil {
			t.Errorf("%+v: want valid, got %v", order, err)
		}
	}

	for name, order := range map[string]profiles.ListOrder{
		"unknown sort": {Sort: "bogus"},
		"property on a column sort": {
			Sort: profiles.ListSortLastSeen, Property: profiles.ListProperty{Name: "plan", Source: profiles.PropertySourceProfile},
		},
		"property without a source": {Sort: profiles.ListSortProperty, Property: profiles.ListProperty{Name: "plan"}},
		"malformed trait name": {
			Sort: profiles.ListSortProperty, Property: profiles.ListProperty{Name: "a..b", Source: profiles.PropertySourceProfile},
		},
		"auto property the summary does not carry": {
			Sort: profiles.ListSortProperty, Property: profiles.ListProperty{Name: "$pathname", Source: profiles.PropertySourceAuto},
		},
	} {
		if err := order.Validate(); !errors.Is(err, profiles.ErrInvalidListOrder) {
			t.Errorf("%s: want ErrInvalidListOrder, got %v", name, err)
		}
	}
}

// TestAutoPropertySummaryExpr pins the auto properties a person carries: the
// activity summary's latest values, coalesced because a person with no
// activity row reads them as NULL. Filters and the property sort share the
// list, so a name one accepts the other accepts too.
func TestAutoPropertySummaryExpr(t *testing.T) {
	for property, want := range map[string]string{
		"$browser":        "coalesce(p.latest_browser, '')",
		"$browserVersion": "coalesce(p.latest_browser_version, '')",
		"$os":             "coalesce(p.latest_os, '')",
		"$osVersion":      "coalesce(p.latest_os_version, '')",
		"$device":         "coalesce(p.latest_device, '')",
		"$country":        "coalesce(p.latest_country, '')",
		"$region":         "coalesce(p.latest_region, '')",
		"$city":           "coalesce(p.latest_city, '')",
	} {
		got, err := profiles.AutoPropertySummaryExpr(property)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", property, err)
		}
		if got != want {
			t.Fatalf("%s: expr = %q, want %q", property, got, want)
		}
	}
	if _, err := profiles.AutoPropertySummaryExpr("$pathname"); err == nil {
		t.Fatal("$pathname: want an error, since the summary does not carry it")
	}
}
