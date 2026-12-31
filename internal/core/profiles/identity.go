package profiles

import (
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

// IdentityUnionCTE is the definition of "which distinct_ids are this person"
// for SQL read paths: one (project_id, distinct_id, profile_id) row per
// distinct_id owned by a non-deleted profile: id, external_id, alias ids.
// Join it onto an events scan (IdentityJoinedEvents) and group by
// IdentityUserKeyExpr to stitch a person across the identify() boundary.
//
// One row per (project_id, distinct_id): ids can collide across profiles (one
// profile's external_id is another's alias), and min(profile_id) resolves that
// to a single owner so independent joins in one query cannot disagree.
//
// Register via WithIdentityUnion, which supplies the two CTEs read by name.
// ClickHouse inlines a CTE per reference, so every reference re-runs both
// aggregations; keep references per query to the minimum the shape needs.
//
// The alias join carries project_id because this reads the CTEs by name: the
// predicate is what scopes whatever the caller actually registered.
//
// A cookieless id can never appear here: Identify's anonymous_id is pinned to
// ^$|^anon- and external_id rejects the prefix.
//
// claimedIDsCTE deliberately does NOT use this union: its set includes
// soft-deleted tombstones (a tombstoned id must stay invisible), while this
// union is the *live* identity set.
func IdentityUnionCTE() *chq.Query {
	return chq.NewQuery().
		Select("project_id", "dist_id AS distinct_id", "min(profile_id) AS profile_id").
		From(`(
SELECT p.project_id AS project_id, p.id AS profile_id,
arrayDistinct(arrayFilter(x -> x != '', arrayConcat([p.id, p.external_id], a.alias_ids))) AS dist_ids
FROM latest_profiles p
LEFT JOIN (
SELECT project_id, profile_id, groupArray(alias_id) AS alias_ids
FROM latest_profile_aliases
GROUP BY project_id, profile_id
) a ON a.project_id = p.project_id AND a.profile_id = p.id
WHERE p.is_deleted = 0
) ARRAY JOIN dist_ids AS dist_id`).
		GroupBy("project_id", "dist_id")
}

// WithIdentityUnion registers the latest_profiles, latest_profile_aliases and
// identity_union CTEs on q in dependency order, returning q for chaining.
func WithIdentityUnion(q *chq.Query, projectID string) *chq.Query {
	return q.
		With("latest_profiles", LatestProfilesCTE(projectID)).
		With("latest_profile_aliases", LatestProfileAliasesCTE(projectID)).
		With("identity_union", IdentityUnionCTE())
}

// IdentityJoinedEvents is the FROM fragment joining an events scan (alias e)
// to the identity_union CTE (alias i). identity_union is keyed one row per
// distinct_id, so the join cannot multiply event rows; ANY keeps that true by
// construction rather than by trusting the CTE. Build the scan's
// conditions with alias "e": ClickHouse resolves a bare distinct_id to the
// left table silently, so a missed alias is right by luck, not caught.
//
// The join carries project_id for the same reason the CTE's own alias join
// does: identity_union is registered by name, so the predicate is what keeps
// resolution inside one tenant.
func IdentityJoinedEvents() string {
	return IdentityJoined("events")
}

// IdentityJoined is IdentityJoinedEvents for another table with a project_id and a distinct_id.
func IdentityJoined(table string) string {
	return table + " e " + identityJoin
}

// IdentityJoinedNewestEvents is IdentityJoinedEvents with only the newest copy of
// an event that arrived more than once, the one ClickHouse keeps when it merges
// them. The scan's conditions go by that copy, so an older one that passes a
// filter can't stand in for a newer one that doesn't. Pair it with
// chq.Query.WithPrewhereIfFinal; docs/architecture/clickhouse.md says when FINAL
// is worth its cost.
func IdentityJoinedNewestEvents() string {
	return "events e FINAL " + identityJoin
}

const identityJoin = "LEFT ANY JOIN identity_union i ON i.project_id = e.project_id AND i.distinct_id = e.distinct_id"

// IdentityUserKeyExpr is the canonical person key for a row of
// IdentityJoinedEvents: the profile id when the event's distinct_id belongs to
// a profile, the raw distinct_id otherwise (an unmatched LEFT ANY JOIN yields
// an empty profile_id, the String default).
func IdentityUserKeyExpr() string {
	return "if(i.profile_id = '', e.distinct_id, i.profile_id)"
}
