package profiles

import (
	"context"
	"fmt"
	"slices"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/app/dlq"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// state is what the databases have of the people in some messages.
type state struct {
	projects     map[string]bool // true if deleted
	byID         map[inProject]dbread.Profile
	byExternalID map[inProject]dbread.Profile
	devices      map[inProject]device
	erasures     map[inProject][]dbread.ListErasuresOfPeopleRow
	copies       map[inProject]profileCopy // ClickHouse's
	owners       map[inProject]string      // the profile of an anonymous id, in ClickHouse
}

type device struct {
	exists  bool
	owner   string // a profile's id, or empty
	updated time.Time
}

type profileCopy struct {
	updated time.Time
	deleted bool
}

// current says whether ClickHouse has p as Postgres does. A copy with a later time isn't: when two
// changes overlap, the one that Postgres stored last can have the earlier time.
func (s *state) current(p dbread.Profile) bool {
	c, ok := s.copies[inProject{p.ProjectID, p.ID}]
	return ok && !c.deleted && c.updated.Equal(p.UpdateTime.Time.Truncate(time.Millisecond))
}

// erased says whether an erasure covers what was accepted about id at a time, or at an unknown one.
// One that failed does too: it can be asked for again, and wouldn't find a profile made meanwhile.
func (s *state) erased(id inProject, accepted time.Time) bool {
	return slices.ContainsFunc(s.erasures[id], func(e dbread.ListErasuresOfPeopleRow) bool {
		return e.Open || !e.CompletedAt.Time.Before(accepted)
	})
}

// movedAfter says whether somebody else got a device after m was accepted, as far as Postgres can
// tell. A push subscription can do that too, which isn't in the profiles stream.
func (s *state) movedAfter(id inProject, m *message) bool {
	d := s.devices[id]
	return d.owner != "" && d.owner != s.byExternalID[m.person].ID && d.updated.After(m.accepted)
}

// revived has the erasures of a person that weren't completed when the profile was made that is
// there now, and don't name it, so they don't delete it.
func (s *state) revived(who inProject) []string {
	p, ok := s.byExternalID[who]
	if !ok {
		return nil
	}
	var ids []string
	for _, e := range s.erasures[who] {
		named := slices.ContainsFunc(s.erasures[inProject{p.ProjectID, p.ID}], func(n dbread.ListErasuresOfPeopleRow) bool { return n.ID == e.ID })
		if !named && (e.Open || e.CompletedAt.Time.After(p.CreateTime.Time)) {
			ids = append(ids, e.ID)
		}
	}
	return ids
}

func (r *restore) lookUp(ctx context.Context, messages []*message) (*state, error) {
	s := &state{
		devices:  map[inProject]device{},
		erasures: map[inProject][]dbread.ListErasuresOfPeopleRow{},
		copies:   map[inProject]profileCopy{},
		owners:   map[inProject]string{},
	}
	if len(messages) == 0 {
		return s, nil
	}
	projects := dlq.Distinct(messages, func(m *message) string { return m.person.projectID })
	anonymous := dlq.Distinct(messages, (*message).anonymousID)
	people := dbread.ListProfilesOfPeopleParams{
		ProjectIds:  projects,
		Ids:         dlq.Distinct(messages, (*message).profileID),
		ExternalIds: dlq.Distinct(messages, func(m *message) string { return m.identify.GetExternalId() }),
	}
	if err := r.lookUpProfiles(ctx, s, people); err != nil {
		return nil, err
	}
	profiles := s.profileIDs()
	if err := r.lookUpCopies(ctx, s, projects, slices.Concat(profiles, anonymous)); err != nil {
		return nil, fmt.Errorf("look people up in ClickHouse: %w", err)
	}
	if err := r.lookUpOwners(ctx, s, projects, anonymous); err != nil {
		return nil, fmt.Errorf("look anonymous ids up in ClickHouse: %w", err)
	}
	// Again, since somebody can have changed while ClickHouse answered.
	if err := r.lookUpProfiles(ctx, s, people); err != nil {
		return nil, err
	}

	read := dbread.New(r.Postgres)
	devices, err := read.ListProfilesOfDevices(ctx, dbread.ListProfilesOfDevicesParams{
		ProjectIds: projects,
		Ids:        dlq.Distinct(messages, func(m *message) string { return m.identify.GetDeviceId() }),
	})
	if err != nil {
		return nil, fmt.Errorf("look devices up in Postgres: %w", err)
	}
	for _, d := range devices {
		s.devices[inProject{d.ProjectID, d.ID}] = device{true, d.ProfileID.String, d.UpdateTime.Time}
	}
	// Only now, since asking for an erasure deletes the profile at the same moment.
	erasures, err := read.ListErasuresOfPeople(ctx, dbread.ListErasuresOfPeopleParams{
		ProjectIds: projects,
		People:     slices.Concat(people.ExternalIds, anonymous, profiles, s.profileIDs()),
	})
	if err != nil {
		return nil, fmt.Errorf("look up erased people: %w", err)
	}
	for _, e := range erasures {
		id := inProject{e.ProjectID, e.Person}
		s.erasures[id] = append(s.erasures[id], e)
	}
	if s.projects, err = r.KnownProjects(ctx, projects); err != nil {
		return nil, err
	}
	return s, dlq.Together(ctx, len(messages), func(ctx context.Context, i int) error {
		m := messages[i]
		erasures := len(s.erasures[m.person]) + len(s.erasures[m.inProject(m.anonymousID())])
		if erasures == 0 && s.devices[m.inProject(m.identify.GetDeviceId())].owner == "" {
			return nil
		}
		return r.findAccepted(ctx, m)
	})
}

func (s *state) profileIDs() []string {
	var ids []string
	for p := range s.byID {
		ids = append(ids, p.id)
	}
	return ids
}

func (r *restore) lookUpProfiles(ctx context.Context, s *state, people dbread.ListProfilesOfPeopleParams) error {
	rows, err := dbread.New(r.Postgres).ListProfilesOfPeople(ctx, people)
	if err != nil {
		return fmt.Errorf("look people up in Postgres: %w", err)
	}
	s.byID, s.byExternalID = map[inProject]dbread.Profile{}, map[inProject]dbread.Profile{}
	for _, p := range rows {
		s.byID[inProject{p.ProjectID, p.ID}] = p
		if p.ExternalID.Valid {
			s.byExternalID[inProject{p.ProjectID, p.ExternalID.String}] = p
		}
	}
	return nil
}

func (r *restore) lookUpCopies(ctx context.Context, s *state, projects, ids []string) error {
	return r.ask(ctx, ids, chq.NewQuery().
		Select("project_id", "id", "argMax(update_time, insert_time)", "argMax(is_deleted, insert_time)").
		From("profiles").
		Where(chq.In("project_id", projects), chq.RawCond("id IN (SELECT id FROM wanted)")).
		GroupBy("project_id", "id"),
		func(rows driver.Rows) error {
			var id inProject
			var updated time.Time
			var deleted uint8
			if err := rows.Scan(&id.projectID, &id.id, &updated, &deleted); err != nil {
				return err
			}
			s.copies[id] = profileCopy{updated, deleted == 1}
			return nil
		})
}

func (r *restore) lookUpOwners(ctx context.Context, s *state, projects, ids []string) error {
	return r.ask(ctx, ids, chq.NewQuery().
		Select("project_id", "alias_id", "argMax(profile_id, insert_time)").
		From("profile_aliases").
		Where(chq.In("project_id", projects), chq.RawCond("alias_id IN (SELECT id FROM wanted)")).
		GroupBy("project_id", "alias_id"),
		func(rows driver.Rows) error {
			var id inProject
			var owner string
			if err := rows.Scan(&id.projectID, &id.id, &owner); err != nil {
				return err
			}
			s.owners[id] = owner
			return nil
		})
}

// ask runs q, which finds ids in the external table wanted: so many could be too long for a query.
func (r *restore) ask(ctx context.Context, ids []string, q *chq.Query, scan func(driver.Rows) error) error {
	if len(ids) == 0 {
		return nil
	}
	wanted, err := ext.NewTable("wanted", ext.Column("id", "String"))
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := wanted.Append(id); err != nil {
			return err
		}
	}
	query, args, err := q.Build()
	if err != nil {
		return err
	}
	// ClickHouse's query cache, if a profile turns it on, goes by a query's text and not by wanted.
	fresh := ch.WithSettings(ch.Settings{"use_query_cache": 0})
	rows, err := r.ClickHouse.Query(ch.Context(ctx, ch.WithExternalTable(wanted), fresh), query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
