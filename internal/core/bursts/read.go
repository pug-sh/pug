package bursts

import (
	"context"
	"fmt"
	"time"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/geo"
)

// halfHour is the bucket baselines count visitors in.
const halfHour = 30 * time.Minute

// cookielessIDPrefix is cookieless.IDPrefix, copied to keep Redis out of the
// burst pass; a test pins the two.
const cookielessIDPrefix = "cookieless-"

// timeZoneExpr is the time zone a visitor reported, or "" for none.
var timeZoneExpr = chq.PropertyExpr(geo.PropTimezone)

// setupMatch is true for a row from the setup whose seven fields are its args,
// in Setup's field order.
var setupMatch = "hostname = ? AND browser = ? AND browser_version = ? AND os = ? AND os_version = ? AND screen_size = ? AND " +
	timeZoneExpr + " = ?"

func setupArgs(s Setup) []any {
	return []any{s.Hostname, s.Browser, s.BrowserVersion, s.OS, s.OSVersion, s.ScreenSize, s.TimeZone}
}

// setupHash is ClickHouse's cityHash64 of a row's seven setup fields, in
// Setup's field order. cityHash64 hashes each field on its own, so two setups
// differ in hash unless 64 bits collide.
var setupHash = "cityHash64(hostname, browser, browser_version, os, os_version, screen_size, " + timeZoneExpr + ")"

// webViews holds every read to web page views that ingest didn't tag as a
// bot's, over [from, to).
func webViews(from, to time.Time, more ...chq.Condition) []chq.Condition {
	return append([]chq.Condition{
		chq.Eq("kind", "page_view"),
		chq.Eq("platform", "web"),
		chq.BotFilter(false, ""),
		chq.Gte("occur_time", from.UTC()),
		chq.Lt("occur_time", to.UTC()),
	}, more...)
}

// reader runs the burst pass's ClickHouse reads. It returns errors without
// logging them; the pass logs each one once.
type reader struct {
	ch            *chdb.Conn
	scanMaxMemory uint64 // max_memory_usage of the baselines scan, never 0
}

// candidate is a setup that brought at least MinVisitors visitors, new or
// not, to a project.
type candidate struct {
	projectID string
	setup     Setup
	hash      uint64 // setupHash of its fields, which the baseline scan finds its rows by
	visitors  int64
}

// candidates returns every project's setups with at least MinVisitors
// visitors over [from, to).
func (r reader) candidates(ctx context.Context, from, to time.Time) ([]candidate, error) {
	query, args, err := chq.NewQuery().
		Select("project_id", "hostname", "browser", "browser_version", "os", "os_version", "screen_size",
			timeZoneExpr+" AS time_zone", setupHash+" AS setup_hash", "uniqExact(distinct_id) AS visitors").
		// puglint:exempt (one scan over every project; each row keeps its project_id)
		From("events").
		Where(webViews(from, to)...).
		GroupBy("project_id", "hostname", "browser", "browser_version", "os", "os_version", "screen_size", "time_zone").
		HavingExpr("visitors >= ?", MinVisitors).
		OrderBy("project_id", "visitors DESC", "hostname", "browser", "browser_version", "os", "os_version", "screen_size", "time_zone").
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the burst candidates query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read burst candidates: %w", err)
	}
	defer rows.Close()
	var out []candidate
	for rows.Next() {
		var (
			c        candidate
			visitors uint64
		)
		s := &c.setup
		if err := rows.Scan(&c.projectID, &s.Hostname, &s.Browser, &s.BrowserVersion, &s.OS, &s.OSVersion, &s.ScreenSize, &s.TimeZone, &c.hash, &visitors); err != nil {
			return nil, fmt.Errorf("scan a burst candidate: %w", err)
		}
		c.visitors = int64(visitors)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read burst candidates: %w", err)
	}
	return out, nil
}

// projectVisitors returns each project's visitors over [from, to).
func (r reader) projectVisitors(ctx context.Context, projectIDs []string, from, to time.Time) (map[string]int64, error) {
	out := make(map[string]int64, len(projectIDs))
	if len(projectIDs) == 0 {
		return out, nil
	}
	query, args, err := chq.NewQuery().
		Select("project_id", "uniqExact(distinct_id)").
		From("events").
		Where(webViews(from, to, chq.In("project_id", projectIDs))...).
		GroupBy("project_id").
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the project visitors query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read project visitors: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			projectID string
			visitors  uint64
		)
		if err := rows.Scan(&projectID, &visitors); err != nil {
			return nil, fmt.Errorf("scan project visitors: %w", err)
		}
		out[projectID] = int64(visitors)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read project visitors: %w", err)
	}
	return out, nil
}

// newVisitors sums up a setup's new visitors over a window.
type newVisitors struct {
	count, pageViews, referred int64
	first, last                time.Time // the earliest and the latest new visitor's first event
	since                      time.Time // the window's start: a visitor seen before it is not new
}

// newVisitors reads the visitors setup s brought to a project over [from, to)
// who were not seen before from. A cookieless id counts as new, since the
// activity states leave those out, and so does an id with no activity state.
func (r reader) newVisitors(ctx context.Context, projectID string, s Setup, from, to time.Time) (newVisitors, error) {
	views := chq.NewQuery().
		Select("distinct_id", "count() AS views", "max(referrer_domain != '') AS referred", "min(occur_time) AS first_event").
		From("events").
		Where(webViews(from, to, chq.Eq("project_id", projectID), chq.RawCond(setupMatch, setupArgs(s)...))...).
		GroupBy("distinct_id")
	// Bound at the window's own millisecond, as webViews bounds the views: a
	// bare time binds as its whole second, which would count a visitor first
	// seen earlier in that second as new.
	seen := chq.Lt("minMerge(first_seen_state)", from)
	seenBefore := chq.NewQuery().
		Select("distinct_id").
		From("distinct_id_activity_states").
		Where(chq.Eq("project_id", projectID), chq.RawCond("distinct_id IN (SELECT distinct_id FROM views)")).
		GroupBy("distinct_id").
		HavingExpr(seen.SQL(), seen.Args()...)
	query, args, err := chq.NewQuery().
		With("views", views).
		With("seen_before", seenBefore).
		Select("count()", "sum(views)", "sum(referred)", "min(first_event)", "max(first_event)").
		From("views").
		Where(chq.RawCond("(startsWith(distinct_id, '" + cookielessIDPrefix + "') OR distinct_id NOT IN (SELECT distinct_id FROM seen_before))")).
		Build()
	if err != nil {
		return newVisitors{}, fmt.Errorf("build the new visitors query: %w", err)
	}
	var (
		count, pageViews, referred uint64
		nv                         newVisitors
	)
	if err := r.ch.QueryRow(ctx, query, args...).Scan(&count, &pageViews, &referred, &nv.first, &nv.last); err != nil {
		return newVisitors{}, fmt.Errorf("read new visitors: %w", err)
	}
	if count == 0 {
		return newVisitors{}, nil
	}
	nv.count, nv.pageViews, nv.referred = int64(count), int64(pageViews), int64(referred)
	nv.since = from
	return nv, nil
}

// baselines is what a setup's burst is judged against.
type baselines struct {
	setupPeak     map[string]int64 // by Setup.Key()
	projectMedian int64
}

// baselines reads the half hours of [from, to), which are whole half hours, in
// one scan, for setups whose hashes differ. A setup's peak is its most visitors
// in any half hour that overlaps none of its spans in skip, the bursts already
// noted for it. The project's median is the upper median of its visitors per
// half hour, counting a half hour with none as 0, and a visitor seen from
// several setups in a half hour once. The scan runs under r.scanMaxMemory, so a
// project too big for it fails alone instead of taking the server's memory.
func (r reader) baselines(ctx context.Context, projectID string, setups []candidate, skip map[string][]coreannotations.Span, from, to time.Time) (baselines, error) {
	index := "0"
	var indexArgs []any
	if len(setups) > 0 {
		// One hash lookup a row, however many setups the scan names: transform
		// builds its table once from the constant arrays, where testing each
		// setup in turn grew the scan by a setup's comparisons on every row.
		hashes := make([]uint64, len(setups))
		indices := make([]uint32, len(setups))
		for i, c := range setups {
			hashes[i], indices[i] = c.hash, uint32(i+1)
		}
		index = "transform(" + setupHash + ", ?, ?, 0)"
		indexArgs = []any{hashes, indices}
	}
	query, args, err := chq.NewQuery().
		SelectExpr("toUInt32("+index+") AS setup_index", indexArgs...).
		Select("toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC') AS bucket", "uniqExact(distinct_id) AS visitors",
			"grouping(setup_index) AS whole_project").
		From("events").
		Where(webViews(from, to, chq.Eq("project_id", projectID))...).
		// The (bucket) set counts the project's visitors in each half hour, where
		// summing the (setup_index, bucket) rows would count one seen from two
		// setups twice. grouping(setup_index) is 1 on its rows.
		GroupBy("GROUPING SETS ((setup_index, bucket), (bucket))").
		WithStandardGrouping().
		WithMaxMemoryUsage(r.scanMaxMemory).
		Build()
	if err != nil {
		return baselines{}, fmt.Errorf("build the baselines query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return baselines{}, fmt.Errorf("read baselines: %w", err)
	}
	defer rows.Close()

	keys := make([]string, len(setups))
	for i, c := range setups {
		keys[i] = c.setup.Key()
	}
	b := baselines{setupPeak: make(map[string]int64, len(setups))}
	perHalfHour := make(map[int64]int64)
	for rows.Next() {
		var (
			setupIndex             uint32
			bucket                 time.Time
			visitors, wholeProject uint64
		)
		if err := rows.Scan(&setupIndex, &bucket, &visitors, &wholeProject); err != nil {
			return baselines{}, fmt.Errorf("scan a baseline: %w", err)
		}
		if wholeProject == 1 {
			perHalfHour[bucket.Unix()] = int64(visitors)
			continue
		}
		if setupIndex == 0 || int(setupIndex) > len(setups) {
			continue
		}
		key := keys[setupIndex-1]
		if !overlapsAny(bucket, skip[key]) {
			b.setupPeak[key] = max(b.setupPeak[key], int64(visitors))
		}
	}
	if err := rows.Err(); err != nil {
		return baselines{}, fmt.Errorf("read baselines: %w", err)
	}
	var counts []int64
	for h := from; h.Before(to); h = h.Add(halfHour) {
		counts = append(counts, perHalfHour[h.Unix()])
	}
	b.projectMedian = upperMedian(counts)
	return b, nil
}

// overlapsAny reports whether the half hour starting at start overlaps any of
// spans, whose ends are inclusive.
func overlapsAny(start time.Time, spans []coreannotations.Span) bool {
	for _, sp := range spans {
		if !start.After(sp.End) && start.Add(halfHour).After(sp.Start) {
			return true
		}
	}
	return false
}
