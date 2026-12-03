package profiles_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestProfilesList_Sorts pins each ordering of the person list and the keyset
// walk over it. In the fixture, create time, first seen and last seen all
// disagree, so a sort that reads another column comes out in a different
// order. So does a cursor that seeks on one. Walking one row per page makes
// every row's sort key seek. Under the activity sorts, u-2 and u-3 have no
// activity: they come last in both directions, in id order, so the walk
// crosses from the people with a value into those without.
func TestProfilesList_Sorts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	projectID := "proj-sort"
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	//          create  first  last
	// anon-a      0      0     50
	// anon-b     20     20     20
	// anon-c     60     60     60
	// u-1        30     10     40   identified after its first events
	// u-2        40      -      -   identified, no activity
	// u-3         5      -      -   identified, no activity
	seedEvent(ctx, t, ch, projectID, "anon-a", at(0))
	seedEvent(ctx, t, ch, projectID, "anon-a", at(50))
	seedEvent(ctx, t, ch, projectID, "anon-b", at(20))
	seedEvent(ctx, t, ch, projectID, "anon-c", at(60))
	seedProfile(ctx, t, ch, projectID, "u-1", "ext-1", `{}`, at(30))
	seedEvent(ctx, t, ch, projectID, "ext-1", at(10))
	seedEvent(ctx, t, ch, projectID, "ext-1", at(40))
	seedProfile(ctx, t, ch, projectID, "u-2", "ext-2", `{}`, at(40))
	seedProfile(ctx, t, ch, projectID, "u-3", "ext-3", `{}`, at(5))

	service := profiles.NewService(nil, ch.Conn, nil)
	for _, tc := range []struct {
		order profiles.ListOrder
		want  []string
	}{
		{profiles.ListOrder{Sort: profiles.ListSortCreateTime}, []string{"anon-c", "u-2", "u-1", "anon-b", "u-3", "anon-a"}},
		{profiles.ListOrder{Sort: profiles.ListSortFirstSeen}, []string{"anon-c", "anon-b", "u-1", "anon-a", "u-3", "u-2"}},
		{profiles.ListOrder{Sort: profiles.ListSortLastSeen}, []string{"anon-c", "anon-a", "u-1", "anon-b", "u-3", "u-2"}},
		{profiles.ListOrder{Sort: profiles.ListSortCreateTime, Ascending: true}, []string{"anon-a", "u-3", "anon-b", "u-1", "u-2", "anon-c"}},
		{profiles.ListOrder{Sort: profiles.ListSortFirstSeen, Ascending: true}, []string{"anon-a", "u-1", "anon-b", "anon-c", "u-2", "u-3"}},
		{profiles.ListOrder{Sort: profiles.ListSortLastSeen, Ascending: true}, []string{"anon-b", "u-1", "anon-a", "anon-c", "u-2", "u-3"}},
	} {
		t.Run(orderName(tc.order), func(t *testing.T) {
			if got := walkList(ctx, t, service, projectID, tc.order, len(tc.want)); !slices.Equal(got, tc.want) {
				t.Fatalf("order = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProfilesList_CountSorts pins the three count sorts. Each count orders
// the fixture differently, so a sort that reads the wrong column fails. A
// person with no activity counts 0 and sorts among the zeros, by id, rather
// than last: c-3 has activity but no pageviews, and u-1 has none at all.
func TestProfilesList_CountSorts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	projectID := "proj-counts"
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)

	//        pageviews  events  sessions
	// c-1        3         3        1
	// c-2        1         4        4
	// c-3        0         2        2
	// u-1        0         0        0     identified, no activity
	// session_id is a UUID column, so each named session gets one.
	var events []testutil.Event
	sessions := map[string]string{}
	event := func(distinctID, kind, session string) {
		if sessions[session] == "" {
			sessions[session] = uuid.NewString()
		}
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID, Kind: kind,
			SessionID: sessions[session], OccurTime: base.Add(time.Duration(len(events)) * time.Second),
		})
	}
	for range 3 {
		event("c-1", "page_view", "s-c1")
	}
	event("c-2", "page_view", "s-c2-0")
	for i := range 3 {
		event("c-2", "signup", fmt.Sprintf("s-c2-%d", i+1))
	}
	for i := range 2 {
		event("c-3", "signup", fmt.Sprintf("s-c3-%d", i))
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	seedProfile(ctx, t, ch, projectID, "u-1", "ext-1", `{}`, base)

	service := profiles.NewService(nil, ch.Conn, nil)
	for _, tc := range []struct {
		order profiles.ListOrder
		want  []string
	}{
		{profiles.ListOrder{Sort: profiles.ListSortPageviews}, []string{"c-1", "c-2", "u-1", "c-3"}},
		{profiles.ListOrder{Sort: profiles.ListSortPageviews, Ascending: true}, []string{"c-3", "u-1", "c-2", "c-1"}},
		{profiles.ListOrder{Sort: profiles.ListSortTotalEvents}, []string{"c-2", "c-1", "c-3", "u-1"}},
		{profiles.ListOrder{Sort: profiles.ListSortTotalEvents, Ascending: true}, []string{"u-1", "c-3", "c-1", "c-2"}},
		{profiles.ListOrder{Sort: profiles.ListSortSessions}, []string{"c-2", "c-3", "c-1", "u-1"}},
		{profiles.ListOrder{Sort: profiles.ListSortSessions, Ascending: true}, []string{"u-1", "c-1", "c-3", "c-2"}},
	} {
		t.Run(orderName(tc.order), func(t *testing.T) {
			if got := walkList(ctx, t, service, projectID, tc.order, len(tc.want)); !slices.Equal(got, tc.want) {
				t.Fatalf("order = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProfilesList_PropertySortTrait pins the order of one trait stored as
// every JSON type. A value that reads as a finite number sorts as one, so "9"
// comes before 10, and 10 ties "10" until the id breaks it. Any other value
// sorts as text, case-insensitively, so "abc" comes before "Abd" and true
// sorts as "true". Numbers come before text ascending and descending reverses
// the whole order, while the people with no value (an empty string, no trait,
// an anonymous person) stay last in id order.
func TestProfilesList_PropertySortTrait(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	projectID := "proj-trait-sort"
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)

	for i, p := range []struct {
		id     string
		traits map[string]any
	}{
		{"p-a", map[string]any{"score": 10}},
		{"p-b", map[string]any{"score": "9"}},
		{"p-c", map[string]any{"score": 2.5}},
		{"p-d", map[string]any{"score": "abc"}},
		{"p-e", map[string]any{"score": "Abd"}},
		{"p-f", map[string]any{"score": ""}},
		{"p-g", map[string]any{"plan": "pro"}},
		{"p-h", map[string]any{"score": true}},
		{"p-i", map[string]any{"score": -1}},
		{"p-j", map[string]any{"score": "10"}},
	} {
		seedProfile(ctx, t, ch, projectID, p.id, "ext-"+p.id, jsonTraits(t, p.traits), base.Add(time.Duration(i)*time.Second))
	}
	seedEvent(ctx, t, ch, projectID, "anon-z", base)

	service := profiles.NewService(nil, ch.Conn, nil)
	score := profiles.ListProperty{Name: "score", Source: profiles.PropertySourceProfile}
	for _, tc := range []struct {
		order profiles.ListOrder
		want  []string
	}{
		{
			profiles.ListOrder{Sort: profiles.ListSortProperty, Ascending: true, Property: score},
			[]string{"p-i", "p-c", "p-b", "p-a", "p-j", "p-d", "p-e", "p-h", "anon-z", "p-f", "p-g"},
		},
		{
			profiles.ListOrder{Sort: profiles.ListSortProperty, Property: score},
			[]string{"p-h", "p-e", "p-d", "p-j", "p-a", "p-b", "p-c", "p-i", "p-g", "p-f", "anon-z"},
		},
	} {
		t.Run(orderName(tc.order), func(t *testing.T) {
			if got := walkList(ctx, t, service, projectID, tc.order, len(tc.want)); !slices.Equal(got, tc.want) {
				t.Fatalf("order = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProfilesList_PropertySortSeek pins the seek on each part of a property
// key. Walking one row per page seeks from every row: past text holding a
// quote and a backslash, past text outside ASCII, and from 0.3 to a float one
// ulp above it. A cursor whose number lost precision on the way to the query
// would seek from q-2 as if from 0.3 and, ascending, list q-2 again. q-6 and
// q-7 agree on the 128 characters the order compares, so they tie and the id
// orders them, though q-7's full value sorts first.
func TestProfilesList_PropertySortSeek(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	projectID := "proj-seek-sort"
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)

	for i, p := range []struct {
		id string
		v  any
	}{
		{"q-1", 0.1},
		{"q-2", 0.30000000000000004},
		{"q-3", 0.3},
		{"q-4", `O'Brien \ x`},
		{"q-5", "Zo\u00eb"},
		{"q-6", strings.Repeat("x", 128) + "b"},
		{"q-7", strings.Repeat("x", 128) + "a"},
	} {
		seedProfile(ctx, t, ch, projectID, p.id, "ext-"+p.id, jsonTraits(t, map[string]any{"v": p.v}), base.Add(time.Duration(i)*time.Second))
	}

	service := profiles.NewService(nil, ch.Conn, nil)
	v := profiles.ListProperty{Name: "v", Source: profiles.PropertySourceProfile}
	ascending := []string{"q-1", "q-3", "q-2", "q-4", "q-6", "q-7", "q-5"}
	descending := slices.Clone(ascending)
	slices.Reverse(descending)
	for _, tc := range []struct {
		order profiles.ListOrder
		want  []string
	}{
		{profiles.ListOrder{Sort: profiles.ListSortProperty, Ascending: true, Property: v}, ascending},
		{profiles.ListOrder{Sort: profiles.ListSortProperty, Property: v}, descending},
	} {
		t.Run(orderName(tc.order), func(t *testing.T) {
			if got := walkList(ctx, t, service, projectID, tc.order, len(tc.want)); !slices.Equal(got, tc.want) {
				t.Fatalf("order = %v, want %v", got, tc.want)
			}
		})
	}

	got, err := service.List(ctx, profiles.ListParams{
		ProjectID: projectID, PageSize: 10,
		Order: profiles.ListOrder{Sort: profiles.ListSortProperty, Property: v},
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, p := range got {
		if len(p.Key.Text) > profiles.MaxListKeyTextBytes {
			t.Errorf("%s: key text is %d bytes, over %d", p.ID, len(p.Key.Text), profiles.MaxListKeyTextBytes)
		}
	}
}

// TestProfilesList_PropertySortAuto pins a property sort on the activity
// summary's latest $osVersion. "9" and "10" read as numbers, so 9 comes
// first ascending, while "17.2.1" does not and sorts as text after them. a-4
// sent no version and comes last in both directions.
func TestProfilesList_PropertySortAuto(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	projectID := "proj-auto-sort"
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)

	var events []testutil.Event
	for i, e := range []struct {
		distinctID string
		auto       map[string]string
	}{
		{"a-1", map[string]string{"$osVersion": "10"}},
		{"a-2", map[string]string{"$osVersion": "9"}},
		{"a-3", map[string]string{"$osVersion": "17.2.1"}},
		{"a-4", map[string]string{"$browser": "Firefox"}},
	} {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: e.distinctID, Kind: "page_view",
			SessionID: uuid.NewString(), Auto: e.auto, OccurTime: base.Add(time.Duration(i) * time.Second),
		})
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	service := profiles.NewService(nil, ch.Conn, nil)
	osVersion := profiles.ListProperty{Name: "$osVersion", Source: profiles.PropertySourceAuto}
	for _, tc := range []struct {
		order profiles.ListOrder
		want  []string
	}{
		{profiles.ListOrder{Sort: profiles.ListSortProperty, Ascending: true, Property: osVersion}, []string{"a-2", "a-1", "a-3", "a-4"}},
		{profiles.ListOrder{Sort: profiles.ListSortProperty, Property: osVersion}, []string{"a-3", "a-1", "a-2", "a-4"}},
	} {
		t.Run(orderName(tc.order), func(t *testing.T) {
			if got := walkList(ctx, t, service, projectID, tc.order, len(tc.want)); !slices.Equal(got, tc.want) {
				t.Fatalf("order = %v, want %v", got, tc.want)
			}
		})
	}
}

// jsonTraits encodes a profile's traits as the properties JSON, keeping each
// value's JSON type: a Go int stores as Int64, a float as Float64, a bool as
// Bool and a string as String.
func jsonTraits(t *testing.T, traits map[string]any) string {
	t.Helper()
	b, err := json.Marshal(traits)
	if err != nil {
		t.Fatalf("encode traits: %v", err)
	}
	return string(b)
}

// seedProfile inserts an identified profile. properties is the JSON the
// profiles row stores, so a test controls each trait's stored type.
func seedProfile(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, projectID, id, externalID, properties string, created time.Time) {
	t.Helper()
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, projectID, externalID, properties, uint8(0), created, created,
	); err != nil {
		t.Fatalf("seed profile %s: %v", id, err)
	}
}

// orderName names a subtest after the order it walks.
func orderName(o profiles.ListOrder) string {
	name := string(o.Sort)
	if o.Property.Name != "" {
		name += " " + o.Property.Name
	}
	if o.Ascending {
		return name + " ascending"
	}
	return name + " descending"
}
