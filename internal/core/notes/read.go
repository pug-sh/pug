package notes

import (
	"context"
	"fmt"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
)

// readMaxMemory is the max_memory_usage, in bytes, of each of the pass's
// reads.
const readMaxMemory = 2 << 30

// reader runs the pass's ClickHouse reads, all of them over the 30-minute
// rollup but domainTops's and nextSteps's, which read events. It returns errors
// without logging them; the pass logs each one once.
type reader struct {
	ch  *chdb.Conn
	now time.Time // the pass's time
}

// totals holds every read of visitors across every kind, but for events ingest
// tagged as a bot's, over [from, to).
func totals(from, to time.Time, more ...chq.Condition) []chq.Condition {
	return append([]chq.Condition{
		chq.Eq("dim_name", "$__total__"),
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
