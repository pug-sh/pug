package insights_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	chcol "github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestServiceGetFilterSchema(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	rd := testutil.SetupRedis(t)
	pg := testutil.SetupPostgres(t)

	projectID := seedTestProject(t, ctx, pg)
	seedServiceEvents(t, ctx, ch, projectID)
	seedServiceProfiles(t, ctx, ch, pg, projectID)

	executor := insights.NewExecutor(ch.Conn)
	svc := insights.NewService(executor, rd.Client)

	t.Run("returns_events_and_keys", func(t *testing.T) {
		resp, err := svc.GetFilterSchema(ctx, projectID, "", nil)
		if err != nil {
			t.Fatalf("GetFilterSchema: %v", err)
		}
		if len(resp.GetEvents()) == 0 {
			t.Error("expected at least one event name")
		}
		if len(resp.GetAutoPropertyKeys()) == 0 {
			t.Error("expected at least one auto property key")
		}
		if len(resp.GetProfilePropertyKeys()) == 0 {
			t.Error("expected at least one profile property key")
		}

		// Verify event metadata is populated.
		kinds := map[string]bool{}
		for _, e := range resp.GetEvents() {
			kinds[e.GetName()] = true
			if e.GetCount() == 0 {
				t.Errorf("event %q has zero count", e.GetName())
			}
		}
		if !kinds["page_view"] || !kinds["purchase"] {
			t.Errorf("expected page_view and purchase, got: %v", kinds)
		}

		// Verify profile property keys include count and last_seen metadata.
		profileKeys := map[string]bool{}
		for _, k := range resp.GetProfilePropertyKeys() {
			profileKeys[k.GetName()] = true
		}
		if !profileKeys["plan"] || !profileKeys["role"] {
			t.Errorf("expected plan and role in profile keys, got: %v", profileKeys)
		}

		// Verify custom property keys include value_type metadata.
		customByName := map[string]commonv1.PropertyValueType{}
		for _, k := range resp.GetCustomPropertyKeys() {
			customByName[k.GetName()] = k.GetValueType()
		}
		expectedTypes := map[string]commonv1.PropertyValueType{
			"load_time":  commonv1.PropertyValueType_PROPERTY_VALUE_TYPE_FLOAT,
			"is_cached":  commonv1.PropertyValueType_PROPERTY_VALUE_TYPE_BOOLEAN,
			"plan_name":  commonv1.PropertyValueType_PROPERTY_VALUE_TYPE_STRING,
			"user_id":    commonv1.PropertyValueType_PROPERTY_VALUE_TYPE_INTEGER,
			"shipped_at": commonv1.PropertyValueType_PROPERTY_VALUE_TYPE_DATETIME,
		}
		for name, want := range expectedTypes {
			if got := customByName[name]; got != want {
				t.Errorf("custom key %q: got value_type %v, want %v", name, got, want)
			}
		}
	})

	t.Run("allowed_types_filters_custom_keys", func(t *testing.T) {
		// INTEGER+FLOAT filter: load_time (Float64), revenue (Float64), user_id (Int64).
		respNum, err := svc.GetFilterSchema(ctx, projectID, "", []commonv1.PropertyValueType{
			commonv1.PropertyValueType_PROPERTY_VALUE_TYPE_INTEGER,
			commonv1.PropertyValueType_PROPERTY_VALUE_TYPE_FLOAT,
		})
		if err != nil {
			t.Fatalf("GetFilterSchema (INTEGER+FLOAT): %v", err)
		}
		numKeys := map[string]bool{}
		for _, k := range respNum.GetCustomPropertyKeys() {
			numKeys[k.GetName()] = true
		}
		wantPresent := []string{"load_time", "user_id", "revenue"}
		wantAbsent := []string{"is_cached", "plan_name", "coupon", "shipped_at"}
		for _, name := range wantPresent {
			if !numKeys[name] {
				t.Errorf("INTEGER+FLOAT filter: expected %q in custom keys, got keys: %v", name, numKeys)
			}
		}
		for _, name := range wantAbsent {
			if numKeys[name] {
				t.Errorf("INTEGER+FLOAT filter: unexpected %q in custom keys", name)
			}
		}

		// BOOLEAN filter: only is_cached.
		respBool, err := svc.GetFilterSchema(ctx, projectID, "", []commonv1.PropertyValueType{
			commonv1.PropertyValueType_PROPERTY_VALUE_TYPE_BOOLEAN,
		})
		if err != nil {
			t.Fatalf("GetFilterSchema (BOOLEAN): %v", err)
		}
		boolKeys := map[string]bool{}
		for _, k := range respBool.GetCustomPropertyKeys() {
			boolKeys[k.GetName()] = true
		}
		if !boolKeys["is_cached"] {
			t.Errorf("BOOLEAN filter: expected is_cached in custom keys, got: %v", boolKeys)
		}
		for _, name := range []string{"load_time", "user_id", "plan_name", "coupon", "shipped_at", "revenue"} {
			if boolKeys[name] {
				t.Errorf("BOOLEAN filter: unexpected %q in custom keys", name)
			}
		}

		// DATETIME filter: only shipped_at.
		respDT, err := svc.GetFilterSchema(ctx, projectID, "", []commonv1.PropertyValueType{
			commonv1.PropertyValueType_PROPERTY_VALUE_TYPE_DATETIME,
		})
		if err != nil {
			t.Fatalf("GetFilterSchema (DATETIME): %v", err)
		}
		dtKeys := map[string]bool{}
		for _, k := range respDT.GetCustomPropertyKeys() {
			dtKeys[k.GetName()] = true
		}
		if !dtKeys["shipped_at"] {
			t.Errorf("DATETIME filter: expected shipped_at in custom keys, got: %v", dtKeys)
		}
		for _, name := range []string{"load_time", "user_id", "plan_name", "coupon", "is_cached", "revenue"} {
			if dtKeys[name] {
				t.Errorf("DATETIME filter: unexpected %q in custom keys", name)
			}
		}
	})

	t.Run("includes_promoted_breakdown_dimensions", func(t *testing.T) {
		resp, err := svc.GetFilterSchema(ctx, projectID, "", nil)
		if err != nil {
			t.Fatalf("GetFilterSchema: %v", err)
		}

		autoByName := map[string]*commonv1.PropertyKeyMeta{}
		for _, k := range resp.GetAutoPropertyKeys() {
			autoByName[k.GetName()] = k
		}

		// $country is a promoted column (stripped from auto_properties into a
		// dedicated events column), so it never appears in property_keys. It must
		// be surfaced from the event rollup with a real count and STRING type.
		country, ok := autoByName["$country"]
		if !ok {
			t.Fatalf("expected promoted dimension $country in auto property keys, got: %v", autoByName)
		}
		if country.GetValueType() != commonv1.PropertyValueType_PROPERTY_VALUE_TYPE_STRING {
			t.Errorf("$country value_type = %v, want STRING", country.GetValueType())
		}
		// Seeded with US, US, GB: three non-empty country events.
		if country.GetCount() != 3 {
			t.Errorf("$country count = %d, want 3", country.GetCount())
		}
		// last_seen must round-trip the rollup's max(day) through the CH scan
		// (Date -> toDateTime64 -> time.Time -> timestamppb), not stay zero.
		if country.GetLastSeenAt() == nil || country.GetLastSeenAt().AsTime().IsZero() {
			t.Errorf("$country last_seen_at is zero, expected the rollup day; got %v", country.GetLastSeenAt())
		}

		// $browser is also promoted but has no seeded value; it is still listed
		// (count 0) so the picker exposes every promoted dimension.
		browser, ok := autoByName["$browser"]
		if !ok {
			t.Errorf("expected promoted dimension $browser to be listed even with no data, got: %v", autoByName)
		} else if browser.GetLastSeenAt() != nil {
			// A count-0 dimension has no genuine last-seen instant: last_seen_at
			// must be nil, not the 0001-01-01 Go zero time.
			t.Errorf("$browser (count 0) last_seen_at = %v, want nil", browser.GetLastSeenAt())
		}
	})

	t.Run("promoted_dimension_counts_scoped_by_event_kind", func(t *testing.T) {
		// The rollup is keyed on kind, so a kind-scoped request must return
		// kind-scoped promoted counts. Seed: $country = US for the single
		// purchase event (page_view's US/GB rows must not leak in).
		resp, err := svc.GetFilterSchema(ctx, projectID, "purchase", nil)
		if err != nil {
			t.Fatalf("GetFilterSchema (purchase): %v", err)
		}
		var country *commonv1.PropertyKeyMeta
		for _, k := range resp.GetAutoPropertyKeys() {
			if k.GetName() == "$country" {
				country = k
				break
			}
		}
		if country == nil {
			t.Fatalf("expected $country in purchase-scoped auto property keys")
		}
		if country.GetCount() != 1 {
			t.Errorf("$country count for kind=purchase = %d, want 1", country.GetCount())
		}
	})

	t.Run("promoted_dimensions_excluded_by_numeric_type_filter", func(t *testing.T) {
		// Promoted dims are all strings, so an INTEGER-only request must not
		// surface them.
		resp, err := svc.GetFilterSchema(ctx, projectID, "", []commonv1.PropertyValueType{
			commonv1.PropertyValueType_PROPERTY_VALUE_TYPE_INTEGER,
		})
		if err != nil {
			t.Fatalf("GetFilterSchema (INTEGER): %v", err)
		}
		for _, k := range resp.GetAutoPropertyKeys() {
			if k.GetName() == "$country" || k.GetName() == "$browser" {
				t.Errorf("string dimension %q leaked into INTEGER-filtered schema", k.GetName())
			}
		}
	})

	t.Run("cache_hit_returns_same_response", func(t *testing.T) {
		resp1, err := svc.GetFilterSchema(ctx, projectID, "", nil)
		if err != nil {
			t.Fatalf("GetFilterSchema (first): %v", err)
		}
		resp2, err := svc.GetFilterSchema(ctx, projectID, "", nil)
		if err != nil {
			t.Fatalf("GetFilterSchema (cached): %v", err)
		}
		if !proto.Equal(resp1, resp2) {
			t.Error("cached response does not match original")
		}
	})

	t.Run("scoped_by_event_kind", func(t *testing.T) {
		resp, err := svc.GetFilterSchema(ctx, projectID, "page_view", nil)
		if err != nil {
			t.Fatalf("GetFilterSchema: %v", err)
		}
		if len(resp.GetAutoPropertyKeys()) == 0 {
			t.Error("expected auto property keys for page_view")
		}
	})
}

// TestServiceGetFilterSchemaRollupDegraded pins the rollup-failure degradation
// contract. When the dashboard_event_rollup_daily fast-path table is unavailable
// (here simulated by dropping it, modelling migration 006 not applied, or a
// transient ClickHouse failure), GetFilterSchema must:
//   - still succeed (a rollup failure must NOT fail the whole schema),
//   - keep the foundational sibling fetches populated (the rollup error must not
//     cancel egCtx),
//   - still surface every promoted dimension, at count 0, and
//   - NOT cache the degraded response (a transient blip must not freeze count-0
//     promoted dims for the full schemaCacheTTL).
func TestServiceGetFilterSchemaRollupDegraded(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	rd := testutil.SetupRedis(t)

	// projectID is only a ClickHouse query scope here; GetFilterSchema does not
	// touch Postgres, so a bare xid (no seeded project row) is sufficient.
	projectID := xid.New().String()
	seedServiceEvents(t, ctx, ch, projectID)

	// Simulate the rollup fast-path being unavailable. Only the promoted-dimension
	// fetch reads this table; the event_names / property_keys MVs are untouched,
	// so the sibling fetches must still succeed.
	if err := ch.Conn.Exec(ctx, "DROP TABLE IF EXISTS dashboard_event_rollup_daily"); err != nil {
		t.Fatalf("drop rollup table: %v", err)
	}

	svc := insights.NewService(insights.NewExecutor(ch.Conn), rd.Client)

	resp, err := svc.GetFilterSchema(ctx, projectID, "", nil)
	if err != nil {
		t.Fatalf("rollup failure must degrade, not error; got %v", err)
	}

	// Siblings unaffected: the rollup error must not cancel egCtx.
	if len(resp.GetEvents()) == 0 {
		t.Error("expected event names despite rollup failure (siblings must not be cancelled)")
	}

	// Every promoted dimension still surfaces, at count 0 (no rollup to count from).
	autoByName := map[string]*commonv1.PropertyKeyMeta{}
	for _, k := range resp.GetAutoPropertyKeys() {
		autoByName[k.GetName()] = k
	}
	for _, dim := range []string{"$country", "$browser"} {
		m, ok := autoByName[dim]
		if !ok {
			t.Errorf("expected promoted dimension %q despite rollup failure, got: %v", dim, autoByName)
			continue
		}
		if m.GetCount() != 0 {
			t.Errorf("%s: degraded count = %d, want 0", dim, m.GetCount())
		}
	}

	// The degraded result must NOT be cached. The cache key mirrors
	// GetFilterSchema's construction for (projectID, no kind, no types).
	cacheKey := "filterschema:" + projectID
	if n, err := rd.Client.Exists(ctx, cacheKey).Result(); err != nil {
		t.Fatalf("redis exists: %v", err)
	} else if n != 0 {
		t.Errorf("degraded schema must not be cached, but cache key %q is present", cacheKey)
	}
}

// Someone who waits for an event asks for it once a minute, so an answer without it is out of date sooner than the others.
func TestServiceGetFilterSchemaKeepsAnAbsentEventBriefly(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ch := testutil.SetupClickHouse(t)
	rd := testutil.SetupRedis(t)
	svc := insights.NewService(insights.NewExecutor(ch.Conn), rd.Client)

	for _, tt := range []struct {
		name, kind string
		kept       time.Duration
	}{
		{"an event that isn't in yet", "signup", 30 * time.Second},
		{"an event that is in", "page_view", 5 * time.Minute},
		{"the list of events", "", 5 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			projectID := xid.New().String()
			sendEvent(t, ch, projectID, "page_view", "free")
			checkKept(t, rd, tt.kept, func() { sendEvent(t, ch, projectID, "signup", "free") }, func() bool {
				resp, err := svc.GetFilterSchema(t.Context(), projectID, tt.kind, nil)
				if err != nil {
					t.Fatalf("GetFilterSchema: %v", err)
				}
				return slices.ContainsFunc(resp.GetEvents(), func(e *commonv1.EventNameMeta) bool { return e.GetName() == "signup" })
			})
		})
	}
}

// A filter can be set on an event before it comes in, so a list with no values may only be early.
func TestServiceGetPropertyValuesKeepsAnEmptyListBriefly(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ch := testutil.SetupClickHouse(t)
	rd := testutil.SetupRedis(t)
	svc := insights.NewService(insights.NewExecutor(ch.Conn), rd.Client)

	for _, tt := range []struct {
		name, first string // the event that is in when the list is first asked for
		kept        time.Duration
	}{
		{"no values", "page_view", 5 * time.Minute},
		{"one value", "signup", time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			projectID := xid.New().String()
			sendEvent(t, ch, projectID, tt.first, "free")
			checkKept(t, rd, tt.kept, func() { sendEvent(t, ch, projectID, "signup", "pro") }, func() bool {
				values, err := svc.GetPropertyValues(t.Context(), projectID, "plan", "signup", commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM)
				if err != nil {
					t.Fatalf("GetPropertyValues: %v", err)
				}
				return slices.Contains(values, "pro")
			})
		})
	}
}

func sendEvent(t *testing.T, ch *testutil.TestClickHouse, projectID, kind, plan string) {
	t.Helper()
	if err := ch.Conn.Exec(t.Context(),
		`INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, custom_properties) VALUES (generateUUIDv4(), ?, 'u1', ?, generateUUIDv4(), now64(3), map('plan', ?))`,
		projectID, kind, plan,
	); err != nil {
		t.Fatalf("insert %s: %v", kind, err)
	}
}

// checkKept checks how long an answer is kept. What comes in after it is still missing 10 seconds before that is over, and
// there a second after it. Nothing waits: every key in Redis loses that much of the time it has left.
func checkKept(t *testing.T, rd *testutil.TestRedis, kept time.Duration, comesIn func(), isThere func() bool) {
	t.Helper()
	pass := func(d time.Duration) {
		t.Helper()
		keys, err := rd.Client.Keys(t.Context(), "*").Result()
		if err != nil {
			t.Fatalf("redis keys: %v", err)
		}
		for _, key := range keys {
			if err := rd.Client.PExpire(t.Context(), key, rd.Client.PTTL(t.Context(), key).Val()-d).Err(); err != nil {
				t.Fatalf("redis pexpire: %v", err)
			}
		}
	}

	if isThere() {
		t.Fatal("there before it came in")
	}
	comesIn()
	pass(kept - 10*time.Second)
	if isThere() {
		t.Errorf("a new answer after %v, want the kept one", kept-10*time.Second)
	}
	pass(11 * time.Second)
	if !isThere() {
		t.Errorf("still the kept answer after %v, want a new one", kept+time.Second)
	}
}

func TestServiceGetPropertyValues(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	rd := testutil.SetupRedis(t)
	pg := testutil.SetupPostgres(t)

	projectID := seedTestProject(t, ctx, pg)
	seedServiceEvents(t, ctx, ch, projectID)
	seedServiceProfiles(t, ctx, ch, pg, projectID)

	executor := insights.NewExecutor(ch.Conn)
	svc := insights.NewService(executor, rd.Client)

	t.Run("auto_property", func(t *testing.T) {
		values, err := svc.GetPropertyValues(ctx, projectID, "$country", "",
			commonv1.PropertySource_PROPERTY_SOURCE_AUTO)
		if err != nil {
			t.Fatalf("GetPropertyValues: %v", err)
		}
		if len(values) == 0 {
			t.Error("expected at least one auto property value")
		}
	})

	t.Run("profile_property", func(t *testing.T) {
		values, err := svc.GetPropertyValues(ctx, projectID, "plan", "",
			commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)
		if err != nil {
			t.Fatalf("GetPropertyValues: %v", err)
		}
		if len(values) == 0 {
			t.Error("expected at least one profile property value")
		}
	})

	t.Run("cache_hit", func(t *testing.T) {
		vals1, err := svc.GetPropertyValues(ctx, projectID, "$country", "",
			commonv1.PropertySource_PROPERTY_SOURCE_AUTO)
		if err != nil {
			t.Fatalf("GetPropertyValues (first): %v", err)
		}
		vals2, err := svc.GetPropertyValues(ctx, projectID, "$country", "",
			commonv1.PropertySource_PROPERTY_SOURCE_AUTO)
		if err != nil {
			t.Fatalf("GetPropertyValues (cached): %v", err)
		}
		if len(vals1) != len(vals2) {
			t.Errorf("cached result length mismatch: %d vs %d", len(vals1), len(vals2))
		}
	})

	t.Run("unsupported_source", func(t *testing.T) {
		if _, err := svc.GetPropertyValues(ctx, projectID, "$country", "",
			commonv1.PropertySource(99)); err == nil {
			t.Error("expected error for unsupported source")
		}
	})
}

func TestNewServicePanicsOnNilDeps(t *testing.T) {
	executor := &insights.Executor{}

	t.Run("nil_executor", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Error("expected panic for nil executor")
			}
		}()
		insights.NewService(nil, nil)
	})

	t.Run("nil_redis", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Error("expected panic for nil redis")
			}
		}()
		insights.NewService(executor, nil)
	})
}

func TestGroupSeriesBoundsCheck(t *testing.T) {
	rows := []insights.TrendRow{
		{Time: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), EventKind: "pv", Breakdowns: []string{}, Value: 10},
	}
	if _, err := insights.GroupSeries(t.Context(), rows, []string{"$country"}, 0, 1, false); err == nil {
		t.Error("expected error for mismatched breakdowns/properties")
	}
}

func seedTestProject(t *testing.T, ctx context.Context, pg *testutil.TestPostgres) string {
	t.Helper()

	orgID := xid.New().String()
	projectID := xid.New().String()

	if _, err := pg.PgW.Exec(ctx,
		`INSERT INTO orgs (id, display_name) VALUES ($1, $2)`,
		orgID, "test-org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}

	if _, err := pg.PgW.Exec(ctx,
		`INSERT INTO projects (id, org_id, display_name) VALUES ($1, $2, $3)`,
		projectID, orgID, "test-project",
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	return projectID
}

func seedServiceEvents(t *testing.T, ctx context.Context, ch *testutil.TestClickHouse, projectID string) {
	t.Helper()

	now := time.Now().UTC().Add(-10 * time.Minute).Truncate(5 * time.Minute)

	type eventRow struct {
		kind   string
		user   string
		auto   map[string]chcol.Variant
		custom map[string]chcol.Variant
	}

	// chcol.NewVariantWithType explicitly tags each value with the ClickHouse
	// Variant branch name, matching the column declaration:
	//   Variant(String, Int64, Float64, Bool, DateTime64(3)).
	// Without explicit type the driver tries each branch in declaration order,
	// which can pick the wrong branch for int64 and time.Time values.
	events := []eventRow{
		{
			kind: "page_view", user: "alice",
			auto: map[string]chcol.Variant{"$country": chcol.NewVariantWithType("US", "String")},
			custom: map[string]chcol.Variant{
				"load_time":  chcol.NewVariantWithType(1.25, "Float64"),
				"is_cached":  chcol.NewVariantWithType(true, "Bool"),
				"plan_name":  chcol.NewVariantWithType("pro", "String"),
				"user_id":    chcol.NewVariantWithType(int64(42), "Int64"),
				"shipped_at": chcol.NewVariantWithType(time.Date(2026, 4, 30, 10, 0, 0, 0, time.UTC), "DateTime64(3)"),
			},
		},
		{
			kind: "page_view", user: "bob",
			auto: map[string]chcol.Variant{"$country": chcol.NewVariantWithType("GB", "String")},
			custom: map[string]chcol.Variant{
				"load_time":  chcol.NewVariantWithType(0.95, "Float64"),
				"is_cached":  chcol.NewVariantWithType(false, "Bool"),
				"plan_name":  chcol.NewVariantWithType("free", "String"),
				"user_id":    chcol.NewVariantWithType(int64(43), "Int64"),
				"shipped_at": chcol.NewVariantWithType(time.Date(2026, 4, 30, 10, 5, 0, 0, time.UTC), "DateTime64(3)"),
			},
		},
		{
			kind: "purchase", user: "alice",
			auto: map[string]chcol.Variant{"$country": chcol.NewVariantWithType("US", "String")},
			custom: map[string]chcol.Variant{
				"revenue": chcol.NewVariantWithType(99.50, "Float64"),
				"coupon":  chcol.NewVariantWithType("SPRING", "String"),
			},
		},
	}

	// Use PrepareBatch (binary native protocol) for Map(String, Variant(...))
	// to ensure the typed Variant branches land correctly. Exec (HTTP) does
	// not reliably carry Variant type discriminators for map values.
	batch, err := ch.Conn.PrepareBatch(ctx, chq.EventsInsertStmt)
	if err != nil {
		t.Fatalf("prepare batch: %v", err)
	}

	for _, e := range events {
		promoted, restAuto := chq.SplitPromotedAutoVariantMap(e.kind, e.auto)
		args := []any{uuid.New().String(), projectID, e.user, e.kind, restAuto, e.custom}
		args = append(args, promoted.AppendArgs()...)
		args = append(args, now, uuid.New().String())
		if err := batch.Append(args...); err != nil {
			t.Fatalf("append event: %v", err)
		}
	}

	if err := batch.Send(); err != nil {
		t.Fatalf("send event batch: %v", err)
	}
}

// TestProfilePropertyKeysMV_TypeInference covers the refreshable MV
// (migration 004's property_keys_profile_current_mv) end-to-end against the
// JSON-typed properties column from migration 003. It inserts profiles whose
// JSON values exercise every primitive type the Go-side
// variantTypeToPropertyValueType switch recognises, forces a refresh, and
// asserts the materialised value_type column matches.
//
// Why this test exists: TestServiceGetFilterSchema seeds property_keys_profile_current
// directly to keep that test focused on the filter-schema response shape. That
// bypasses the MV entirely, so a regression to the JSONAllPathsWithTypes
// projection would surface only in production. This test takes the slower
// "actually refresh the MV" path to pin the SQL semantic.
func TestProfilePropertyKeysMV_TypeInference(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()

	now := time.Now().UTC()
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time, insert_time) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		xid.New().String(), projectID, "alice",
		`{"plan": "pro", "ltv": 1234, "score": 99.5, "verified": true, "tags": ["a", "b"]}`,
		uint8(0), now, now, now,
	); err != nil {
		t.Fatalf("insert profile: %v", err)
	}

	// The MV was created with an initial refresh on test startup (empty), so
	// REFRESH+WAIT here picks up the inserted row.
	if err := ch.Conn.Exec(ctx, `SYSTEM REFRESH VIEW property_keys_profile_current_mv`); err != nil {
		t.Fatalf("refresh MV: %v", err)
	}
	if err := ch.Conn.Exec(ctx, `SYSTEM WAIT VIEW property_keys_profile_current_mv`); err != nil {
		t.Fatalf("wait MV: %v", err)
	}

	rows, err := ch.Conn.Query(ctx,
		`SELECT key, value_type FROM property_keys_profile_current WHERE project_id = ? ORDER BY key`,
		projectID,
	)
	if err != nil {
		t.Fatalf("query property_keys_profile_current: %v", err)
	}
	defer func() { _ = rows.Close() }()

	got := map[string]string{}
	for rows.Next() {
		var key, valueType string
		if err := rows.Scan(&key, &valueType); err != nil {
			t.Fatalf("scan row: %v", err)
		}
		got[key] = valueType
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}

	want := map[string]string{
		"plan":     "String",
		"ltv":      "Int64",
		"score":    "Float64",
		"verified": "Bool",
		// Array(Nullable(String)) is structured: it surfaces verbatim and the Go
		// switch falls it through to OTHER. Pinned here so a refactor that
		// changes the CH type name updates both sides together.
		"tags": "Array(Nullable(String))",
	}
	for k, wantType := range want {
		if got[k] != wantType {
			t.Errorf("property %q: value_type = %q, want %q (full map: %v)", k, got[k], wantType, got)
		}
	}
}

// TestProfilePropertyKeysMV_EmptyPropertiesYieldNoRows pins the equivalence
// of the removed `notEmpty(properties)` guard in migration 004's profile MV.
// JSON columns have no string-emptiness concept, but a profile inserted with
// `properties = '{}'` must still produce zero rows from
// `ARRAY JOIN JSONAllPathsWithTypes(properties)` so the property_keys view
// doesn't surface phantom keys.
func TestProfilePropertyKeysMV_EmptyPropertiesYieldNoRows(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()

	now := time.Now().UTC()
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time, insert_time) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		xid.New().String(), projectID, "empty-bag",
		`{}`,
		uint8(0), now, now, now,
	); err != nil {
		t.Fatalf("insert profile: %v", err)
	}

	if err := ch.Conn.Exec(ctx, `SYSTEM REFRESH VIEW property_keys_profile_current_mv`); err != nil {
		t.Fatalf("refresh MV: %v", err)
	}
	if err := ch.Conn.Exec(ctx, `SYSTEM WAIT VIEW property_keys_profile_current_mv`); err != nil {
		t.Fatalf("wait MV: %v", err)
	}

	var count uint64
	if err := ch.Conn.QueryRow(ctx,
		`SELECT count() FROM property_keys_profile_current WHERE project_id = ?`,
		projectID,
	).Scan(&count); err != nil {
		t.Fatalf("count property_keys_profile_current: %v", err)
	}
	if count != 0 {
		t.Errorf("got %d MV rows for empty-properties profile, want 0", count)
	}
}

// A key is listed once its event lands, however late, with the type it was first seen with.
func TestEventPropertyKeysOnInsert(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()

	row := func(ago time.Duration, auto, custom string) string {
		return fmt.Sprintf("(generateUUIDv4(), '%s', 'u1', 'page_view', generateUUIDv4(), now64(3) - toIntervalSecond(%d), %s, %s)",
			projectID, int(ago.Seconds()), auto, custom)
	}
	insert := func(rows ...string) {
		t.Helper()
		if err := ch.Conn.Exec(ctx,
			"INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, auto_properties, custom_properties) VALUES "+strings.Join(rows, ", "),
		); err != nil {
			t.Fatalf("insert events: %v", err)
		}
	}
	insert(row(30*time.Minute, "map('$lib', 'web')", "map()"), row(30*time.Minute, "map()", "map('late', 'x')"),
		row(60*24*time.Hour, "map()", "map('old', 'x')"))
	insert(row(10*time.Minute, "map()", "map('amount', toInt64(6))"))
	insert(row(30*time.Minute, "map()", "map('amount', 'five')"))
	// The earliest Int64 arrives last and shares a block with a later one, so it
	// sets the type only if both the view and the merge keep the min.
	insert(row(50*time.Minute, "map()", "map('amount', toInt64(5))"), row(5*time.Minute, "map()", "map('amount', toInt64(7))"))
	// Reads aggregate unmerged rows themselves, so only a merge tests the table's own functions.
	if err := ch.Conn.Exec(ctx, "OPTIMIZE TABLE property_keys_event_monthly FINAL"); err != nil {
		t.Fatalf("optimize: %v", err)
	}

	listed := func(build func(projectID, eventKind string) (string, []any, error)) map[string]insights.AggregateKeyMeta {
		t.Helper()
		query, args, err := build(projectID, "")
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		keys, err := insights.NewExecutor(ch.Conn).QueryAggregateKeys(ctx, projectID, query, args)
		if err != nil {
			t.Fatalf("QueryAggregateKeys: %v", err)
		}
		out := map[string]insights.AggregateKeyMeta{}
		for _, k := range keys {
			out[k.Key+"/"+k.ValueType] = k
		}
		return out
	}
	custom := listed(insights.BuildCustomPropertyKeysQuery)
	if got, want := slices.Sorted(maps.Keys(custom)), []string{"amount/Int64", "late/String", "old/String"}; !slices.Equal(got, want) {
		t.Errorf("custom keys = %v, want %v", got, want)
	}
	if got, want := slices.Sorted(maps.Keys(listed(insights.BuildAutoPropertyKeysQuery))), []string{"$lib/String"}; !slices.Equal(got, want) {
		t.Errorf("auto keys = %v, want %v", got, want)
	}
	amount := custom["amount/Int64"]
	if amount.Count != 4 {
		t.Errorf("amount count = %d, want 4", amount.Count)
	}
	if ago := time.Since(amount.LastSeen); ago < 4*time.Minute || ago > 6*time.Minute {
		t.Errorf("amount last seen %v ago, want about 5m", ago)
	}
}

func seedServiceProfiles(t *testing.T, ctx context.Context, ch *testutil.TestClickHouse, pg *testutil.TestPostgres, projectID string) {
	t.Helper()

	profs := []struct {
		externalID string
		properties string
	}{
		{"alice", `{"plan": "pro", "role": "admin"}`},
		{"bob", `{"plan": "free", "role": "member"}`},
	}

	now := time.Now().UTC()

	for _, p := range profs {
		profileID := xid.New().String()

		if _, err := pg.PgW.Exec(ctx,
			`INSERT INTO profiles (id, project_id, external_id, properties) VALUES ($1, $2, $3, $4::jsonb)`,
			profileID,
			projectID,
			p.externalID,
			p.properties,
		); err != nil {
			t.Fatalf("insert profile (postgres): %v", err)
		}

		if err := ch.Conn.Exec(ctx,
			`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time, insert_time) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			profileID,
			projectID,
			p.externalID,
			p.properties,
			uint8(0),
			now,
			now,
			now,
		); err != nil {
			t.Fatalf("insert profile (clickhouse): %v", err)
		}

		for _, key := range []string{"plan", "role"} {
			if err := ch.Conn.Exec(ctx,
				`INSERT INTO property_keys_profile_current (project_id, map_type, kind, key, value_type, event_count, last_seen) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				projectID, "profile", "", key, "String", uint64(1), now,
			); err != nil {
				t.Fatalf("insert profile property key current: %v", err)
			}
		}
	}
}
