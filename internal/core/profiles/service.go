package profiles

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var unrecognisedJSONTypeCounter metric.Int64Counter

// degradedAliasErasureCounter counts erase-by-id requests whose alias resolved
// to a canonical with no live profile row. Tagged with outcome: "failed_closed"
// (a chained alias we refuse to partially erase; alert on this) or
// "residual_cleanup" (a terminal canonical already erased; benign).
var degradedAliasErasureCounter metric.Int64Counter

func init() {
	meter := otel.Meter("github.com/pug-sh/pug/internal/core/profiles")
	var err error
	// Monitoring guidance: a non-zero rate on this counter means CH/driver
	// emitted a Go type the unwrap switch doesn't handle. Those values are
	// dropped from Profile.Properties. Investigate the go_type label and add
	// an explicit case in unwrapJSONVariant if the new shape is legitimate.
	unrecognisedJSONTypeCounter, err = meter.Int64Counter(
		"profiles.unrecognised_json_type_total",
		metric.WithDescription("Profile JSON values whose underlying Go type the unwrap switch did not recognise. Tagged with go_type."),
	)
	if err != nil {
		// Logged at init time so operators see the registration failure on
		// startup; the global OTel meter still returns a non-nil counter so
		// subsequent .Add() calls are safe.
		slog.ErrorContext(context.Background(), "failed to register profiles.unrecognised_json_type_total counter", slogx.Error(err))
	}

	// Monitoring guidance: alert on outcome="failed_closed", a data-integrity
	// anomaly where an erase-by-id spanned an alias chain we could not fully
	// resolve and refused to partially erase. outcome="residual_cleanup" is the
	// benign post-erasure case and does not need alerting.
	degradedAliasErasureCounter, err = meter.Int64Counter(
		"profiles.degraded_alias_erasure_total",
		metric.WithDescription("Erase-by-id requests whose alias resolved to a canonical with no live profile row. Tagged with outcome (failed_closed|residual_cleanup)."),
	)
	if err != nil {
		slog.ErrorContext(context.Background(), "failed to register profiles.degraded_alias_erasure_total counter", slogx.Error(err))
	}
}

// recordDegradedAliasErasure bumps degradedAliasErasureCounter with the outcome
// tag. Kept here so the OTel metric imports stay in one file; erasure.go calls
// it without importing the metric/attribute packages.
func recordDegradedAliasErasure(ctx context.Context, outcome string) {
	degradedAliasErasureCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

var ErrProfileNotFound = errors.New("profile not found")

type Profile struct {
	CreateTime time.Time
	ExternalID string
	ID         string
	ProjectID  string
	Properties map[string]any
	UpdateTime time.Time
	Activity   *ProfileActivitySummary
}

// ProfileActivitySummary adds up a person's events. LastSeen is the time of their last
// active event and LastPassiveEvent that of their last passive one, which can come while
// they aren't there. Each is zero when they have none.
type ProfileActivitySummary struct {
	FirstSeen        time.Time
	LastSeen         time.Time
	LastPassiveEvent time.Time
	TotalEvents      int64
	Pageviews        int64
	Sessions         int64
	Browser          string
	BrowserVersion   string
	OS               string
	OSVersion        string
	Device           string
	Country          string
	Region           string
	City             string
	Bot              bool
}

// ListParams configures one page of List. After, when set, is the previous
// page's last ListedProfile.Key under the same Order, and the page starts
// past it. Event, when set, keeps the people who did it, and Insight those it
// counts. At most one of the two is set.
type ListParams struct {
	ProjectID   string
	PageSize    int32
	Filter      chq.Condition
	Event       *ListEvent
	Insight     *ListInsight
	IncludeBots bool
	Order       ListOrder
	After       *ListKey
}

// ListedProfile is a List row: the profile and its key in the list's order,
// as the query selected it. The next page seeks past exactly that key, so the
// seek cannot drift from the ORDER BY. Event is set when ListParams.Event is,
// and Funnel when ListParams.Insight is.
type ListedProfile struct {
	Profile
	Key    ListKey
	Event  *EventSummary
	Funnel *FunnelSummary
}

// overEvents names a list that reads the project's events, for the logs, and is
// empty for any other. Such a list reads events over any range, so it runs
// within the limits of an insight query.
func (p ListParams) overEvents() string {
	switch {
	case p.Event != nil:
		return "list profiles by event"
	case p.Insight != nil:
		return "list profiles by " + p.Insight.Of
	}
	return ""
}

type Service struct {
	ch      driver.Conn
	limited limitedReader // nil until WithLimitedReader
	pgW     *pgxpool.Pool
	write   *dbwrite.Queries
	read    *dbread.Queries
}

func NewService(pgW *pgxpool.Pool, ch driver.Conn) *Service {
	var write *dbwrite.Queries
	var read *dbread.Queries
	if pgW != nil {
		write = dbwrite.New(pgW)
		read = dbread.New(pgW)
	}
	return &Service{
		ch:    ch,
		pgW:   pgW,
		write: write,
		read:  read,
	}
}

// GetByID finds a person by any id pug knows them by, in one query: their pug
// profile id, an anonymous id an identify merge linked to them (so
// pre-identify URLs and event links keep working after the merge), or the
// external id the application assigned. An id that matches more than one
// person resolves in that order. An id nobody claims is an anonymous person
// when it has activity of its own. See personLookupQuery.
func (s *Service) GetByID(ctx context.Context, projectID, id string, includeBots bool) (Profile, error) {
	return s.getPerson(ctx, projectID, id, includeBots, matchAnyID)
}

// GetByExternalID finds the live person the application assigned externalID,
// the latest updated when several share it. It matches no other kind of id.
func (s *Service) GetByExternalID(ctx context.Context, projectID, externalID string, includeBots bool) (Profile, error) {
	return s.getPerson(ctx, projectID, externalID, includeBots, matchExternalID)
}

// HasPassiveEvents reports whether anybody in the project has a passive event.
func (s *Service) HasPassiveEvents(ctx context.Context, projectID string, includeBots bool) (bool, error) {
	sql, args, err := chq.NewQuery().
		Select("1").
		From("distinct_id_activity_states").
		Where(
			chq.Eq("project_id", projectID),
			chq.BotFilter(includeBots, ""),
			chq.RawCond("finalizeAggregation(last_passive_state) > toDateTime64(0, 3)"),
		).
		Limit(1).
		Build()
	if err != nil {
		return false, err
	}
	has := false
	err = s.eachRow(ctx, sql, args, func(driver.Rows) error {
		has = true
		return nil
	})
	return has, err
}

func (s *Service) List(ctx context.Context, params ListParams) ([]ListedProfile, error) {
	if s == nil || s.ch == nil {
		return nil, listNotSent(ctx, params, errors.New("profiles: clickhouse conn is nil"))
	}
	what := params.overEvents()
	if what != "" && s.limited == nil {
		return nil, listNotSent(ctx, params, errors.New("profiles: limited reader is nil"))
	}
	keys, err := listKeyExprsFor(params.Order)
	if err != nil {
		return nil, listNotSent(ctx, params, err)
	}
	wheres := []chq.Condition{
		chq.Eq("p.is_deleted", uint8(0)),
	}
	if params.After != nil {
		wheres = append(wheres, keys.seek(params.Order.Ascending, *params.After))
	}
	if !params.Filter.IsZero() {
		wheres = append(wheres, params.Filter)
	}

	q := personsQuery(params.ProjectID, params.IncludeBots)
	switch {
	case params.Event != nil:
		if q, err = withListEvent(q, params.ProjectID, *params.Event, params.IncludeBots); err != nil {
			return nil, listNotSent(ctx, params, err)
		}
	case params.Insight != nil:
		q = withListInsight(q, *params.Insight)
	}
	sql, args, err := q.
		Select(keys.selects()...).
		Where(wheres...).
		OrderBy(keys.orderBy(params.Order.Ascending)...).
		Limit(int64(params.PageSize)).
		Build()
	if err != nil {
		return nil, listNotSent(ctx, params, err)
	}

	items := make([]ListedProfile, 0)
	scan := func(rows driver.Rows) error {
		var has, isText uint8
		var item ListedProfile
		var dests []any
		switch {
		case params.Event != nil:
			item.Event = &EventSummary{}
			dests = append(dests, &item.Event.Count, &item.Event.Value)
		case params.Insight != nil:
			item.Funnel = &FunnelSummary{}
			dests = append(dests, &item.Funnel.Count, &item.Funnel.Values)
		}
		profile, err := scanProfile(ctx, rows, append(dests, keys.dests(&item.Key, &has, &isText)...)...)
		if err != nil {
			return err
		}
		item.Profile = profile
		item.Key.ID = profile.ID
		item.Key.HasValue = has == 1
		item.Key.IsText = isText == 1
		items = append(items, item)
		return nil
	}
	if what != "" {
		err = s.limited.EachRow(ctx, what, params.ProjectID, sql, args, scan)
	} else {
		err = s.eachRow(ctx, sql, args, scan)
	}
	if err != nil {
		return nil, err
	}
	return items, nil
}

// listNotSent logs and returns why List sent no query. For a list over events
// nobody else does: its reader logs only the queries it gets. Any other list's
// failures are logged by the caller.
func listNotSent(ctx context.Context, params ListParams, err error) error {
	if what := params.overEvents(); what != "" {
		slog.ErrorContext(ctx, "failed building a query", slogx.Error(err), slog.String("query", what), slog.String("project_id", params.ProjectID))
		telemetry.RecordError(ctx, err)
	}
	return err
}

// eachRow runs a query with no limits of its own and hands scan each row.
func (s *Service) eachRow(ctx context.Context, sql string, args []any, scan func(driver.Rows) error) error {
	rows, err := s.ch.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.ErrorContext(ctx, "failed to close ClickHouse rows", slogx.Error(err))
			telemetry.RecordError(ctx, err)
		}
	}()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// LatestProfilesCTE projects the latest state of each profile row
// (argMax by insert_time over the ReplacingMergeTree), project-scoped.
// Registered by WithIdentityUnion; identity_union reads it by name.
func LatestProfilesCTE(projectID string) *chq.Query {
	return chq.NewQuery().
		Select(
			"argMax(create_time, insert_time) AS create_time",
			"argMax(external_id, insert_time) AS external_id",
			"id",
			"project_id",
			"argMax(properties, insert_time) AS properties",
			"argMax(update_time, insert_time) AS update_time",
			"argMax(is_deleted, insert_time) AS is_deleted",
		).
		From("profiles").
		Where(chq.Eq("project_id", projectID)).
		GroupBy("project_id", "id")
}

// LatestProfileAliasesCTE projects the latest alias_id to profile_id mapping,
// project-scoped. Registered by WithIdentityUnion; identity_union reads it by
// name.
func LatestProfileAliasesCTE(projectID string) *chq.Query {
	return chq.NewQuery().
		Select(
			"alias_id",
			"argMax(profile_id, insert_time) AS profile_id",
			"project_id",
		).
		From("profile_aliases").
		Where(chq.Eq("project_id", projectID)).
		GroupBy("project_id", "alias_id")
}

// personsQuery assembles List's skeleton: the CTE chain that unions identified
// profiles, each joined to its activity summary, with derived anonymous
// persons, which carry their own, under the `p` alias that the caller-supplied
// filter conditions bind against. Callers add WHERE / ORDER BY / LIMIT. The
// two lookups use personLookupQuery instead, which adds up one person's
// activity rather than everyone's.
//
// CTE order is dependency order: identity_union and claimed_ids read the
// latest_* CTEs, anon_persons reads claimed_ids, identified_activity reads
// identity_union, and persons reads anon_persons and identified_activity.
//
// ClickHouse runs a CTE again at every reference, so anon_persons and every
// CTE that reads it have exactly one reader. A second one would repeat the
// GROUP BY over every distinct_id in the project on every page
// (TestPersonReadsComputeAnonymousPeopleOnce pins the scans).
func personsQuery(projectID string, includeBots bool) *chq.Query {
	return withPersons(projectID, includeBots).
		Select(profileSelectColumns()...).
		From("persons p")
}

// withPersons is an empty query that has persons and the CTEs it reads.
func withPersons(projectID string, includeBots bool) *chq.Query {
	return WithIdentityUnion(chq.NewQuery(), projectID).
		With("claimed_ids", claimedIDsCTE()).
		With("anon_persons", anonPersonsCTE(projectID, includeBots)).
		With("identified_activity", profileActivitySummaryCTE(projectID, includeBots)).
		With("persons", personsCTE())
}

// claimedIDsCTE projects every distinct_id already owned by the identify
// pipeline, i.e. the ids that must NOT surface as their own anonymous person:
//
//   - alias_ids: anonymous identities absorbed into an identified profile by
//     an identify merge. This is also what makes a MERGED identity's exclusion
//     resurrection-proof: a late event for a merged distinct_id re-fires the
//     activity MV, but the alias keeps the id claimed, so nothing reappears
//     (there is no row to un-delete; persons are derived, not written). (An
//     erased *unmerged* anon person is not claimed and may re-materialize on
//     genuinely new post-erasure activity. That is correct, not a resurrection.)
//   - profile ids, including soft-deleted tombstones (is_deleted is not
//     consulted): a tombstoned id must stay invisible, not resurface as a
//     derived person.
//   - non-empty external_ids: post-identify events are keyed by external_id;
//     without this every identified user would grow a trait-less anonymous
//     doppelganger.
//
// All three sets are identified-population-sized, so the anti-join stays cheap
// even when the anonymous population dominates.
func claimedIDsCTE() *chq.Query {
	return chq.NewQuery().
		Select("claimed_id").
		From(`(
SELECT alias_id AS claimed_id FROM latest_profile_aliases
UNION ALL
SELECT id AS claimed_id FROM latest_profiles
UNION ALL
SELECT external_id AS claimed_id FROM latest_profiles WHERE external_id != ''
) c`)
}

// anonPersonsCTE derives one person row per unclaimed distinct_id from the
// distinct_id_activity_states rollup, the identity materialization already
// maintained per (project_id, distinct_id) off the event stream. create_time
// is the merged first-seen. It is stable in the common case, but an
// out-of-order backfill can shift it earlier and list the person twice in one
// keyset pass (bounded; see docs/architecture/profiles.md). update_time is the
// time of the last event, a passive one too. The activity fields are named as
// profileActivitySummaryCTE's output, so personsCTE reads the two the same way.
//
// Cost posture: this is a streaming GROUP BY over the states table's own
// primary key, and only the state columns a reference actually uses are read.
// It is O(project distinct_ids) per query, the same class as the identified
// summary CTE, and every reference runs it again, so personsCTE is its only
// reader. A dedicated first-seen-ordered person index is the documented escape
// hatch if per-project cardinality outgrows it. That index cannot serve
// ListSortLastSeen, which moves on every active event.
func anonPersonsCTE(projectID string, includeBots bool) *chq.Query {
	return chq.NewQuery().
		Select(append([]string{"states.project_id AS project_id", "states.distinct_id AS id"}, activityMerges()...)...).
		From("distinct_id_activity_states states").
		Where(
			chq.Eq("states.project_id", projectID),
			// distinct_id != '': a blank-distinct_id event stream would otherwise
			// materialize a single id='' person; keep it out of the person set.
			chq.RawCond("states.distinct_id != ''"),
			chq.RawCond("states.distinct_id NOT IN claimed_ids"),
			chq.BotFilter(includeBots, "states"),
			// A crawler is never a person, with include_bots on or off.
			chq.RawCond("NOT startsWith(states.distinct_id, '"+crawlerIDPrefix+"')"),
		).
		GroupBy("states.project_id", "states.distinct_id")
}

// crawlerIDPrefix is crawler.DistinctIDPrefix, copied so that importing this
// package doesn't build the crawler table at start; a test pins the two.
const crawlerIDPrefix = "crawler-"

// personsCTE is the single relation the read queries page over: identified
// profiles, each LEFT JOINed to its activity summary, then the derived
// anonymous persons, which carry their own. The summary has one row per
// profile, so the join cannot repeat a profile, and the two branches never
// share an id, since anon_persons excludes every claimed one.
//
// Joining inside the identified branch keeps the join's hash table to
// identified people's activity. Anonymous people, usually most of a project,
// never enter it.
//
// UNION ALL matches by position, so both branches list the same columns in the
// same order (TestPersonsUnionBranchesAlign checks the names). The FROM stays
// one constant so the chqtenant lint can see it reads no table directly. The
// properties literal is cast to the profiles column's exact JSON type so the
// union types line up and profile-property filters (dot-path access,
// IS_NOT_SET, numeric subcolumns) evaluate against an anonymous person the
// same way they evaluate against a trait-less identified profile.
func personsCTE() *chq.Query {
	return chq.NewQuery().
		Select(
			"create_time", "external_id", "id", "project_id", "properties", "update_time", "is_deleted",
			"first_seen", "last_seen", "last_passive", "total_events", "pageviews", "sessions",
			"latest_browser", "latest_browser_version", "latest_os", "latest_os_version",
			"latest_device", "latest_country", "latest_region", "latest_city", "bot",
		).
		From(`(
SELECT
    lp.create_time AS create_time,
    lp.external_id AS external_id,
    lp.id AS id,
    lp.project_id AS project_id,
    lp.properties AS properties,
    lp.update_time AS update_time,
    lp.is_deleted AS is_deleted,
    ia.first_seen AS first_seen,
    ia.last_seen AS last_seen,
    ia.last_passive AS last_passive,
    ia.total_events AS total_events,
    ia.pageviews AS pageviews,
    ia.sessions AS sessions,
    ia.latest_browser AS latest_browser,
    ia.latest_browser_version AS latest_browser_version,
    ia.latest_os AS latest_os,
    ia.latest_os_version AS latest_os_version,
    ia.latest_device AS latest_device,
    ia.latest_country AS latest_country,
    ia.latest_region AS latest_region,
    ia.latest_city AS latest_city,
    ia.bot AS bot
FROM latest_profiles lp
LEFT JOIN identified_activity ia ON ia.project_id = lp.project_id AND ia.profile_id = lp.id
UNION ALL
SELECT
    first_seen  AS create_time,
    ''          AS external_id,
    id,
    project_id,
    CAST('{}', 'JSON(max_dynamic_paths = 1000)') AS properties,
    greatest(last_seen, last_passive) AS update_time,
    toUInt8(0)  AS is_deleted,
    first_seen,
    last_seen,
    last_passive,
    total_events,
    pageviews,
    sessions,
    latest_browser,
    latest_browser_version,
    latest_os,
    latest_os_version,
    latest_device,
    latest_country,
    latest_region,
    latest_city,
    bot
FROM anon_persons
) u`)
}

// resolveAliasTarget returns the canonical profile id an alias maps to,
// mirroring LatestProfileAliasesCTE's argMax-by-insert_time semantics for a
// single alias_id. ok is false when the id is not an alias.
func (s *Service) resolveAliasTarget(ctx context.Context, projectID, aliasID string) (string, bool, error) {
	query, args, err := linkTargetQuery(projectID, aliasID).Build()
	if err != nil {
		return "", false, err
	}
	rows, err := s.ch.Query(ctx, query, args...)
	if err != nil {
		return "", false, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.ErrorContext(ctx, "failed to close ClickHouse rows", slogx.Error(err))
			telemetry.RecordError(ctx, err)
		}
	}()

	if !rows.Next() {
		return "", false, rows.Err()
	}
	var profileID string
	if err := rows.Scan(&profileID); err != nil {
		return "", false, err
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	return profileID, profileID != "", nil
}

// profileActivitySummaryCTE aggregates per-IDENTIFIED-profile activity
// (registered as identified_activity in personsQuery; derived anonymous
// persons carry their own single-distinct_id summary via anonPersonsCTE) by
// joining the identity_union CTE (every distinct_id that maps to the profile)
// to the distinct_id_activity_states rollup and re-aggregating to one row per
// profile. identity_union's arrayDistinct dedups across all three id
// sources, so a value repeated between id, external_id and an alias_id yields
// one row and its state is merged once. personsCTE reads its activity columns
// by name, under the same names anonPersonsCTE gives its own.
func profileActivitySummaryCTE(projectID string, includeBots bool) *chq.Query {
	return chq.NewQuery().
		Select(append([]string{"identity.project_id", "identity.profile_id"}, activityMerges()...)...).
		From("identity_union identity INNER JOIN distinct_id_activity_states states ON states.project_id = identity.project_id AND states.distinct_id = identity.distinct_id").
		Where(
			chq.Eq("identity.project_id", projectID),
			chq.BotFilter(includeBots, "states"),
			// A profile identified as a crawler- id before the prefix was
			// reserved must not take the crawler's requests.
			chq.RawCond("NOT startsWith(states.distinct_id, '"+crawlerIDPrefix+"')"),
		).
		GroupBy("identity.project_id", "identity.profile_id")
}

// activityMerges merges distinct_id_activity_states rows, aliased states, into
// one activity summary. The list's identified and anonymous people and the
// one-person lookup all add activity up with it, so a person's summary is the
// same wherever it is read.
func activityMerges() []string {
	return []string{
		"minMerge(states.first_seen_state) AS first_seen",
		"maxMerge(states.last_active_state) AS last_seen",
		"maxMerge(states.last_passive_state) AS last_passive",
		"countMerge(states.total_events_state) AS total_events",
		"sumMerge(states.pageviews_state) AS pageviews",
		"uniqMerge(states.active_sessions_state) AS sessions",
		chq.LastBrowser.FromStates("states") + " AS latest_browser",
		chq.LastBrowserVersion.FromStates("states") + " AS latest_browser_version",
		chq.LastOS.FromStates("states") + " AS latest_os",
		chq.LastOSVersion.FromStates("states") + " AS latest_os_version",
		chq.LastDevice.FromStates("states") + " AS latest_device",
		chq.LastCountry.FromStates("states") + " AS latest_country",
		chq.LastRegion.FromStates("states") + " AS latest_region",
		chq.LastCity.FromStates("states") + " AS latest_city",
		"min(states.bot) AS bot",
	}
}

// scanProfile scans a profileSelectColumns row. extra receives any columns a
// caller selected after them, in order.
func scanProfile(ctx context.Context, rows driver.Rows, extra ...any) (Profile, error) {
	var profile Profile
	var rawProperties chcol.JSON
	var activity ProfileActivitySummary
	var totalEvents uint64
	var pageviews uint64
	var sessions uint64
	var bot uint8
	dest := []any{
		&profile.CreateTime,
		&profile.ExternalID,
		&profile.ID,
		&profile.ProjectID,
		&rawProperties,
		&profile.UpdateTime,
		&activity.FirstSeen,
		&activity.LastSeen,
		&activity.LastPassiveEvent,
		&totalEvents,
		&pageviews,
		&sessions,
		&activity.Browser,
		&activity.BrowserVersion,
		&activity.OS,
		&activity.OSVersion,
		&activity.Device,
		&activity.Country,
		&activity.Region,
		&activity.City,
		&bot,
	}
	if err := rows.Scan(append(dest, extra...)...); err != nil {
		return Profile{}, err
	}
	profile.Properties = unwrapJSONProperties(ctx, &rawProperties)
	if totalEvents > 0 {
		activity.LastSeen = chq.LastTime(activity.LastSeen)
		activity.LastPassiveEvent = chq.LastTime(activity.LastPassiveEvent)
		activity.TotalEvents = int64(totalEvents)
		activity.Pageviews = int64(pageviews)
		activity.Sessions = int64(sessions)
		// min over the person's state rows: every counted event was tagged, not just one.
		activity.Bot = bot == 1
		profile.Activity = &activity
	}
	return profile, nil
}

// unwrapJSONProperties converts a scanned chcol.JSON value into a
// map[string]any with native Go types so downstream consumers
// (structpb.NewStruct, log/JSON marshaling) handle them uniformly.
// Always returns a non-nil map; nil input is treated as empty.
//
// Top-level keys whose value unwraps to nil are dropped from the output. This
// catches unknown-type fallbacks from unwrapJSONVariant, which return nil so
// the unrecognised value never reaches API consumers as a debug string. Note
// that nested-level nils inside `map[string]any` recursion are NOT dropped;
// chcol.NestedMap() has already removed null Variants from the input at every
// depth, so the only way a nested nil can appear is via the same unknown-type
// fallback (rare; already observable via the WARN log + counter).
func unwrapJSONProperties(ctx context.Context, j *chcol.JSON) map[string]any {
	out := make(map[string]any)
	if j == nil {
		return out
	}
	for k, v := range j.NestedMap() {
		if val := unwrapJSONValue(ctx, v); val != nil {
			out[k] = val
		}
	}
	return out
}

// unwrapJSONValue dispatches by container shape: nested maps recurse, Variant
// cells (dynamic paths) route to unwrapJSONVariant, and raw values (typed
// declared subcolumns, where the driver hands back native Go types directly)
// are wrapped in a Variant so the same type switch normalises them. Otherwise
// time.Time / []*string / []chcol.JSON would leak into structpb.NewStruct and
// fail the entire profile read.
func unwrapJSONValue(ctx context.Context, v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = unwrapJSONValue(ctx, val)
		}
		return out
	case chcol.Variant:
		return unwrapJSONVariant(ctx, x)
	default:
		return unwrapJSONVariant(ctx, chcol.NewVariant(v))
	}
}

// unwrapJSONVariant materializes a single Variant cell. Native scalars pass
// through; time.Time normalizes to RFC3339Nano (so structpb consumers don't
// need a time case); array types flatten to []any. TestUnwrapJSONProperties
// pins each shape's mapping given a fixed Variant input; the catch for actual
// driver-shape drift is the testcontainer-backed integration tests
// (TestProfilePropertyKeysMV_TypeInference, TestGet_ReturnsProfile,
// TestList_BoolPropertyExcludedFromNumericFilter), which scan via the real
// driver and would fail loudly if delivered Go types changed.
//
// Unknown types drop the value (returns nil) + WARN log + counter increment
// so a CH type addition or driver change is observable rather than leaking
// debug strings to API consumers.
func unwrapJSONVariant(ctx context.Context, v chcol.Variant) any {
	switch x := v.Any().(type) {
	case nil:
		return nil
	case string, int64, float64, bool:
		return x
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case []*string:
		out := make([]any, len(x))
		for i, p := range x {
			if p != nil {
				out[i] = *p
			}
		}
		return out
	case []chcol.JSON:
		out := make([]any, len(x))
		for i := range x {
			out[i] = unwrapJSONProperties(ctx, &x[i])
		}
		return out
	default:
		// WARN (not ERROR): drop-and-continue keeps the API working for the
		// rest of the profile; the counter is the page-able drift signal.
		// Bump to ERROR only if the policy becomes "fail loud" instead of
		// "degrade silently".
		goType := truncateForLabel(fmt.Sprintf("%T", x))
		err := fmt.Errorf("unrecognised JSON value type %s in profile properties", goType)
		slog.WarnContext(ctx, "unwrapJSONVariant: dropping unrecognised value",
			slogx.Error(err), slog.String("go_type", goType))
		telemetry.RecordError(ctx, err)
		unrecognisedJSONTypeCounter.Add(ctx, 1, metric.WithAttributes(
			attribute.String("go_type", goType),
		))
		return nil
	}
}

// truncateForLabel bounds the cardinality of OTel attribute values derived
// from runtime type names. Parameterized or anonymous types can produce
// arbitrarily long names; capping prevents counter-series blow-out on the
// very signal designed to detect type drift.
func truncateForLabel(s string) string {
	const maxLabelLen = 64
	if len(s) <= maxLabelLen {
		return s
	}
	return s[:maxLabelLen]
}

func profileSelectColumns() []string {
	return append([]string{
		"p.create_time",
		"p.external_id",
		"p.id",
		"p.project_id",
		"p.properties",
		"p.update_time",
	}, activityColumns("p")...)
}

// activityColumns are scanProfile's columns after the six that say who the
// person is: an activity summary named as activityMerges names it, read from
// the relation aliased t. A person with no activity reads as zeros, also on a
// deployment that sets join_use_nulls.
func activityColumns(t string) []string {
	return []string{
		"coalesce(" + t + ".first_seen, toDateTime64(0, 3)) AS first_seen",
		"coalesce(" + t + ".last_seen, toDateTime64(0, 3)) AS last_seen",
		"coalesce(" + t + ".last_passive, toDateTime64(0, 3)) AS last_passive",
		"toUInt64(coalesce(" + t + ".total_events, 0)) AS total_events",
		"toUInt64(coalesce(" + t + ".pageviews, 0)) AS pageviews",
		"toUInt64(coalesce(" + t + ".sessions, 0)) AS sessions",
		"coalesce(" + t + ".latest_browser, '') AS latest_browser",
		"coalesce(" + t + ".latest_browser_version, '') AS latest_browser_version",
		"coalesce(" + t + ".latest_os, '') AS latest_os",
		"coalesce(" + t + ".latest_os_version, '') AS latest_os_version",
		"coalesce(" + t + ".latest_device, '') AS latest_device",
		"coalesce(" + t + ".latest_country, '') AS latest_country",
		"coalesce(" + t + ".latest_region, '') AS latest_region",
		"coalesce(" + t + ".latest_city, '') AS latest_city",
		"toUInt8(coalesce(" + t + ".bot, 0)) AS bot",
	}
}
