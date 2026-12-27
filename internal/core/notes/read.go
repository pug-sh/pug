package notes

import (
	"context"
	"fmt"
	"time"

	"github.com/pug-sh/pug/internal/autoprop"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/core/releases"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
)

// readMaxMemory is the max_memory_usage, in bytes, of each of the pass's
// reads.
const readMaxMemory = 2 << 30

// readSpillThreshold is how many bytes of groups a read of pages holds before it
// moves them to disk. Merging them back takes memory too, so it is half of
// readMaxMemory.
const readSpillThreshold = readMaxMemory / 2

// reader runs the pass's ClickHouse reads, all of them over the 30-minute
// rollup but domainTops's, sourceChart's and nextSteps's and those of content,
// which read events. It returns errors without logging them; the pass logs each
// one once.
type reader struct {
	ch   *chdb.Conn
	now  time.Time // the pass's time
	past bool      // whether the pass is a look at a past day, for which nothing after now has happened
}

// reader returns the reader of the running pass, whose time is now.
func (s *Service) reader(now time.Time) reader {
	return reader{ch: s.ch, now: now, past: s.past}
}

// views are the visitors of some page views, each counted once, and the starts
// of the first and last half hours with any.
type views struct {
	visitors    int64
	first, last time.Time
}

// happened reports whether v holds views that came when they say. One visitor's,
// all dated before the project was created, didn't: a wrong clock dated them.
// More visitors' may be an import's.
func (v views) happened(created time.Time) bool {
	return v.visitors > 1 || (v.visitors == 1 && v.last.Add(halfHour).After(created))
}

// everyEvent picks the rollup's rows that hold each event once.
var everyEvent = chq.Eq("dim_name", "$__total__")

// appEvents picks those that hold each event of an app once.
var appEvents = chq.And(chq.Eq("dim_name", autoprop.PropPlatform), chq.In("dim_value", releases.AppPlatforms))

// totals holds every read of visitors across every kind, but for events ingest
// tagged as a bot's, over [from, to).
func totals(from, to time.Time, more ...chq.Condition) []chq.Condition {
	return counted(everyEvent, from, to, more...)
}

// counted is totals over the rollup's rows that events picks.
func counted(events chq.Condition, from, to time.Time, more ...chq.Condition) []chq.Condition {
	return append([]chq.Condition{
		events,
		chq.BotFilter(false, ""),
		chq.Gte("bucket", from.UTC()),
		chq.Lt("bucket", to.UTC()),
	}, more...)
}

// firstEvents returns, for each of projectIDs with any, the start of its first
// half hour over [from, to) with an event that ingest didn't tag as a bot's, and
// that meets each of more, such as being a page view.
func (r reader) firstEvents(ctx context.Context, projectIDs []string, from, to time.Time, more ...chq.Condition) (map[string]time.Time, error) {
	query, args, err := chq.NewQuery().
		Select("project_id", "min(bucket)").
		From(rollup30m.Table).
		Where(totals(from, to, append([]chq.Condition{chq.In("project_id", projectIDs)}, more...)...)...).
		GroupBy("project_id").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the first events query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read first events: %w", err)
	}
	defer rows.Close()
	out := make(map[string]time.Time, len(projectIDs))
	for rows.Next() {
		var (
			projectID string
			first     time.Time
		)
		if err := rows.Scan(&projectID, &first); err != nil {
			return nil, fmt.Errorf("scan a project's first events: %w", err)
		}
		out[projectID] = first
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read first events: %w", err)
	}
	return out, nil
}
