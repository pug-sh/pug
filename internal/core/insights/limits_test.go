package insights

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/sethvargo/go-envconfig"

	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// endlessConn answers no query, and returns when the query's context ends.
type endlessConn struct{ driver.Conn }

func (endlessConn) Query(ctx context.Context, _ string, _ ...any) (driver.Rows, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// ioTimeoutConn answers no query. It gives the query's deadline to its socket, as the driver
// does, and returns what that says.
type ioTimeoutConn struct{ driver.Conn }

func (ioTimeoutConn) Query(ctx context.Context, _ string, _ ...any) (driver.Rows, error) {
	deadline, _ := ctx.Deadline()
	time.Sleep(time.Until(deadline))
	return nil, fmt.Errorf("query processing: failed to read first block packet: %w", os.ErrDeadlineExceeded)
}

func isLimit(err error) bool {
	_, ok := errors.AsType[*LimitError](err)
	return ok
}

// The app words a limit by its reason, so a wrong one would give the wrong advice.
func TestLimitReasons(t *testing.T) {
	for limit, want := range map[*LimitError]commonerrorsv1.ErrorReason{
		errTooSlow:        commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW,
		errTooMuchMemory:  commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_MUCH_MEMORY,
		errPickerMemory:   commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_MUCH_MEMORY,
		errOutOfTime:      commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_OUT_OF_TIME,
		errTooManyQueries: commonerrorsv1.ErrorReason_ERROR_REASON_TOO_MANY_QUERIES,
	} {
		if limit.Reason != want {
			t.Errorf("%q has the reason %v, want %v", limit.Message, limit.Reason, want)
		}
	}
}

// The limit holds for every query, also when its caller would wait longer.
func TestAQueryStopsAtItsTimeLimit(t *testing.T) {
	for conn, waits := range map[driver.Conn]string{endlessConn{}: "the context", ioTimeoutConn{}: "the socket"} {
		executor := NewExecutor(conn)
		executor.ch.patience = time.Hour // as if ClickHouse had reported progress
		for name, query := range executorQueries(executor) {
			t.Run(waits+" "+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
					defer cancel()
					began := time.Now()
					if err := query(ctx); !errors.Is(err, errTooSlow) {
						t.Errorf("err = %v, want %v", err, errTooSlow)
					}
					if took := time.Since(began); took != queryTimeout {
						t.Errorf("it ran for %s, want %s", took, queryTimeout)
					}
				})
			})
		}
	}
}

// lateConn says nothing of a query for so long, and then fails it with err.
type lateConn struct {
	driver.Conn
	after time.Duration
	err   error
}

func (c lateConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	time.Sleep(c.after)
	return nil, c.err
}

// While ClickHouse works on a query it reports progress. When it says nothing for long, a shorter
// time range wouldn't help, so whoever asked hears to try again, and it is an error in the logs.
func TestAStalledQueryIsNotTooSlow(t *testing.T) {
	const second = time.Second
	noHandshake := fmt.Errorf("handshake: failed to read packet: %w", os.ErrDeadlineExceeded)
	refused := &clickhouse.Exception{Code: 202, Message: "Too many simultaneous queries. Maximum: 100."}
	for name, tc := range map[string]struct {
		conn       driver.Conn
		want       error
		after      time.Duration
		level, log string
	}{
		"no answer":                        {endlessConn{}, errOutOfTime, 45 * second, "ERROR", "stalled"},
		"no answer on the socket":          {ioTimeoutConn{}, errOutOfTime, 45 * second, "ERROR", "stalled"},
		"no free connection":               {lateConn{after: 3 * second, err: clickhouse.ErrAcquireConnTimeout}, errOutOfTime, 3 * second, "ERROR", "stalled"},
		"no new connection":                {lateConn{after: 3 * second, err: noHandshake}, errOutOfTime, 3 * second, "ERROR", "stalled"},
		"no new connection over TLS":       {lateConn{after: 3 * second, err: context.DeadlineExceeded}, errOutOfTime, 3 * second, "ERROR", "stalled"},
		"no new connection until too late": {lateConn{after: 70 * second, err: noHandshake}, errOutOfTime, 70 * second, "ERROR", "stalled"},
		"nobody listens":                   {lateConn{err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}, syscall.ECONNREFUSED, 0, "ERROR", "failed"},
		"a broken connection":              {lateConn{err: io.ErrUnexpectedEOF}, io.ErrUnexpectedEOF, 0, "ERROR", "failed"},
		"a broken connection, late":        {lateConn{after: 10 * second, err: io.ErrUnexpectedEOF}, io.ErrUnexpectedEOF, 10 * second, "ERROR", "failed"},
		"refused, late":                    {lateConn{after: 10 * second, err: refused}, refused, 10 * second, "ERROR", "failed"},
		"past its memory limit, late":      {lateConn{after: 10 * second, err: insightstest.ErrOverMemory}, errTooMuchMemory, 10 * second, "WARN", "hit a limit"},
		"past its number of rows":          {lateConn{err: &clickhouse.Exception{Code: tooManyRows}}, ErrTooManyRows, 0, "WARN", "hit a limit"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				wantEnd(ctx, t, tc.conn, tc.want, tc.after, tc.level, tc.log)
			})
		})
	}
	// Its queries stop a tenth of its time earlier. Under 5 seconds nobody can tell.
	for request, log := range map[time.Duration][2]string{5 * second: {"WARN", "ran out of time"}, 10 * second: {"ERROR", "stalled"}} {
		t.Run(fmt.Sprintf("a request of %s", request), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), request)
				defer cancel()
				wantEnd(ctx, t, endlessConn{}, errOutOfTime, request*9/10, log[0], log[1])
			})
		})
	}
	t.Run("its viewer leaves", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(10*second, cancel)
			wantEnd(ctx, t, endlessConn{}, context.Canceled, 10*second, "ERROR", "failed")
		})
	})
}

// wantEnd runs a query on conn, and checks how it ends, the one line it logs, and that OnlyWarned agrees with that line.
func wantEnd(ctx context.Context, t *testing.T, conn driver.Conn, want error, after time.Duration, level, says string) {
	t.Helper()
	logs := captureLogs(t)
	began := time.Now()
	_, err := NewExecutor(conn).QueryStringColumn(ctx, "proj", "SELECT 1", nil)
	if took := time.Since(began); !errors.Is(err, want) || took != after {
		t.Errorf("after %s: %v, want %v after %s", took, err, want, after)
	}
	if warned := OnlyWarned(err); warned != (level == "WARN") {
		t.Errorf("OnlyWarned(%v) = %t, want what the log says: %s", err, warned, level)
	}
	line := fmt.Sprintf("level=%s msg=\"clickhouse: query string column %s\"", level, says)
	if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, line) || !strings.Contains(got, "project_id=proj") {
		t.Errorf("logged %q, want one line with %s and the project", got, line)
	}
}

// Each insight type passes its errors on by itself, and a funnel without step timing does it in a
// place of its own.
func TestEveryInsightSaysThatItHitALimit(t *testing.T) {
	asks := map[string]*insightsv1.InsightQuerySpec{
		"a funnel without step timing": insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(), Events: eventQueries("view", "buy"),
		}.Build(),
	}
	maps.Copy(asks, everyInsight())
	for name, spec := range asks {
		_, err := ExecuteQuery(t.Context(), NewExecutor(insightstest.OverMemory{}), "proj", askAt(storedNow, spec), storedNow)
		if !errors.Is(err, errTooMuchMemory) {
			t.Errorf("%s: err = %v, want %v", name, err, errTooMuchMemory)
		}
	}
}

// Nobody waits for a cron, so its queries run until its own time is up, unless it gives them less.
func TestTheCronsOwnTimeIsNoLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		began := time.Now()
		_, err := NewExecutor(endlessConn{}).ForCron(1, 0).QueryStringColumn(ctx, "p", "SELECT 1", nil)
		if took := time.Since(began); !errors.Is(err, context.DeadlineExceeded) || isLimit(err) || took != 2*time.Minute {
			t.Errorf("after %s: %v, want the cron's own deadline after 2m", took, err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		executor := NewExecutor(endlessConn{}).ForCron(1, 2*time.Minute)
		executor.ch.patience = time.Hour // as if ClickHouse had reported progress
		began := time.Now()
		_, err := executor.QueryStringColumn(ctx, "p", "SELECT 1", nil)
		if took := time.Since(began); !errors.Is(err, errTooSlow) || took != 2*time.Minute {
			t.Errorf("after %s: %v, want %v after 2m", took, err, errTooSlow)
		}
	})
}

// A query may wait long for a connection and then be cut short while ClickHouse works on it.
func TestTheLongestSilenceCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		quiet := &silence{since: time.Now()}
		for _, tc := range []struct{ after, want time.Duration }{{6, 6}, {1, 6}, {7, 7}} {
			time.Sleep(tc.after)
			if got := quiet.end(); got != tc.want {
				t.Errorf("after %d more: %d, want %d", tc.after, got, tc.want)
			}
		}
	})
}

// A filter picker has no time range or breakdowns to change.
func TestAPickerPastItsTimeSaysToTryAgain(t *testing.T) {
	executor := NewExecutor(endlessConn{})
	executor.ch.timeout = time.Millisecond
	svc := NewService(executor, insightstest.NoRedis())
	_, names := svc.GetFilterSchema(t.Context(), "proj", "", nil)
	_, values := svc.GetPropertyValues(t.Context(), "proj", "$country", "", commonv1.PropertySource_PROPERTY_SOURCE_AUTO)
	for picker, err := range map[string]error{"names": names, "values": values} {
		if !errors.Is(err, errOutOfTime) {
			t.Errorf("%s: %v, want %v", picker, err, errOutOfTime)
		}
	}
}

// An empty variable reads as 0, which must not lift the limit.
func TestTheMemorySettingMovesTheLimit(t *testing.T) {
	for value, want := range map[string]struct{ limit, spill uint64 }{
		"":           {4 << 30, 3 << 30},
		"0":          {4 << 30, 3 << 30},
		"8589934592": {8 << 30, 6 << 30},
	} {
		var cfg Config
		if err := envconfig.ProcessWith(t.Context(), &envconfig.Config{
			Target: &cfg, Lookuper: envconfig.MapLookuper(map[string]string{"PUG_INSIGHTS_MAX_MEMORY_USAGE": value}),
		}); err != nil {
			t.Fatal(err)
		}
		sent := NewExecutor(endlessConn{}, WithMaxMemoryUsage(cfg.MaxMemoryUsage)).ch.settings
		if sent["max_memory_usage"] != want.limit || sent["max_bytes_before_external_group_by"] != want.spill || sent["max_bytes_before_external_sort"] != want.spill {
			t.Errorf("%q sends %v, want at most %d and temporary files from %d", value, sent, want.limit, want.spill)
		}
	}
}

// The read after an erasure and the cron send settings of their own. Everyone else's queries go on
// as before.
func TestAnExecutorsCopyLeavesItAsItWas(t *testing.T) {
	viewers := NewExecutor(endlessConn{})
	before := maps.Clone(viewers.ch.settings)
	viewers.with(clickhouse.Settings{"enable_reads_from_query_cache": 0})
	viewers.ForCron(1, 0)
	if !maps.Equal(viewers.ch.settings, before) || viewers.ch.timeout != queryTimeout || viewers.serial {
		t.Errorf("it now sends %v for %s (serial %t), want %v for %s", viewers.ch.settings, viewers.ch.timeout, viewers.serial, before, queryTimeout)
	}
}

// tooBigConn fails the query "too big" for its memory, and answers no other. causes has it return
// why a query's context ended, as the driver does for one still waiting for a connection.
type tooBigConn struct {
	endlessConn
	causes bool
}

func (c tooBigConn) Query(ctx context.Context, sql string, args ...any) (driver.Rows, error) {
	if sql == "too big" {
		return nil, insightstest.ErrOverMemory
	}
	rows, err := c.endlessConn.Query(ctx, sql, args...)
	if c.causes {
		err = context.Cause(ctx)
	}
	return rows, err
}

// The first of a request's queries to fail cancels the others, and only the first hit a limit.
func TestAQueryCanceledByAnothersLimitHitNone(t *testing.T) {
	for _, causes := range []bool{false, true} {
		logs := captureLogs(t)
		executor := NewExecutor(tooBigConn{causes: causes})
		group, ctx := executor.group(t.Context())
		var canceled error
		group.Go(func() error {
			_, canceled = executor.QueryStringColumn(ctx, "p", "SELECT 1", nil)
			return canceled
		})
		group.Go(func() error {
			_, err := executor.QueryStringColumn(ctx, "p", "too big", nil)
			return err
		})
		if err := group.Wait(); !errors.Is(err, errTooMuchMemory) {
			t.Errorf("the request's error = %v, want %v", err, errTooMuchMemory)
		}
		if !errors.Is(canceled, context.Canceled) || isLimit(canceled) {
			t.Errorf("the canceled query's error = %v, want that it was canceled", canceled)
		}
		if got := logs.String(); strings.Count(got, "hit a limit") != 1 || strings.Count(got, "canceled") != 1 {
			t.Errorf("logged %q, want one query at its limit and one canceled", got)
		}
	}
}

// A question that is too big is a warning, and its asker's to change. Trouble of the server's own
// is an error, and says nothing of itself.
func TestWhichFailuresAreTheQuerysLimit(t *testing.T) {
	logs := captureLogs(t)
	for name, tc := range map[string]struct {
		exception clickhouse.Exception
		want      error // nil when it is the server's trouble
	}{
		"the query's memory": {
			clickhouse.Exception{Code: 241, Message: "Query memory limit exceeded: would use 4.01 GiB (attempt to allocate chunk of 8.00 MiB), maximum: 4.00 GiB.: While executing AggregatingTransform."},
			errTooMuchMemory,
		},
		"the query's temporary files": {
			clickhouse.Exception{Code: 396, Message: "Limit for temporary files size exceeded (would consume 5368709121 / 5368709120 bytes)."},
			errTooMuchMemory,
		},
		"a list too long for a temporary file": {
			clickhouse.Exception{Code: 128, Message: "Too large array size 40000000 (maximum: 16777215): While executing AggregatingTransform."},
			errTooMuchMemory,
		},
		"the server's memory": {
			clickhouse.Exception{Code: 241, Message: "(total) memory limit exceeded: would use 57.61 GiB (attempt to allocate chunk of 8.00 MiB), maximum: 57.60 GiB."},
			nil,
		},
		"a full disk": {
			clickhouse.Exception{Code: 243, Message: "Could not reserve 1.00 MiB on disk default for temporary files."},
			nil,
		},
	} {
		for _, midStream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, mid-stream %t", name, midStream), func(t *testing.T) {
				logs.Reset()
				values, err := NewExecutor(streamConn{err: &tc.exception, midStream: midStream}).QueryStringColumn(t.Context(), "proj", "SELECT 1", nil)
				if values != nil {
					t.Errorf("it returned %v", values)
				}
				want, level := tc.want, "level=WARN"
				if want == nil {
					want, level = &tc.exception, "level=ERROR"
				}
				if !errors.Is(err, want) || isLimit(err) != (tc.want != nil) {
					t.Errorf("err = %v, want %v", err, want)
				}
				if got := strings.TrimSpace(logs.String()); strings.Count(got, "\n") != 0 ||
					!strings.Contains(got, level) || !strings.Contains(got, "project_id=proj") || !strings.Contains(got, `sql="SELECT 1"`) ||
					!strings.Contains(got, tc.exception.Message[:20]) {
					t.Errorf("logged %q, want one line at %s that names the project, the query and the cause", got, level)
				}
			})
		}
	}
}
