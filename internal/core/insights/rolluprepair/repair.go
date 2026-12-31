// Package rolluprepair finds where an event rollup counts otherwise than events does, and corrects it.
//
// The rollups are added up as events arrive. An event that arrives twice becomes one row of events once ClickHouse merges its
// copies, but the rollups have counted both, and an event that a view missed counts nowhere. A correction is a row with the
// difference in the rollup's correction column, which every read of a count adds up (docs/architecture/clickhouse.md).
package rolluprepair

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// Rollup is one of the two event rollups.
type Rollup struct {
	Table string
	// start is the column with the start of a row's half hour or day, step is how long that is, and of works it out from an
	// event. at reads one that is written as layout.
	start, of, at, layout string
	step                  time.Duration
}

var (
	// HalfHours is the 30-minute rollup.
	HalfHours = Rollup{
		Table: rollup30m.Table, start: "bucket", step: 30 * time.Minute,
		of: "toDateTime(toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC'), 'UTC')",
		at: "toDateTime(?, 'UTC')", layout: time.DateTime,
	}
	// Days is the daily rollup. Its days are those of ClickHouse's time zone.
	Days = Rollup{
		Table: "dashboard_event_rollup_daily", start: "day", step: 24 * time.Hour,
		of: "toDate(occur_time)", at: "toDate(?)", layout: time.DateOnly,
	}
)

// between limits the rollup's rows, and events, to the half hours or days that start at or after from and before to. A zero
// time is no limit.
func (r Rollup) between(from, to time.Time) (rows, events chq.Condition) {
	limit := func(op string, t time.Time) (rows, events chq.Condition) {
		if t.IsZero() {
			return chq.Condition{}, chq.Condition{}
		}
		// As a DateTime64, since by a limit in whole seconds an older ClickHouse, 26.6 among them, leaves out a part whose events
		// are all in the second before.
		return chq.RawCond(r.start+op+r.at, t.Format(r.layout)), chq.RawCond("occur_time"+op+"toDateTime64("+r.at+", 3)", t.Format(r.layout))
	}
	fromRows, fromEvents := limit(" >= ", from)
	toRows, toEvents := limit(" < ", to)
	return chq.And(fromRows, toRows), chq.And(fromEvents, toEvents)
}

// Scope says what Find looks at. The zero Scope is everything.
type Scope struct {
	ProjectID, Kind string // one project, and one kind of event
	// From is the first day, and To the day after the last, both as midnight UTC. The days are the rollup's own.
	From, To time.Time
	// Since leaves out what got no event since then, by ClickHouse's clock.
	Since time.Time
}

// Group is a project's events of one kind in a half hour or a day.
type Group struct {
	ProjectID, Kind string
	Start           time.Time // a day's is midnight UTC, whatever ClickHouse's time zone
	// Stored is how many events there are, and Counted how many the rollup counts. They can be equal, when only the counts of
	// some country or page are off.
	Stored, Counted int64
}

// Month is the first day of the group's month, as midnight UTC.
func (g Group) Month() time.Time { return monthOf(g.Start) }

func monthOf(t time.Time) time.Time { return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC) }

// span returns the earliest and the latest start of groups, of which there is at least one.
func span(groups []Group) (first, last time.Time) {
	byStart := func(a, b Group) int { return a.Start.Compare(b.Start) }
	return slices.MinFunc(groups, byStart).Start, slices.MaxFunc(groups, byStart).Start
}

const (
	// net is what a row of a rollup counts.
	net = "toInt64(cnt) + correction"
	// maxMemory is for one query.
	maxMemory = 4 << 30
	// maxQuerySize has room for the names of maxGroups groups, twice.
	maxQuerySize = 4 << 20
	// maxTime is for all of a Find, Losses or Correct, and far off. Without a deadline the driver gives up on a query after five minutes.
	maxTime = 24 * time.Hour
)

// Repairer finds and corrects what is off in the rollups of one database.
type Repairer struct{ ch driver.Conn }

func New(ch driver.Conn) *Repairer { return &Repairer{ch: ch} }

// Now is ClickHouse's clock, by which events say when they arrived.
func (r *Repairer) Now(ctx context.Context) (time.Time, error) {
	var now time.Time
	if err := r.ch.QueryRow(ctx, "SELECT now64(3)").Scan(&now); err != nil {
		return time.Time{}, failed(ctx, "read ClickHouse's clock", err)
	}
	return now, nil
}

// gently is ctx with the deadline and the settings of a repair's queries. Nobody waits for them, so they take a quarter of
// ClickHouse's cores.
func (r *Repairer) gently(ctx context.Context) (context.Context, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(ctx, maxTime)
	cores, err := insights.NewExecutor(r.ch).Cores(ctx)
	if err != nil {
		if insights.OnlyWarned(err) {
			telemetry.RecordError(ctx, err)
		}
		cancel()
		return nil, nil, err
	}
	settings := clickhouse.Settings{
		"max_threads":      max(1, cores/4),
		"max_memory_usage": maxMemory,
		"max_query_size":   maxQuerySize,
		// Copies of an event share their month, so FINAL needn't look for them in others.
		"do_not_merge_across_partitions_select_final": 1,
		// A deleted event counts until it is gone, as State has it, and no later read may skip what this one passed over.
		"apply_mutations_on_fly":    0,
		"use_query_condition_cache": 0,
		// An event that comes twice, and later twice again, needs an equal correction, which a replicated table would drop.
		"deduplicate_insert_select": "disable",
	}
	// A profile's limit must fail a query. It would correct by what it had read until then.
	for _, limit := range []string{"read", "group_by", "set", "sort", "result", "timeout"} {
		settings[limit+"_overflow_mode"] = "throw"
	}
	return clickhouse.Context(ctx, clickhouse.WithSettings(settings)), cancel, nil
}

// Find lists the groups of scope whose counts are off in the rollup, for any value of any dimension, ordered by their start.
// It leaves out those without any event left, such as a deleted project's.
func (r *Repairer) Find(ctx context.Context, in Rollup, scope Scope) ([]Group, error) {
	ctx, cancel, err := r.gently(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	var groups []Group
	if err := r.each(ctx, findQuery(in, scope), func(rows driver.Rows) error {
		var g Group
		if err := rows.Scan(&g.ProjectID, &g.Kind, &g.Start, &g.Stored, &g.Counted); err != nil {
			return err
		}
		g.Start = inUTC(g.Start)
		groups = append(groups, g)
		return nil
	}); err != nil {
		return nil, failed(ctx, "look for what is off in "+in.Table, err)
	}
	return groups, nil
}

// each runs q and hands scan each row of its answer.
func (r *Repairer) each(ctx context.Context, q *chq.Query, scan func(driver.Rows) error) error {
	query, args, err := q.Build()
	if err != nil {
		return err
	}
	rows, err := r.ch.Query(ctx, query, args...)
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

// inUTC is the same day and time of day in UTC. The driver puts a day at midnight in ClickHouse's time zone.
func inUTC(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
}

// failed logs and records err, and returns it with what the repair was doing.
func failed(ctx context.Context, doing string, err error) error {
	err = fmt.Errorf("rollup repair: %s: %w", doing, err)
	slog.ErrorContext(ctx, "rollup repair step failed", slogx.Error(err))
	telemetry.RecordError(ctx, err)
	return err
}

// findQuery compares each group's checksum: the sum of its events' values' hashes, against each of the rollup's values' hash times
// its count. Totals alone miss a copy and a lost event that cancel out, and a correction that was cut off.
func findQuery(in Rollup, scope Scope) *chq.Query {
	hashes := make([]string, 0, 21)
	for name, value := range rollup30m.Dims() {
		hashes = append(hashes, "cityHash64('"+name+"', "+value+", toUInt8(startsWith(distinct_id, 'cookieless-')), toUInt8(bot))")
	}
	rows, events := in.between(scope.From, scope.To)
	of := chq.And(
		chq.When(scope.ProjectID != "", chq.Eq("project_id", scope.ProjectID)),
		chq.When(scope.Kind != "", chq.Eq("kind", scope.Kind)))
	q := chq.NewQuery()
	since := func(start string) chq.Condition {
		return chq.When(!scope.Since.IsZero(), chq.RawCond("(project_id, kind, "+start+") IN (SELECT project_id, kind, start FROM touched)"))
	}
	if !scope.Since.IsZero() {
		q.With("touched", chq.NewQuery().
			Select("project_id", "kind", in.of+" AS start").
			From("events").
			Where(of, events, chq.Gte("insert_time", scope.Since)))
	}
	// The rollup comes first. An insert reaches it after events, so nothing that it counts is missing from events then.
	return q.
		WithUnion("sides", chq.UnionAll(
			chq.NewQuery().
				Select("project_id", "kind", in.start+" AS start", "toInt64(0) AS s", "sumIf("+net+", dim_name = '$__total__') AS c",
					"toUInt64(0) AS s_sum", "sum(toUInt64("+net+") * cityHash64(toString(dim_name), dim_value, cookieless, bot)) AS c_sum").
				From(in.Table).
				Where(of, rows, since(in.start)).
				GroupBy("project_id", "kind", "start"),
			chq.NewQuery().
				Select("project_id", "kind", in.of+" AS start", "toInt64(count()) AS s", "toInt64(0) AS c",
					"sum("+strings.Join(hashes, " + ")+") AS s_sum", "toUInt64(0) AS c_sum").
				From("events FINAL").
				Where(of, events, since(in.of)).
				GroupBy("project_id", "kind", "start"),
		)).
		Select("project_id", "kind", "start", "sum(s) AS stored", "sum(c) AS counted").
		From("sides").
		GroupBy("project_id", "kind", "start").
		Having("sum(s_sum) != sum(c_sum) AND stored > 0").
		OrderBy("start", "project_id", "kind")
}
