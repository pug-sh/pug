package profiles_test

import (
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestPeopleKeepTheirLastKnownPlaceAndClient reads people whose latest event says
// less about them than an earlier one, as an event from a server does. Place and
// client each come whole from the latest event that says any of it.
func TestPeopleKeepTheirLastKnownPlaceAndClient(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	const projectID = "proj-last-known"
	base := time.Now().UTC().Truncate(time.Second).Add(-24 * time.Hour)

	visit := map[string]string{
		"$browser": "Chrome", "$browserVersion": "130", "$os": "Android", "$osVersion": "14", "$device": "Pixel 8",
		"$country": "IN", "$region": "Karnataka", "$city": "Bengaluru",
	}
	seedProfile(ctx, t, ch, projectID, "u-1", "ext-1", `{}`, base)
	seedAlias(ctx, t, ch, projectID, "anon-1", "u-1")
	// In the order they arrive, each in an insert of its own.
	for _, e := range []struct {
		distinctID string
		minute     int
		auto       map[string]string
	}{
		{"anon-server", 0, visit},
		{"anon-server", 60, nil},
		// The visit is under the linked id, and the server's event under the external one.
		{"anon-1", 0, visit},
		{"ext-1", 60, nil},
		{"anon-moved", 0, map[string]string{"$country": "DE", "$region": "Bavaria", "$city": "Munich"}},
		{"anon-moved", 20, map[string]string{"$country": "FR", "$city": "Paris"}},
		{"anon-moved", 10, map[string]string{"$country": "ES", "$region": "Madrid", "$city": "Madrid"}},
		{"anon-app", 0, visit},
		{"anon-app", 10, map[string]string{"$os": "iOS", "$osVersion": "18", "$device": "iPhone"}},
		{"anon-quiet", 0, nil},
	} {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, e.distinctID, "page_view", uuid.NewString(),
			e.auto, map[string]string{}, base.Add(time.Duration(e.minute)*time.Minute))
	}

	visitor := profiles.ProfileActivitySummary{
		Browser: "Chrome", BrowserVersion: "130", OS: "Android", OSVersion: "14", Device: "Pixel 8",
		Country: "IN", Region: "Karnataka", City: "Bengaluru",
	}
	want := map[string]profiles.ProfileActivitySummary{
		"anon-server": visitor,
		"u-1":         visitor,
		// Paris came without a region, which is no reason to show Bavaria beside it.
		"anon-moved": {Country: "FR", City: "Paris"},
		// Nor is Chrome a browser of the iPhone.
		"anon-app":   {OS: "iOS", OSVersion: "18", Device: "iPhone", Country: "IN", Region: "Karnataka", City: "Bengaluru"},
		"anon-quiet": {},
	}

	service := profiles.NewService(nil, ch.Conn)
	listed, err := service.List(ctx, profiles.ListParams{ProjectID: projectID, PageSize: 100})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := map[string]profiles.ProfileActivitySummary{}
	for _, p := range listed {
		got[p.ID] = lastKnownOf(p.Profile)
		one, err := service.GetByID(ctx, projectID, p.ID, false)
		if err != nil {
			t.Errorf("GetByID(%q): %v", p.ID, err)
		} else if diff := cmp.Diff(want[p.ID], lastKnownOf(one)); diff != "" {
			t.Errorf("GetByID(%q) (-want +got):\n%s", p.ID, diff)
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("List (-want +got):\n%s", diff)
	}

	country := profiles.ListProperty{Name: "$country", Source: profiles.PropertySourceAuto}
	order := profiles.ListOrder{Sort: profiles.ListSortProperty, Ascending: true, Property: country}
	if got, want := walkList(ctx, t, service, projectID, order, len(want)), []string{"anon-moved", "anon-app", "anon-server", "u-1", "anon-quiet"}; !slices.Equal(got, want) {
		t.Errorf("sorted by country: %v, want %v", got, want)
	}

	expr, err := profiles.AutoPropertySummaryExpr("$country")
	if err != nil {
		t.Fatalf("AutoPropertySummaryExpr: %v", err)
	}
	inIndia, err := chq.AutoPropertyConditionForColumns(commonv1.PropertyFilter_builder{
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_AUTO.Enum(),
		Property: proto.String("$country"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String("IN"),
	}.Build(), expr, "")
	if err != nil {
		t.Fatalf("build the country condition: %v", err)
	}
	filtered, err := service.List(ctx, profiles.ListParams{ProjectID: projectID, PageSize: 100, Filter: inIndia})
	if err != nil {
		t.Fatalf("List in India: %v", err)
	}
	ids := listedIDs(filtered)
	if slices.Sort(ids); !slices.Equal(ids, []string{"anon-app", "anon-server", "u-1"}) {
		t.Errorf("in India: %v, want anon-app, anon-server and u-1", ids)
	}
}

// lastKnownOf is what a person's activity says of their place and client.
func lastKnownOf(p profiles.Profile) profiles.ProfileActivitySummary {
	if p.Activity == nil {
		return profiles.ProfileActivitySummary{}
	}
	return profiles.ProfileActivitySummary{
		Browser: p.Activity.Browser, BrowserVersion: p.Activity.BrowserVersion,
		OS: p.Activity.OS, OSVersion: p.Activity.OSVersion, Device: p.Activity.Device,
		Country: p.Activity.Country, Region: p.Activity.Region, City: p.Activity.City,
	}
}
