package profiles

import (
	"context"
	"errors"
	"log/slog"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// personMatch is the kind of id a lookup takes.
type personMatch int

const (
	// matchAnyID takes a pug profile id, an anonymous id linked to a profile,
	// or an external id. An id nobody claims is an anonymous person when it
	// has activity of its own.
	matchAnyID personMatch = iota
	// matchExternalID takes an external id only.
	matchExternalID
)

// getPerson looks one person up with a single query, personLookupQuery. An
// empty id names nobody: anonymous people have an empty external id, and so
// does a profile that never had one, so it is refused before any query.
func (s *Service) getPerson(ctx context.Context, projectID, id string, includeBots bool, match personMatch) (Profile, error) {
	if id == "" {
		return Profile{}, ErrProfileNotFound
	}
	if s == nil || s.ch == nil {
		return Profile{}, errors.New("profiles: clickhouse conn is nil")
	}
	q, err := personLookupQuery(projectID, id, includeBots, match)
	if err != nil {
		return Profile{}, err
	}
	sql, args, err := q.Build()
	if err != nil {
		return Profile{}, err
	}
	rows, err := s.ch.Query(ctx, sql, args...)
	if err != nil {
		return Profile{}, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.ErrorContext(ctx, "failed to close ClickHouse rows", slogx.Error(err))
			telemetry.RecordError(ctx, err)
		}
	}()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return Profile{}, err
		}
		// activity aggregates with no GROUP BY, so the query always has a row.
		return Profile{}, errors.New("profiles: person lookup returned no row")
	}
	profile, err := scanProfile(ctx, rows)
	if err != nil {
		return Profile{}, err
	}
	if err := rows.Err(); err != nil {
		return Profile{}, err
	}
	if profile.ID != "" {
		return profile, nil
	}
	// No live profile matched, so any activity is the id's own, which only
	// matchAnyID reads: an anonymous person, built as personsCTE builds one.
	if profile.Activity == nil {
		return Profile{}, ErrProfileNotFound
	}
	profile.ID = id
	profile.ProjectID = projectID
	profile.CreateTime = profile.Activity.FirstSeen
	profile.UpdateTime = profile.Activity.LastSeen
	if passive := profile.Activity.LastPassiveEvent; passive.After(profile.UpdateTime) {
		profile.UpdateTime = passive
	}
	return profile, nil
}

// personLookupQuery finds one person and adds up their activity, in one row
// in scanProfile's order. The row's id is empty when no live profile matched.
//
// matched is the live profile the id names. Under matchAnyID the pug id comes
// first, then the profile an anonymous id was last linked to, then the
// external id; people sharing an external id resolve to the latest updated,
// then the highest id. A link is followed once, as identify makes it, so an
// id linked to another linked id names nobody.
//
// activity merges the states of the ids identity_union gives that profile,
// the same ids the list counts for them. Under matchAnyID it also takes the
// id itself when nobody claims it, which makes it an anonymous person.
// claimed_ids keeps deleted profiles, so a deleted person's ids never count
// as anyone's own.
//
// ClickHouse runs a CTE again at each reference, and matched has two, so the
// link is a scalar subquery, which runs once per query: as an IN over a CTE it
// read the project's links once more. distinct_id_activity_states is read
// once, by activity, on its primary key.
func personLookupQuery(projectID, id string, includeBots bool, match personMatch) (*chq.Query, error) {
	q := WithIdentityUnion(chq.NewQuery(), projectID)
	matched := chq.NewQuery().
		Select("id", "project_id", "external_id", "properties", "create_time", "update_time").
		From("latest_profiles").
		Where(chq.Eq("is_deleted", uint8(0)))
	ids := "states.distinct_id IN (SELECT distinct_id FROM identity_union WHERE profile_id IN (SELECT id FROM matched)"
	var idArgs []any
	switch match {
	case matchAnyID:
		linkSQL, linkArgs, err := linkTargetQuery(projectID, id).Build()
		if err != nil {
			return nil, err
		}
		link := "(" + linkSQL + ")"
		q = q.With("claimed_ids", claimedIDsCTE())
		matched = matched.
			SelectExpr("multiIf(id = ?, 0, id = "+link+", 1, 2) AS match_rank", append([]any{id}, linkArgs...)...).
			Where(chq.RawCond("(id = ? OR id = "+link+" OR external_id = ?)", append(append([]any{id}, linkArgs...), id)...)).
			OrderBy("match_rank", "update_time DESC", "id DESC")
		ids += " UNION ALL SELECT ? WHERE ? NOT IN claimed_ids"
		idArgs = []any{id, id}
	case matchExternalID:
		matched = matched.
			Where(chq.Eq("external_id", id)).
			OrderBy("update_time DESC", "id DESC")
	}
	activity := chq.NewQuery().
		Select(activityMerges()...).
		From("distinct_id_activity_states states").
		Where(
			chq.Eq("states.project_id", projectID),
			chq.RawCond(ids+")", idArgs...),
			chq.BotFilter(includeBots, "states"),
			// A crawler is never a person, as in the list.
			chq.RawCond("NOT startsWith(states.distinct_id, '"+crawlerIDPrefix+"')"),
		)
	q = q.
		With("matched", matched.Limit(1)).
		With("activity", activity).
		Select(append([]string{
			"m.create_time", "m.external_id", "m.id", "m.project_id", "m.properties", "m.update_time",
		}, activityColumns("a")...)...).
		From("activity a LEFT JOIN matched m ON 1 = 1").
		// matched is empty when no live profile matched, and the row must
		// survive that with matched's columns at their defaults, an empty id
		// among them. join_use_nulls would make them NULL, and the old planner
		// would run this join as a cross join and drop the row, so both
		// settings are pinned.
		WithJoinDefaults().
		WithAnalyzer()
	return q, nil
}

// linkTargetQuery is the profile an anonymous id was last linked to: one row,
// with an empty id when it is not linked.
func linkTargetQuery(projectID, aliasID string) *chq.Query {
	return chq.NewQuery().
		Select("argMax(profile_id, insert_time)").
		From("profile_aliases").
		Where(chq.Eq("project_id", projectID), chq.Eq("alias_id", aliasID))
}
