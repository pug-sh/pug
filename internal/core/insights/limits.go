package insights

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/slogx"
)

// The most one query may take of the ClickHouse all projects share. A question past it fails, and
// the others go on.
const (
	// queryTimeout is how long it may run. The app gives up on a request after 60 seconds, and has
	// to hear why its query stopped before then.
	queryTimeout = 45 * time.Second
	// defaultMaxMemory is its max_memory_usage, unless PUG_INSIGHTS_MAX_MEMORY_USAGE sets another.
	defaultMaxMemory uint64 = 4 << 30
	// maxTemporaryFiles is how much it may write to disk while it groups. ClickHouse doesn't count
	// a sort's files.
	maxTemporaryFiles uint64 = 5 << 30
)

// ClickHouse's codes for a query that hit a limit.
const (
	tooManyRows           = 158 // max_rows_to_read
	memoryLimitExceeded   = 241 // max_memory_usage, or the server's own limit
	tooManyTemporaryFiles = 396 // max_temporary_data_on_disk_size_for_query
)

// LimitError means a query hit one of its limits, or got no turn, and has no answer. The server is
// fine, so Message tells whoever asked what to do.
type LimitError struct{ Message string }

func (e *LimitError) Error() string { return e.Message }

var (
	errTooSlow       = &LimitError{fmt.Sprintf("This query ran past %.0f seconds. Pick a shorter time range or fewer breakdowns.", queryTimeout.Seconds())}
	errTooMuchMemory = &LimitError{"This query needs too much memory. Pick a shorter time range or fewer breakdowns."}
)

// errTimeUp ends a query's context at its time limit. A caller's deadline, or another query of the
// request that failed, ends it with another cause.
var errTimeUp = errors.New("insights: the query's time is up")

// limitedConn runs queries on ClickHouse, each within its limits. It is all an Executor has of the
// connection, so no query goes out without them.
type limitedConn struct {
	conn interface {
		Query(ctx context.Context, sql string, args ...any) (driver.Rows, error)
	}
	timeout  time.Duration // 0 leaves it to the caller
	settings clickhouse.Settings
	share    *share // nil lets any number run at once
}

// memorySettings holds a query to maxMemory. Past three quarters of it, grouping and sorting go on
// in temporary files, and most queries that big still finish. A statement's own settings win, such
// as a funnel's, which spills from 1 GiB.
func memorySettings(maxMemory uint64) clickhouse.Settings {
	spill := maxMemory / 4 * 3
	return clickhouse.Settings{
		"max_memory_usage":                          maxMemory,
		"max_bytes_before_external_group_by":        spill,
		"max_bytes_before_external_sort":            spill,
		"max_bytes_ratio_before_external_sort":      0, // see chq.Query.WithSpillThreshold
		"max_temporary_data_on_disk_size_for_query": maxTemporaryFiles,
	}
}

// with returns a limitedConn like c that also sends settings.
func (c limitedConn) with(settings clickhouse.Settings) limitedConn {
	c.settings = maps.Clone(c.settings)
	maps.Copy(c.settings, settings)
	return c
}

// eachRow runs sql and hands scan each row of its answer; what names the query in the logs. One
// that hit a limit or got no turn returns a *LimitError, or ErrTooManyRows past its
// max_rows_to_read: the server is fine. The rows scan had by then are no answer.
func (c limitedConn) eachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) (err error) {
	queryCtx := ctx
	fail := func(step string, err error) error {
		if limit := limitHit(queryCtx, err); limit != nil {
			slog.WarnContext(ctx, "clickhouse: "+what+" hit a limit", slogx.Error(err),
				slog.String("project_id", projectID), slog.String("sql", truncateSQL(sql)), slog.Int("arg_count", len(args)))
			return limit
		}
		recordQueryError(ctx, "clickhouse: "+what+step+" failed", projectID, sql, len(args), err)
		return err
	}
	// It holds its turn until its rows are closed, as it does its connection.
	end, err := c.share.turn(ctx, projectID)
	if err != nil {
		return fail("", err)
	}
	defer end()
	// The settings go with the query. On the connection, the driver would replace a time limit by
	// the caller's deadline.
	queryCtx = clickhouse.Context(ctx, clickhouse.WithSettings(c.settings))
	if c.timeout > 0 {
		var cancel context.CancelFunc
		queryCtx, cancel = context.WithTimeoutCause(queryCtx, c.timeout, errTimeUp)
		defer cancel()
	}
	rows, err := c.conn.Query(queryCtx, sql, args...)
	if err != nil {
		return fail("", err)
	}
	defer func() {
		// Closing the rows of a failed query returns its error again.
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			recordQueryError(ctx, "error closing clickhouse rows", projectID, sql, len(args), closeErr)
		}
	}()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return fail(" scan", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fail(" iteration", err)
	}
	return nil
}

// limitHit returns what to answer for a query that stopped with err at one of its limits, and nil
// when something else stopped it. ctx is the query's own.
func limitHit(ctx context.Context, err error) error {
	if limit, ok := errors.AsType[*LimitError](err); ok {
		return limit // it got no turn
	}
	if ex, ok := errors.AsType[*clickhouse.Exception](err); ok {
		switch {
		case ex.Code == tooManyRows:
			return ErrTooManyRows
		// The server's own limit has the same code, and reads "(total) memory limit exceeded".
		case ex.Code == memoryLimitExceeded && strings.Contains(ex.Message, "Query memory limit exceeded"),
			ex.Code == tooManyTemporaryFiles:
			return errTooMuchMemory
		}
	}
	// The driver's socket has ctx's deadline too, and can time out a moment before ctx does.
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 0 {
		<-ctx.Done()
	}
	if errors.Is(context.Cause(ctx), errTimeUp) {
		return errTooSlow
	}
	return nil
}
