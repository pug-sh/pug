package insights

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// The most one query may take of the ClickHouse all projects share. A question past it fails, and
// the others go on.
const (
	// queryTimeout is how long it may run. The app gives up on a request after 60 seconds, so most
	// have time left to say why a query stopped. StopInTime sees to the others.
	queryTimeout = 45 * time.Second
	// defaultMaxMemory is its max_memory_usage, unless PUG_INSIGHTS_MAX_MEMORY_USAGE sets another.
	defaultMaxMemory uint64 = 4 << 30
	// maxTemporaryFiles is how much it may write to disk while it groups. ClickHouse doesn't count
	// a sort's files.
	maxTemporaryFiles uint64 = 5 << 30
)

// ClickHouse's codes for a query that hit a limit.
const (
	tooLargeArray         = 128 // a list of over 16,777,215 values, which it can't write to a temporary file
	tooManyRows           = 158 // max_rows_to_read
	memoryLimitExceeded   = 241 // max_memory_usage, or the server's own limit
	tooManyTemporaryFiles = 396 // max_temporary_data_on_disk_size_for_query
)

// LimitError means a query has no answer because it hit one of its limits, got no turn, or wasn't
// done in time. Message tells whoever asked what to do, and Reason is its code.
type LimitError struct {
	Reason  commonerrorsv1.ErrorReason
	Message string
}

func (e *LimitError) Error() string { return e.Message }

var (
	errTooSlow = &LimitError{commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW,
		fmt.Sprintf("This query ran past %.0f seconds. Pick a shorter time range or fewer breakdowns.", queryTimeout.Seconds())}
	errTooMuchMemory = &LimitError{commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_MUCH_MEMORY,
		"This query needs too much memory. Pick a shorter time range or fewer breakdowns."}
	errPickerMemory = &LimitError{commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_MUCH_MEMORY,
		"This query needs too much memory."}
	errOutOfTime = &LimitError{commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_OUT_OF_TIME,
		"This query didn't finish in time. Try again in a moment."}
	// errStalled is the errOutOfTime of a query that ClickHouse didn't answer. That was recorded as an error.
	errStalled = fmt.Errorf("%w", errOutOfTime)
)

// OnlyWarned reports whether a query that failed with err was only logged as a warning, as one past a limit is, and not
// recorded as an error. A job that fails because of it has to record it.
func OnlyWarned(err error) bool {
	_, limited := errors.AsType[*LimitError](err)
	return (limited || errors.Is(err, ErrTooManyRows)) && !errors.Is(err, errStalled)
}

// These end a query's context when its own time is up, or its request's. When the caller leaves or
// another query of the request fails, the context ends with another cause.
var (
	errTimeUp        = errors.New("insights: the query's time is up")
	errRequestTimeUp = errors.New("insights: the request's time is up")
)

type stopKey struct{}

// StopInTime has a request's queries end up to 3 seconds before its deadline. Whoever asked then
// still hears why, and gets what else is ready. It is one time for all of them, or a board would go
// on to the tiles still in line and miss its deadline. Calling it again changes nothing.
func StopInTime(ctx context.Context) context.Context {
	deadline, ok := ctx.Deadline()
	if _, set := stopTime(ctx); set || !ok {
		return ctx
	}
	return context.WithValue(ctx, stopKey{}, deadline.Add(-min(3*time.Second, time.Until(deadline)/10)))
}

// stopTime is when the request's queries have to end, if StopInTime set it.
func stopTime(ctx context.Context) (time.Time, bool) {
	stop, ok := ctx.Value(stopKey{}).(time.Time)
	return stop, ok
}

// until ends ctx after d, or at its request's stop time if that comes first.
func until(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if stop, ok := stopTime(ctx); ok && time.Until(stop) < d {
		return context.WithDeadlineCause(ctx, stop, errRequestTimeUp)
	}
	return context.WithTimeoutCause(ctx, d, errTimeUp)
}

// maxSilence is how long ClickHouse may say nothing of a query. While it works on one, whatever that
// does, it reports progress ten times a second (over its native protocol; HTTP has none). So past this
// it hangs or is too busy to start the query, or the query still waits for a connection.
const maxSilence = 5 * time.Second

// silence measures how long ClickHouse says nothing of a query.
type silence struct {
	mu      sync.Mutex
	since   time.Time
	longest time.Duration
}

// end ends the silence that began with the last call, and returns the longest so far.
func (s *silence) end() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.longest = max(s.longest, now.Sub(s.since))
	s.since = now
	return s.longest
}

// limitedConn runs queries on ClickHouse, each within its limits. It is all an Executor has of the
// connection, so no query goes out without them.
type limitedConn struct {
	conn interface {
		Query(ctx context.Context, sql string, args ...any) (driver.Rows, error)
	}
	timeout  time.Duration // 0 leaves it to the caller
	patience time.Duration // a query that ClickHouse says nothing of for so long has stalled
	settings clickhouse.Settings
	share    *share    // nil lets any number run at once
	held     *heldTurn // nil gives each query a turn of its own
	spent    *spent    // nil unless someone asks what a run costs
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
		"max_bytes_ratio_before_external_group_by":  0.75, // at its default, ClickHouse 26.8.66 and later spill from half of maxMemory
		"max_bytes_ratio_before_external_sort":      0,    // see chq.Query.WithSpillThreshold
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
// that stopped at a limit, got no turn or wasn't done in time returns a *LimitError, or
// ErrTooManyRows past its max_rows_to_read. The rows scan had by then are no answer.
func (c limitedConn) eachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) (err error) {
	if c.timeout > 0 {
		ctx = StopInTime(ctx)
	}
	var waited time.Duration
	defer func(asked time.Time) { c.spent.add(waited, time.Since(asked)-waited) }(time.Now())
	warn := func(says string, err error) {
		slog.WarnContext(ctx, "clickhouse: "+what+says, slogx.Error(err), slog.Duration("waited", waited),
			slog.String("project_id", projectID), slog.String("sql", truncateSQL(sql)), slog.Int("arg_count", len(args)))
	}

	// It holds its turn until its rows are closed, as it does its connection.
	waited, end, err := c.turn(ctx, projectID)
	switch {
	case errors.Is(err, errTooManyQueries):
		warn(" got no turn", err)
		return err
	case err != nil:
		recordQueryError(ctx, "clickhouse: "+what+" failed", projectID, sql, len(args), err)
		return err
	}
	defer end()

	quiet := &silence{since: time.Now()}
	heard := clickhouse.WithProgress(func(*clickhouse.Progress) { quiet.end() })
	queryCtx := ctx
	if c.timeout > 0 {
		var cancel context.CancelFunc
		queryCtx, cancel = until(ctx, c.timeout)
		defer cancel()
	}
	// Over HTTP, ClickHouse doesn't notice that this side gave up. It gets 5 seconds more, so that
	// limitHit sees the context end first and can say which limit it was.
	c = c.with(chdep.WithTimeLimit(queryCtx, clickhouse.Settings{}))
	queryCtx = clickhouse.Context(queryCtx, clickhouse.WithSettings(c.settings), heard)
	fail := func(step string, err error) error {
		limit := limitHit(queryCtx, err)
		switch {
		case c.stalled(ctx, limit, err, quiet.end()):
			recordQueryError(ctx, "clickhouse: "+what+" stalled", projectID, sql, len(args), err)
			return errStalled
		case errors.Is(limit, errOutOfTime):
			warn(" ran out of time", err)
			return limit
		case limit != nil:
			warn(" hit a limit", err)
			return limit
		}
		// The driver can return why ctx ended, which may be what another query of the request ran into.
		if cause := context.Cause(ctx); cause != nil && errors.Is(err, cause) {
			err = ctx.Err()
		}
		recordQueryError(ctx, "clickhouse: "+what+step+" failed", projectID, sql, len(args), err)
		return err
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

// stalled reports whether a query stopped with err because ClickHouse didn't answer, after it had
// said nothing for as long as silent. ctx is the request's, and limit what limitHit made of err.
func (c limitedConn) stalled(ctx context.Context, limit, err error, silent time.Duration) bool {
	if limit != nil {
		_, answered := errors.AsType[*clickhouse.Exception](err) // ClickHouse says which limit
		return !answered && silent >= c.patience
	}
	// The driver gives up on a connection after a time of its own, however short. Once the request
	// has ended, a timeout says nothing.
	timeout, ok := errors.AsType[net.Error](err)
	return ctx.Err() == nil && (ok && timeout.Timeout() || errors.Is(err, clickhouse.ErrAcquireConnTimeout))
}

// limitHit returns what to answer for a query that stopped with err at one of its limits or at its
// request's stop time, and nil when something else stopped it. ctx is the query's own.
func limitHit(ctx context.Context, err error) error {
	if ex, ok := errors.AsType[*clickhouse.Exception](err); ok {
		switch {
		case ex.Code == tooManyRows:
			return ErrTooManyRows
		// The server's own limit has the same code, and reads "(total) memory limit exceeded".
		case ex.Code == memoryLimitExceeded && strings.Contains(ex.Message, "Query memory limit exceeded"),
			ex.Code == tooManyTemporaryFiles, ex.Code == tooLargeArray:
			return errTooMuchMemory
		}
	}
	// The driver's socket has ctx's deadline too, and can time out a moment before ctx does.
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 0 {
		<-ctx.Done()
	}
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errTimeUp):
		return errTooSlow
	case errors.Is(cause, errRequestTimeUp):
		return errOutOfTime
	}
	return nil
}
