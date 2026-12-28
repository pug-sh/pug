package usage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// ErrNoMeteringConn is returned when a Service built without ClickHouse meters,
// which the server never does.
var ErrNoMeteringConn = errors.New("usage: no clickhouse connection for metering")

// ErrRecordingsUnread comes with the events' cells, when only the recordings could
// not be read.
var ErrRecordingsUnread = errors.New("usage: recordings not read")

// DailyUsage is one metered (project, day) cell.
type DailyUsage struct {
	ProjectID  string
	Day        time.Time
	EventCount int64
	// Session replay recordings counted that day, by where they were made.
	WebRecordings int64
	AppRecordings int64
	// The day's recordings were not read, so storing the cell keeps the stored counts.
	RecordingsUnread bool
}

// MeterWindow counts distinct events per project per day over [from, to), in no
// particular row order. The (project, day) grain lets one pass serve every org's
// period, and it bounds uniqExact's state.
func (s *Service) MeterWindow(ctx context.Context, from, to time.Time) ([]DailyUsage, error) {
	return s.meter(ctx, "", from, to)
}

// MeterProject is MeterWindow for one project.
func (s *Service) MeterProject(ctx context.Context, projectID string, from, to time.Time) ([]DailyUsage, error) {
	return s.meter(ctx, projectID, from, to)
}

// meter counts with uniqExact over raw events, no FINAL; see
// docs/architecture/usage.md section 2. An empty projectID meters every project.
func (s *Service) meter(ctx context.Context, projectID string, from, to time.Time) ([]DailyUsage, error) {
	if s.ch == nil {
		return nil, ErrNoMeteringConn
	}
	attrs := []any{slog.String("project_id", projectID), slog.Time("from", from), slog.Time("to", to)}

	// toDate's 'UTC' is explicit because occur_time is DateTime64(3) with no
	// declared zone, so a bare toDate() would cut days on the server's midnight.
	query, args, err := chq.NewQuery().
		Select("project_id", "toDate(occur_time, 'UTC') AS day", "uniqExact(event_id) AS event_count").
		From("events").
		Where(
			chq.When(projectID != "", chq.Eq("project_id", projectID)),
			chq.Gte("occur_time", from.UTC()),
			chq.Lt("occur_time", to.UTC()),
		).
		GroupBy("project_id", "day").
		Build()
	if err != nil {
		slog.ErrorContext(ctx, "failed to build the meter query", append([]any{slogx.Error(err)}, attrs...)...)
		telemetry.RecordError(ctx, err)
		return nil, err
	}

	// chdb.Conn.Query records the error on the ClickHouse span already, so this
	// logs the window it failed over without re-recording it.
	rows, err := s.ch.Query(ctx, query, args...)
	if err != nil {
		slog.ErrorContext(ctx, "failed to meter events", append([]any{slogx.Error(err)}, attrs...)...) // puglint:exempt (chdb.Conn.Query recorded it on the query span)
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.WarnContext(ctx, "failed to close metering rows", slogx.Error(closeErr))
		}
	}()

	var out []DailyUsage
	for rows.Next() {
		var (
			projectID string
			day       time.Time
			count     uint64
		)
		if err := rows.Scan(&projectID, &day, &count); err != nil {
			slog.ErrorContext(ctx, "failed to scan metered usage", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, err
		}
		// toDate arrives stamped in the ClickHouse server's timezone. Converting that
		// to UTC (which postgres.NewDate does on the way to storage) would shift
		// midnight on a server *east* of UTC back into the previous day (Asia/Kolkata
		// midnight is 18:30Z the day before). Take the calendar day as reported and
		// re-stamp it, so what gets stored is the day ClickHouse named.
		utcDay := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
		out = append(out, DailyUsage{ProjectID: projectID, Day: utcDay, EventCount: int64(count), RecordingsUnread: true})
	}
	// Recorded on the ClickHouse span by tracedRows.Err; log only.
	if err := rows.Err(); err != nil {
		slog.ErrorContext(ctx, "failed while iterating metered usage", slogx.Error(err)) // puglint:exempt (tracedRows.Err recorded it on the ClickHouse span)
		return nil, err
	}
	if len(out) == 0 {
		// An empty read stays empty: recordings alone are no evidence of a window's
		// usage (see mergeRecordings), and the caller's empty-read guard judges it.
		return out, nil
	}

	recs, err := s.meterRecordings(ctx, projectID, from, to)
	if err != nil {
		return out, fmt.Errorf("%w: %w", ErrRecordingsUnread, err)
	}
	merged, unmatched := mergeRecordings(out, recs, FloorDayUTC(to.Add(-recordingsKept)))
	if unmatched > 0 {
		slog.WarnContext(ctx, "metered recordings for projects the events read returned nothing for; not storing them",
			append([]any{slog.Int("cells", unmatched)}, attrs...)...)
	}
	return merged, nil
}

// meterRecordings counts the sessions whose recording counted, per project and
// per day the session started, by platform, over the days of [from, to).
func (s *Service) meterRecordings(ctx context.Context, projectID string, from, to time.Time) ([]DailyUsage, error) {
	counted := chq.NewQuery().
		Select("project_id", "session_day", "any(platform) AS platform").
		From("recording_sessions").
		Where(
			chq.When(projectID != "", chq.Eq("project_id", projectID)),
			chq.RawCond("session_day >= toDate(?)", FloorDayUTC(from)),
			chq.RawCond("session_day < toDate(?)", CeilDayUTC(to)),
		).
		GroupBy("project_id", "session_day", "session_id").
		Having("max(counted) = 1")
	query, args, err := chq.NewQuery().
		With("counted_sessions", counted).
		Select("project_id", "session_day", "toInt64(countIf(platform = 'web'))", "toInt64(countIf(platform = 'app'))").
		From("counted_sessions").
		GroupBy("project_id", "session_day").
		Build()
	if err != nil {
		slog.ErrorContext(ctx, "failed to build the recordings meter query", slogx.Error(err), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return nil, err
	}
	rows, err := s.ch.Query(ctx, query, args...)
	if err != nil {
		slog.ErrorContext(ctx, "failed to meter recordings", slogx.Error(err), slog.String("project_id", projectID)) // puglint:exempt (chdb.Conn.Query recorded it on the query span)
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.WarnContext(ctx, "failed to close recording metering rows", slogx.Error(closeErr))
		}
	}()
	var out []DailyUsage
	for rows.Next() {
		var (
			u   DailyUsage
			day time.Time
		)
		if err := rows.Scan(&u.ProjectID, &day, &u.WebRecordings, &u.AppRecordings); err != nil {
			slog.ErrorContext(ctx, "failed to scan metered recordings", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, err
		}
		// The calendar day as ClickHouse named it; see the events read above.
		u.Day = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		slog.ErrorContext(ctx, "failed while iterating metered recordings", slogx.Error(err)) // puglint:exempt (tracedRows.Err recorded it on the ClickHouse span)
		return nil, err
	}
	return out, nil
}

// recordingsKept is entitlement.DefaultRecordingsDays, whose package imports this one.
const recordingsKept = 30 * 24 * time.Hour

// mergeRecordings adds recording counts to the events' cells, with a cell of its
// own for a day that has recordings and no events. A project the events read
// returned nothing for gets none, and they are counted in unmatched: every recorded
// session sends events, so its recordings alone mean the events read missed the
// project, and storing them would overwrite its stored event counts with zeros.
// Before keptFrom, retention has deleted the recordings, so a day with none is unread.
func mergeRecordings(events, recs []DailyUsage, keptFrom time.Time) (merged []DailyUsage, unmatched int) {
	type key struct {
		project string
		day     int64
	}
	at := make(map[key]int, len(events))
	projects := make(map[string]bool)
	for i, u := range events {
		at[key{u.ProjectID, u.Day.Unix()}] = i
		projects[u.ProjectID] = true
		events[i].RecordingsUnread = u.Day.Before(keptFrom)
	}
	merged = events
	for _, r := range recs {
		if !projects[r.ProjectID] {
			unmatched++
			continue
		}
		if i, ok := at[key{r.ProjectID, r.Day.Unix()}]; ok {
			merged[i].WebRecordings, merged[i].AppRecordings = r.WebRecordings, r.AppRecordings
			merged[i].RecordingsUnread = false
			continue
		}
		merged = append(merged, r)
	}
	return merged, unmatched
}

// Bounds the pgx batch, not the buffer: MeterWindow has already materialized
// every cell by the time this runs.
const usageBatchChunk = 1000

// RecordDailyUsage upserts metered cells in pipelined batches. A cell whose
// project is not live writes nothing; see UpsertUsageDaily.
func (s *Service) RecordDailyUsage(ctx context.Context, usage []DailyUsage) error {
	var firstErr error
	failedChunkStart := -1
	for start := 0; start < len(usage) && firstErr == nil; start += usageBatchChunk {
		chunk := usage[start:min(start+usageBatchChunk, len(usage))]

		params := make([]dbwrite.UpsertUsageDailyParams, 0, len(chunk))
		for _, u := range chunk {
			params = append(params, dbwrite.UpsertUsageDailyParams{
				Day:               postgres.NewDate(u.Day),
				EventCount:        u.EventCount,
				ProjectID:         u.ProjectID,
				WebRecordingCount: pgtype.Int8{Int64: u.WebRecordings, Valid: !u.RecordingsUnread},
				AppRecordingCount: pgtype.Int8{Int64: u.AppRecordings, Valid: !u.RecordingsUnread},
			})
		}

		// pgx latches the first error and hands it back from every later Exec without
		// touching the wire, so counting callback invocations would count results
		// still pending, not cells that failed. Record where the batch died instead.
		// Postgres runs a chunk under one implicit transaction (pgx sends a single
		// trailing Sync), so the whole chunk rolled back either way.
		br := s.write.UpsertUsageDaily(ctx, params)
		br.Exec(func(i int, err error) {
			if err == nil || firstErr != nil {
				return
			}
			firstErr = err
			failedChunkStart = start
			slog.ErrorContext(ctx, "failed to upsert daily usage", slogx.Error(err),
				slog.String("project_id", chunk[i].ProjectID),
				slog.Time("day", chunk[i].Day)) // puglint:exempt (otelpgx records it on the batch span)
		})
		// Exec's generated body closes the batch but throws Close's error away, and
		// the trailing Sync/ReadyForQuery is read there rather than by any Exec. A
		// chunk that dies after its last statement result (connection loss, a
		// failure surfacing at the implicit transaction's commit) therefore reaches
		// no callback. Closing again returns the error pgx latched (a second Close on
		// a clean batch is a nil-returning no-op), so the pass cannot go on to stamp
		// usage_computed_at over counts it never wrote.
		if closeErr := br.Close(); closeErr != nil && firstErr == nil {
			firstErr = closeErr
			failedChunkStart = start
			slog.ErrorContext(ctx, "daily usage batch failed at close", slogx.Error(closeErr),
				slog.Int("chunk_start", start), slog.Int("chunk_size", len(chunk))) // puglint:exempt (otelpgx records it on the batch span)
		}
	}
	if firstErr != nil {
		// Everything from the failing chunk onward is unwritten: that chunk rolled
		// back and the loop never issued the ones after it.
		err := fmt.Errorf("usage upsert failed in the chunk starting at cell %d; %d of %d cells unwritten: %w",
			failedChunkStart, len(usage)-failedChunkStart, len(usage), firstErr)
		telemetry.RecordError(ctx, err)
		return err
	}
	return nil
}

// FreezeDailyUsageInTx stores the purge job's last count of a project being
// deleted, which RecordDailyUsage would skip.
func FreezeDailyUsageInTx(ctx context.Context, w *dbwrite.Queries, orgID, projectID string, usage []DailyUsage) error {
	if len(usage) == 0 {
		return nil
	}
	days := make([]pgtype.Date, 0, len(usage))
	counts := make([]int64, 0, len(usage))
	web := make([]int64, 0, len(usage))
	app := make([]int64, 0, len(usage))
	for _, u := range usage {
		days = append(days, postgres.NewDate(u.Day))
		counts = append(counts, u.EventCount)
		web = append(web, u.WebRecordings)
		app = append(app, u.AppRecordings)
	}
	if err := w.FreezeUsageDaily(ctx, dbwrite.FreezeUsageDailyParams{
		Days:               days,
		EventCounts:        counts,
		OrgID:              orgID,
		ProjectID:          projectID,
		WebRecordingCounts: web,
		AppRecordingCounts: app,
	}); err != nil {
		slog.ErrorContext(ctx, "failed to freeze daily usage", slogx.Error(err), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return err
	}
	return nil
}

// CountStoredDays reports how many live projects' day cells are stored over
// [from, to), across every org. The meter uses it to tell a genuinely idle window
// apart from a ClickHouse read that came back empty when it should not have.
func (s *Service) CountStoredDays(ctx context.Context, from, to time.Time) (int64, error) {
	n, err := s.read.CountUsageDailyInRange(ctx, dbread.CountUsageDailyInRangeParams{
		FromDay: postgres.NewDate(FloorDayUTC(from)),
		ToDay:   postgres.NewDate(CeilDayUTC(to)),
	})
	if err != nil {
		slog.ErrorContext(ctx, "failed to count stored usage days", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return 0, err
	}
	return n, nil
}

// CountKnownProjects reports how many of the given project ids exist in Postgres.
// The meter uses it to tell a routine deleted project apart from a Postgres that
// does not know the projects ClickHouse is reporting at all. The second would
// otherwise reconcile every stored cell away and stamp every org with a zero,
// because an unknown project's upsert writes nothing and reports success.
func (s *Service) CountKnownProjects(ctx context.Context, projectIDs []string) (int64, error) {
	if len(projectIDs) == 0 {
		return 0, nil
	}
	n, err := s.read.CountKnownProjectIDs(ctx, projectIDs)
	if err != nil {
		slog.ErrorContext(ctx, "failed to count known projects", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return 0, err
	}
	return n, nil
}

// ProjectIDs returns the distinct project ids in a metered slice, in first-seen
// order.
func ProjectIDs(usage []DailyUsage) []string {
	seen := make(map[string]struct{}, len(usage))
	out := make([]string, 0, len(usage))
	for _, u := range usage {
		if _, ok := seen[u.ProjectID]; ok {
			continue
		}
		seen[u.ProjectID] = struct{}{}
		out = append(out, u.ProjectID)
	}
	return out
}

// DeleteUnmeteredDays drops live projects' cells in [from, to) that the pass did
// not return. Their events are gone (GDPR erasure, a dropped partition), and an
// upsert-only pass would leave the stale count standing forever.
//
// An empty usage deletes nothing rather than everything: with no cells to keep,
// every live project's row in the window is "unmetered" and the statement would
// wipe it. An empty read is a bad read, never a reconcile.
func (s *Service) DeleteUnmeteredDays(ctx context.Context, usage []DailyUsage, from, to time.Time) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// Fails closed here, not just at the caller: this is the most destructive
	// statement in the feature and it is exported.
	if len(usage) == 0 {
		return 0, nil
	}

	projectIDs := make([]string, 0, len(usage))
	days := make([]pgtype.Date, 0, len(usage))
	for _, u := range usage {
		projectIDs = append(projectIDs, u.ProjectID)
		days = append(days, postgres.NewDate(u.Day))
	}

	n, err := s.write.DeleteUnmeteredUsageDaily(ctx, dbwrite.DeleteUnmeteredUsageDailyParams{
		FromDay:    postgres.NewDate(FloorDayUTC(from)),
		ToDay:      postgres.NewDate(CeilDayUTC(to)),
		ProjectIds: projectIDs,
		Days:       days,
	})
	if err != nil {
		slog.ErrorContext(ctx, "failed to drop unmetered usage days", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return 0, err
	}
	return n, nil
}

// RefreshPeriodUsage re-sums and stores an org's period. A day cannot split, so
// it falls in the period containing its own UTC midnight.
//
// That is why both bounds use CeilDayUTC where every other call site pairs
// Floor/Ceil, and it is exact only while periods start at midnight, which is
// why PeriodFor takes a day-of-month rather than an instant. An anchor carrying
// a time of day would make Ceil silently drop the first partial day from this
// sum while ListDailyUsage's Floor keeps it in the series, and the two would
// disagree with nothing to notice.
func (s *Service) RefreshPeriodUsage(ctx context.Context, orgID string, start, end time.Time) (int64, error) {
	total, err := s.write.RefreshUsagePeriod(ctx, dbwrite.RefreshUsagePeriodParams{
		FromDay:     postgres.NewDate(CeilDayUTC(start)),
		OrgID:       orgID,
		PeriodEnd:   postgres.NewTimestamptz(end),
		PeriodStart: postgres.NewTimestamptz(start),
		ToDay:       postgres.NewDate(CeilDayUTC(end)),
	})
	if err != nil {
		slog.ErrorContext(ctx, "failed to refresh period usage", slogx.Error(err), slog.String("org_id", orgID))
		telemetry.RecordError(ctx, err)
		return 0, err
	}
	return total, nil
}

// PruneUsage drops day rows older than the retention window.
func (s *Service) PruneUsage(ctx context.Context, olderThan time.Time) (int64, error) {
	n, err := s.write.PruneUsageDaily(ctx, postgres.NewDate(CeilDayUTC(olderThan)))
	if err != nil {
		slog.ErrorContext(ctx, "failed to prune usage", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return 0, err
	}
	return n, nil
}

// OrgPeriod is one org's current usage window.
type OrgPeriod struct {
	OrgID      string
	Start, End time.Time
}

// OrgPeriods is the meter's work list: every org, each on its own quota window.
// Driven from orgs, so an org that has never sent an event still gets a row and
// reads as a metered zero.
//
// The windows are per-org because quotas run on a billing anniversary, so unlike
// a calendar month they do not all start on the same day, and an org whose anchor
// day is still ahead in the month is inside a period that began in the previous
// one, which is why a full pass widens its rescan to the earliest of them.
func (s *Service) OrgPeriods(ctx context.Context, now time.Time) ([]OrgPeriod, error) {
	orgs, err := s.read.ListOrgUsageWindows(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed to list orgs for metering", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, err
	}

	out := make([]OrgPeriod, 0, len(orgs))
	for _, o := range orgs {
		start, end := PeriodFor(now, AnchorDay(o.CreateTime.Time, postgres.Int2ToInt(o.AnchorDay)))
		out = append(out, OrgPeriod{OrgID: o.ID, Start: start, End: end})
	}
	return out, nil
}

// DefaultRescanDays is the meter's trailing window when PUG_USAGE_RESCAN_DAYS is unset.
const DefaultRescanDays = 2

// FullRecomputeFrom is the lower bound of the meter's daily full pass.
// docs/architecture/usage.md explains both floors.
func FullRecomputeFrom(now time.Time, rescanDays int, periods []OrgPeriod) time.Time {
	from := FloorDayUTC(now.AddDate(0, 0, -rescanDays))
	if monthStart := FloorMonthUTC(now); monthStart.Before(from) {
		from = monthStart
	}
	if earliest := EarliestPeriodStart(periods); !earliest.IsZero() && earliest.Before(from) {
		from = earliest
	}
	return from
}

// EarliestPeriodStart is the oldest window start in a work list, and the lower
// bound a full recompute has to reach: with per-org anchors an org's current
// period can have begun before the current calendar month, and a rescan that
// stopped at the month boundary would re-sum that org over a window it had not
// fully read. Zero for an empty list, which the caller reads as "no widening".
func EarliestPeriodStart(periods []OrgPeriod) time.Time {
	var earliest time.Time
	for _, p := range periods {
		if earliest.IsZero() || p.Start.Before(earliest) {
			earliest = p.Start
		}
	}
	return earliest
}
