package purge

import (
	"context"
	"errors"
	"log/slog"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/jackc/pgx/v5"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/slogx"
)

var (
	ErrNoProject   = errors.New("purge: no project id")
	ErrLiveProject = errors.New("purge: project is live")
)

// afterRead runs after each of Check's reads of a table, with the table's name.
var afterRead = func(string) {}

var tables = []Table{
	{Name: "events"},
	{Name: "profiles"},
	{Name: "profile_aliases"},
	{Name: "distinct_id_activity_states"},
	{Name: "dashboard_event_rollup_daily"},
	// A rebuild of a 30-minute rollup (rollup30m) reads what purge and
	// retention deleted from its live table during the rebuild off the table's
	// floors, each project's lowest bucket, and deletes none of the rows events
	// still holds, so a purge that skips a busy events leaves the rows a
	// rebuild copies until its next pass. It relies on purge deleting every
	// row of a project, retention every row below a UTC month start, and no
	// merge dropping a row: a new way of deleting from these tables, or an
	// engine or TTL that drops rows in a merge, needs rollup30m/floor.go
	// revisited.
	{Name: "dashboard_event_rollup_30m", optional: true},
	{Name: "dashboard_event_rollup_30m_next", Copy: true},
	{Name: "dashboard_numeric_rollup_30m", optional: true},
	{Name: "dashboard_numeric_rollup_30m_next", Copy: true},
	{Name: "event_names"},
	{Name: "property_keys_event_monthly"},
	{Name: "property_keys_profile_current", Rebuilt: true},
}

// Filter selects the rows a delete removes.
type Filter struct {
	ProjectID string
}

func (f Filter) where() chq.Condition {
	return chq.Eq("project_id", f.ProjectID)
}

// Table is one ClickHouse table's state under a filter.
type Table struct {
	Name    string
	HasRows bool
	// A delete naming the project is queued or running.
	Deleting bool
	// The running delete's last failure. ClickHouse retries it on its own.
	FailReason string
	// Rebuilt from profiles every 5 minutes, so it is never deleted, only waited on.
	Rebuilt bool
	// A rebuild's copy of a rollup (rollup30m), which exists only while a
	// rebuild runs or after one was killed, and reads as empty where it doesn't.
	// It is never deleted, only waited on: a running rebuild swaps it in, and
	// the delete on the live table then covers its rows, while one a killed
	// rebuild left holds the deletion open until an operator drops it.
	Copy bool
	// The table's storage changed while Check read the tables, as a rebuild's
	// exchange swaps a rollup's storage with its copy's, or the table appeared
	// or went: Check may have read one storage under both names, or none, so
	// HasRows says nothing, and the deletion waits for a pass that reads it
	// again. The watch of a done deletion reads HasRows
	// as it reads, since a check that straddled an exchange can only miss rows
	// there, which the watch's next pass reads.
	Swapped bool
	// A 30-minute rollup, which a database lacks until it runs the migration
	// that creates it, and after a rollback past that migration: Check reads
	// one that doesn't exist as empty, as it does a missing copy, and one that
	// goes while Check reads the tables as swapped.
	optional bool
}

// storages returns the UUID of each of the tables that exists, by name: the
// UUID names the table's storage, which an exchange swaps. A rebuild's copy
// exists only while a rebuild runs, or after one was killed, and a 30-minute
// rollup only once its migration ran. Reading a missing table would fail, and
// ClickHouse logs every such failure, so Check reads only the copies and
// 30-minute rollups this finds.
func (s *Service) storages(ctx context.Context, f Filter) (map[string]string, error) {
	names := make([]string, len(tables))
	for i, t := range tables {
		names[i] = t.Name
	}
	query, args, err := chq.NewQuery().
		Select("name", "toString(uuid)").
		From("system.tables").
		Where(chq.RawCond("database = currentDatabase()"), chq.In("name", names)).
		Build()
	if err != nil {
		return nil, s.failed(ctx, f.ProjectID, "build the storages query", err)
	}
	rows, err := s.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, s.failed(ctx, f.ProjectID, "read the storages", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var name, uuid string
		if err := rows.Scan(&name, &uuid); err != nil {
			return nil, s.failed(ctx, f.ProjectID, "scan the storages", err)
		}
		out[name] = uuid
	}
	if err := rows.Err(); err != nil {
		return nil, s.failed(ctx, f.ProjectID, "read the storages", err)
	}
	return out, nil
}

// Check reports, per table, whether rows remain under f, whether a delete for
// the project is running, and whether the table's storage changed while Check
// read the tables.
func (s *Service) Check(ctx context.Context, f Filter) ([]Table, error) {
	if f.ProjectID == "" {
		return nil, s.failed(ctx, f.ProjectID, "check", ErrNoProject)
	}
	// Deletes before rows: one that finishes in between still reads as running.
	running, err := s.runningDeletes(ctx, f)
	if err != nil {
		return nil, err
	}
	before, err := s.storages(ctx, f)
	if err != nil {
		return nil, err
	}
	out := make([]Table, 0, len(tables))
	for _, t := range tables {
		if _, ok := before[t.Name]; !ok && (t.Copy || t.optional) {
			out = append(out, t)
			continue
		}
		if t.HasRows, err = s.hasRows(ctx, t, f); err != nil {
			return nil, err
		}
		t.FailReason, t.Deleting = running[t.Name]
		out = append(out, t)
		afterRead(t.Name)
	}
	after, err := s.storages(ctx, f)
	if err != nil {
		return nil, err
	}
	for i, t := range out {
		was, existed := before[t.Name]
		is, exists := after[t.Name]
		out[i].Swapped = existed != exists || was != is
	}
	return out, nil
}

// Start queues one delete on each table that still has rows under f, no delete
// running, no view rebuilding it and no rebuild filling it as a copy, and returns
// the tables it queued. It never waits on ClickHouse.
func (s *Service) Start(ctx context.Context, f Filter) ([]string, error) {
	if err := s.refuseLive(ctx, f); err != nil {
		return nil, err
	}
	state, err := s.Check(ctx, f)
	if err != nil {
		return nil, err
	}
	where := f.where()
	var queued []string
	for _, t := range state {
		if t.Rebuilt || t.Copy || !t.HasRows || t.Deleting {
			continue
		}
		// The builder only writes SELECTs.
		query := "ALTER TABLE " + t.Name + " DELETE WHERE " + where.SQL() + " SETTINGS mutations_sync = 0"
		if err := s.ch.Exec(ctx, query, where.Args()...); err != nil {
			return queued, s.failed(ctx, f.ProjectID, "queue delete on "+t.Name, err)
		}
		queued = append(queued, t.Name)
	}
	return queued, nil
}

func (s *Service) refuseLive(ctx context.Context, f Filter) error {
	if f.ProjectID == "" {
		return s.failed(ctx, f.ProjectID, "start", ErrNoProject)
	}
	_, err := s.read.GetProjectByID(ctx, f.ProjectID)
	switch {
	case err == nil:
		return s.failed(ctx, f.ProjectID, "start", ErrLiveProject)
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	default:
		return s.failed(ctx, f.ProjectID, "check the project is not live", err)
	}
}

func (s *Service) runningDeletes(ctx context.Context, f Filter) (map[string]string, error) {
	// Matched on the project id anywhere in the command, so an erasure running
	// for the project also counts.
	query, args, err := chq.NewQuery().
		Select("table", "latest_fail_reason").
		From("system.mutations").
		Where(
			chq.RawCond("database = currentDatabase()"),
			chq.Eq("is_done", 0),
			chq.RawCond("position(command, ?) > 0", f.ProjectID),
		).
		Build()
	if err != nil {
		return nil, s.failed(ctx, f.ProjectID, "build the running deletes query", err)
	}
	rows, err := s.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, s.failed(ctx, f.ProjectID, "read running deletes", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close running deletes", slogx.Error(err))
		}
	}()
	out := map[string]string{}
	for rows.Next() {
		var name, reason string
		if err := rows.Scan(&name, &reason); err != nil {
			return nil, s.failed(ctx, f.ProjectID, "scan running deletes", err)
		}
		if out[name] == "" {
			out[name] = reason
		}
	}
	if err := rows.Err(); err != nil {
		return nil, s.failed(ctx, f.ProjectID, "read running deletes", err)
	}
	return out, nil
}

// unknownTable is ClickHouse's error code for a table that doesn't exist.
const unknownTable = 60

func (s *Service) hasRows(ctx context.Context, t Table, f Filter) (bool, error) {
	query, args, err := chq.NewQuery().
		With("hit", chq.NewQuery().Select("1").From(t.Name).Where(f.where()).Limit(1)).
		Select("count()").
		From("hit").
		Build()
	if err != nil {
		return false, s.failed(ctx, f.ProjectID, "build the row check for "+t.Name, err)
	}
	var n uint64
	if err := s.ch.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		if ex, ok := errors.AsType[*clickhouse.Exception](err); ok && ex.Code == unknownTable && (t.Copy || t.optional) {
			// The table went since Check read which tables exist: a rebuild
			// dropped its copy, or a rollback a 30-minute rollup. Check's
			// second read of them finds it gone, so the table reads as
			// swapped. Every database has the other tables.
			return false, nil
		}
		return false, s.failed(ctx, f.ProjectID, "check rows in "+t.Name, err)
	}
	return n > 0, nil
}
