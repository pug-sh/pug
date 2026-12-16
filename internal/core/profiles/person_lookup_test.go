package profiles_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/testutil"
)

// countingConn counts the queries it passes on to ClickHouse.
type countingConn struct {
	driver.Conn
	queries int
}

func (c *countingConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	c.queries++
	return c.Conn.Query(ctx, query, args...)
}

// TestGetByIDFindsAPersonByAnyID looks one project's people up by every kind of
// id. Nothing on a person's page shows before this lookup answers, so each one
// may send a single query.
func TestGetByIDFindsAPersonByAnyID(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	const projectID = "proj-any-id"
	seedAnyIDPeople(ctx, t, ch, projectID)

	runLookups(t, ch, "GetByID", func(ctx context.Context, s *profiles.Service, id string) (profiles.Profile, error) {
		return s.GetByID(ctx, projectID, id, false)
	}, []lookupCase{
		{"pug id", "u-1", "u-1"},
		{"external id", "ext-1", "u-1"},
		{"linked anonymous id", "anon-1", "u-1"},
		{"anonymous id nobody claimed", "anon-free", "anon-free"},
		{"pug id that is another's external id", "u-8", "u-8"},
		{"linked to one person and another's external id", "anon-both", "u-3"},
		{"linked to one person, then another", "anon-moved", "u-3"},
		{"external id two people share", "ext-shared", "u-4"},
		{"linked to a deleted person and a live one's external id", "anon-reused", "u-7"},
		{"linked to another linked id", "anon-chain", ""},
		{"deleted person's pug id", "u-6", ""},
		{"deleted person's external id", "ext-6", ""},
		{"deleted person's linked id", "anon-6", ""},
		{"another project's pug id", "u-other", ""},
		{"another project's external id", "ext-other", ""},
		{"another project's linked id", "anon-other", ""},
		{"unknown id", "nope", ""},
		{"empty id, with a person who has no external id", "", ""},
	})
}

// TestGetByExternalIDMatchesOnlyExternalIDs looks the same people up by
// external id. Unlike GetByID it matches nothing else: a pug id, a linked id or
// an id nobody claimed is not an external id.
func TestGetByExternalIDMatchesOnlyExternalIDs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	const projectID = "proj-external-id"
	seedAnyIDPeople(ctx, t, ch, projectID)

	runLookups(t, ch, "GetByExternalID", func(ctx context.Context, s *profiles.Service, id string) (profiles.Profile, error) {
		return s.GetByExternalID(ctx, projectID, id, false)
	}, []lookupCase{
		{"external id", "ext-1", "u-1"},
		{"external id two people share", "ext-shared", "u-4"},
		{"a live person's external id, linked to a deleted one", "anon-reused", "u-7"},
		{"deleted person's external id", "ext-6", ""},
		{"another project's external id", "ext-other", ""},
		{"pug id", "u-1", ""},
		{"linked anonymous id", "anon-1", ""},
		{"anonymous id nobody claimed", "anon-free", ""},
		{"empty id", "", ""},
	})
}

type lookupCase struct {
	name, id string
	want     string // empty when nobody should be found
}

// runLookups looks each case's id up with lookup, on a connection that counts
// the queries sent: on the server's defaults, and with two settings a server
// profile can change. Under join_use_nulls an outer join's unmatched side reads
// as NULL, and with the analyzer off the old planner runs a LEFT JOIN on a
// constant condition as a cross join.
func runLookups(t *testing.T, ch *testutil.TestClickHouse, name string, lookup func(context.Context, *profiles.Service, string) (profiles.Profile, error), cases []lookupCase) {
	t.Helper()
	settings := []struct {
		name string
		ctx  context.Context
	}{
		{"server defaults", t.Context()},
		{"join_use_nulls", clickhouse.Context(t.Context(), clickhouse.WithSettings(clickhouse.Settings{"join_use_nulls": 1}))},
		{"analyzer off", clickhouse.Context(t.Context(), clickhouse.WithSettings(clickhouse.Settings{"enable_analyzer": 0}))},
	}
	for _, s := range settings {
		t.Run(s.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					conn := &countingConn{Conn: ch.Conn}
					got, err := lookup(s.ctx, profiles.NewService(nil, conn), tc.id)
					switch {
					case tc.want == "" && !errors.Is(err, profiles.ErrProfileNotFound):
						t.Errorf("%s(%q) = %q, %v, want ErrProfileNotFound", name, tc.id, got.ID, err)
					case tc.want != "" && err != nil:
						t.Errorf("%s(%q): %v, want %s", name, tc.id, err, tc.want)
					case got.ID != tc.want:
						t.Errorf("%s(%q) = %q, want %q", name, tc.id, got.ID, tc.want)
					}
					if conn.queries > 1 {
						t.Errorf("%s(%q) sent %d queries, want at most 1", name, tc.id, conn.queries)
					}
				})
			}
		})
	}
}

// seedAnyIDPeople seeds the people the lookup tests look up, and a second
// project, projectID + "-other", whose ids must never be found from this one.
func seedAnyIDPeople(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, projectID string) {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)

	seedProfile(ctx, t, ch, projectID, "u-1", "ext-1", `{}`, at)
	seedAlias(ctx, t, ch, projectID, "anon-1", "u-1")
	// The target is a linked id, not a person.
	seedAlias(ctx, t, ch, projectID, "anon-chain", "anon-1")

	// anon-both is one person's external id and is linked to another.
	seedProfile(ctx, t, ch, projectID, "u-2", "anon-both", `{}`, at)
	seedProfile(ctx, t, ch, projectID, "u-3", "ext-3", `{}`, at)
	seedAlias(ctx, t, ch, projectID, "anon-both", "u-3")

	// anon-moved was linked to u-1, then to u-3.
	seedAlias(ctx, t, ch, projectID, "anon-moved", "u-1")
	seedAliasAt(ctx, t, ch, projectID, "anon-moved", "u-3", time.Now().Add(time.Second))

	// Two people share an external id, and the newer one has the lower pug id.
	seedProfile(ctx, t, ch, projectID, "u-4", "ext-shared", `{}`, at.Add(time.Minute))
	seedProfile(ctx, t, ch, projectID, "u-5", "ext-shared", `{}`, at)

	// u-6 was live, then deleted, so it has both rows until a merge. One of its
	// linked ids is also a live person's external id.
	seedProfile(ctx, t, ch, projectID, "u-6", "ext-6", `{}`, at)
	seedDeletedProfile(ctx, t, ch, projectID, "u-6", "ext-6", at.Add(time.Minute))
	seedAlias(ctx, t, ch, projectID, "anon-6", "u-6")
	seedAlias(ctx, t, ch, projectID, "anon-reused", "u-6")
	seedProfile(ctx, t, ch, projectID, "u-7", "anon-reused", `{}`, at)

	seedProfile(ctx, t, ch, projectID, "u-8", "", `{}`, at)
	// u-9's external id is u-8's pug id.
	seedProfile(ctx, t, ch, projectID, "u-9", "u-8", `{}`, at)

	// Every id has an event, so one that wrongly counts as unclaimed comes back
	// as an anonymous person instead of not found.
	for _, id := range []string{"u-1", "ext-1", "anon-1", "anon-chain", "anon-both", "anon-moved", "u-6", "ext-6", "anon-6", "anon-reused", "anon-free"} {
		seedEvent(ctx, t, ch, projectID, id, at)
	}

	// The other project links anon-other to a pug id that this project has too.
	other := projectID + "-other"
	seedProfile(ctx, t, ch, other, "u-other", "ext-other", `{}`, at)
	seedAlias(ctx, t, ch, other, "anon-other", "u-1")
	for _, id := range []string{"u-other", "ext-other", "anon-other"} {
		seedEvent(ctx, t, ch, other, id, at)
	}
}

// TestPersonLookupsMatchTheList checks that looking a person up returns what the
// list shows for them. The list and the lookups select the same fields from
// different queries, so a column out of place in one would show someone's
// browser version as their browser on one screen only.
func TestPersonLookupsMatchTheList(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	const projectID = "proj-lookup-list"
	at := time.Now().UTC().Truncate(time.Second).Add(-24 * time.Hour)

	seedProfile(ctx, t, ch, projectID, "u-1", "ext-1", `{"plan":"pro","seats":3,"address":{"city":"Pune"}}`, at)
	seedAlias(ctx, t, ch, projectID, "anon-1", "u-1")
	seedAlias(ctx, t, ch, projectID, "anon-2", "u-1")
	seedProfile(ctx, t, ch, projectID, "u-quiet", "ext-quiet", `{"plan":"free"}`, at.Add(time.Minute))
	seedProfile(ctx, t, ch, projectID, "u-no-ext", "", `{}`, at.Add(2*time.Minute))

	// Every event has its own value for each field. The bot event of an id that
	// has both kinds is its latest, so it decides every latest field when bots
	// are included.
	var events []testutil.Event
	add := func(distinctID, kind, value string, after time.Duration, bot bool) {
		auto := map[string]string{
			"$browser": "browser-" + value, "$browserVersion": "bv-" + value, "$os": "os-" + value, "$osVersion": "ov-" + value,
			"$device": "device-" + value, "$country": "country-" + value, "$region": "region-" + value, "$city": "city-" + value,
		}
		if bot {
			auto["$bot"], auto["$bot_reason"] = "true", "user_agent"
		}
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID, Kind: kind, SessionID: uuid.NewString(),
			Auto: auto, OccurTime: at.Add(after),
		})
	}
	add("anon-1", "page_view", "a", time.Minute, false)
	add("anon-2", "click", "b", 3*time.Minute, false)
	add("ext-1", "page_view", "c", 2*time.Minute, false)
	add("ext-1", "page_view", "d", 4*time.Minute, true)
	add("u-no-ext", "click", "e", time.Minute, false)
	add("anon-free", "page_view", "f", time.Minute, false)
	add("anon-free", "click", "g", 2*time.Minute, true)
	add("anon-bot", "page_view", "h", time.Minute, true)
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	service := profiles.NewService(nil, ch.Conn)
	for _, tc := range []struct {
		name        string
		includeBots bool
		want        []string
		latest      profiles.ProfileActivitySummary // u-1's latest fields
	}{
		{"without bots", false, []string{"anon-free", "u-1", "u-no-ext", "u-quiet"}, profiles.ProfileActivitySummary{
			Browser: "browser-b", BrowserVersion: "bv-b", OS: "os-b", OSVersion: "ov-b",
			Device: "device-b", Country: "country-b", Region: "region-b", City: "city-b",
		}},
		{"with bots", true, []string{"anon-bot", "anon-free", "u-1", "u-no-ext", "u-quiet"}, profiles.ProfileActivitySummary{
			Browser: "browser-d", BrowserVersion: "bv-d", OS: "os-d", OSVersion: "ov-d",
			Device: "device-d", Country: "country-d", Region: "region-d", City: "city-d",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listed, err := service.List(ctx, profiles.ListParams{ProjectID: projectID, PageSize: 100, IncludeBots: tc.includeBots})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			ids := make([]string, 0, len(listed))
			for _, p := range listed {
				ids = append(ids, p.ID)
			}
			if slices.Sort(ids); !slices.Equal(ids, tc.want) {
				t.Fatalf("List = %v, want %v", ids, tc.want)
			}
			// Without this, seeds that never reached a column would match as empty.
			latest := *listed[slices.IndexFunc(listed, func(p profiles.ListedProfile) bool { return p.ID == "u-1" })].Activity
			latest.FirstSeen, latest.LastSeen, latest.TotalEvents, latest.Pageviews, latest.Sessions, latest.Bot = time.Time{}, time.Time{}, 0, 0, 0, false
			if diff := cmp.Diff(tc.latest, latest); diff != "" {
				t.Fatalf("the list's latest fields for u-1 (-want +got):\n%s", diff)
			}
			for _, p := range listed {
				got, err := service.GetByID(ctx, projectID, p.ID, tc.includeBots)
				if err != nil {
					t.Errorf("GetByID(%q): %v", p.ID, err)
				} else if diff := cmp.Diff(p.Profile, got); diff != "" {
					t.Errorf("GetByID(%q) differs from the list (-list +got):\n%s", p.ID, diff)
				}
				if p.ExternalID == "" {
					continue
				}
				got, err = service.GetByExternalID(ctx, projectID, p.ExternalID, tc.includeBots)
				if err != nil {
					t.Errorf("GetByExternalID(%q): %v", p.ExternalID, err)
				} else if diff := cmp.Diff(p.Profile, got); diff != "" {
					t.Errorf("GetByExternalID(%q) differs from the list (-list +got):\n%s", p.ExternalID, diff)
				}
			}
		})
	}
}

// seedAlias links an anonymous id to a profile, as an identify merge does.
func seedAlias(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, projectID, aliasID, profileID string) {
	t.Helper()
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		aliasID, profileID, "", projectID,
	); err != nil {
		t.Fatalf("seed alias %s: %v", aliasID, err)
	}
}

// seedAliasAt links an anonymous id to a profile with the insert_time given.
// The link with the latest insert_time is the one that counts.
func seedAliasAt(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, projectID, aliasID, profileID string, inserted time.Time) {
	t.Helper()
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id, insert_time) VALUES (?, ?, ?, ?, ?)`,
		aliasID, profileID, "", projectID, inserted,
	); err != nil {
		t.Fatalf("seed alias %s: %v", aliasID, err)
	}
}

// seedDeletedProfile inserts the row a deletion leaves behind. Its insert_time
// is a second ahead of now, so it is the person's latest row even when their
// live row went in just before it.
func seedDeletedProfile(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, projectID, id, externalID string, deleted time.Time) {
	t.Helper()
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time, insert_time) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, projectID, externalID, `{}`, uint8(1), deleted, deleted, time.Now().Add(time.Second),
	); err != nil {
		t.Fatalf("seed deleted profile %s: %v", id, err)
	}
}
