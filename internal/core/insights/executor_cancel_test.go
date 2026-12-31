package insights

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// streamConn fails every query with err, at the start or mid-stream.
type streamConn struct {
	driver.Conn
	err       error
	midStream bool
}

func (c streamConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	if c.midStream {
		return failedRows{err: c.err}, nil
	}
	return nil, c.err
}

type failedRows struct {
	driver.Rows
	err error
}

func (r failedRows) Columns() []string { return nil }
func (r failedRows) Next() bool        { return false }
func (r failedRows) Err() error        { return r.err }
func (r failedRows) Close() error      { return r.err }

// badRowConn answers every query with one row, which fails to scan with err.
type badRowConn struct {
	driver.Conn
	err error
}

func (c badRowConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	return &badRow{err: c.err}, nil
}

type badRow struct {
	driver.Rows
	err  error
	read bool
}

func (r *badRow) Columns() []string { return make([]string, 4) }
func (r *badRow) Next() bool        { first := !r.read; r.read = true; return first }
func (r *badRow) Scan(...any) error { return r.err }
func (r *badRow) Err() error        { return nil }
func (r *badRow) Close() error      { return nil }

func executorQueries(e *Executor) map[string]func(context.Context) error {
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	day := TimeWindow{now.AddDate(0, 0, -1), now}
	signUps := insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("sign_up")}.Build(),
			}.Build()},
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
	return map[string]func(context.Context) error{
		"CountWindows": func(ctx context.Context) error {
			_, err := e.CountWindows(ctx, "p", signUps, nil, []TimeWindow{day}, now)
			return err
		},
		"CountDimensions": func(ctx context.Context) error {
			_, _, err := e.CountDimensions(ctx, "p", signUps, nil, day, nil, nil, 5, 4, ValueCount{Count: 1, Baseline: 1}, now)
			return err
		},
		"DailyCounts": func(ctx context.Context) error { _, err := e.DailyCounts(ctx, "p", "sign_up", day); return err },
		"NewestEvent": func(ctx context.Context) error { _, _, err := e.NewestEvent(ctx, "p", now); return err },
		"QueryTrends": func(ctx context.Context) error { _, err := e.QueryTrends(ctx, "p", TrendsQuery{}); return err },
		"QueryScalar": func(ctx context.Context) error { _, err := e.QueryScalar(ctx, "p", ScalarQuery{}); return err },
		"QueryAggregateKeys": func(ctx context.Context) error {
			_, err := e.QueryAggregateKeys(ctx, "p", "SELECT 1", nil)
			return err
		},
		"QueryStringColumn": func(ctx context.Context) error {
			_, err := e.QueryStringColumn(ctx, "p", "SELECT 1", nil)
			return err
		},
		"QueryFunnel":   func(ctx context.Context) error { _, err := e.QueryFunnel(ctx, "p", FunnelQuery{}); return err },
		"QueryUserFlow": func(ctx context.Context) error { _, err := e.QueryUserFlow(ctx, "p", UserFlowQuery{}); return err },
		"QueryTopK": func(ctx context.Context) error {
			_, err := e.QueryTopK(ctx, "p", TopKQuery{sql: "SELECT 1"})
			return err
		},
		"QueryTopKProfiles": func(ctx context.Context) error {
			_, err := e.QueryTopKProfiles(ctx, "p", "SELECT 1", nil)
			return err
		},
		"QueryFunnelTiming": func(ctx context.Context) error {
			_, err := e.QueryFunnelTiming(ctx, "p", FunnelTimingQuery{kinds: []string{"sign_up"}}, nil)
			return err
		},
		"stepEvents":     func(ctx context.Context) error { _, err := e.stepEvents(ctx, "p", signUps, now); return err },
		"QueryRetention": func(ctx context.Context) error { _, err := e.QueryRetention(ctx, "p", RetentionQuery{}); return err },
		"QuerySessionStats": func(ctx context.Context) error {
			_, err := e.QuerySessionStats(ctx, "p", SessionStatsQuery{})
			return err
		},
	}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// A deadline means the query outran the request's budget, and a cancel on a live
// request came from something other than the caller, so both log like any failure.
// Closing the rows repeats the failure, which is logged once.
func TestExecutorLogsAFailedStream(t *testing.T) {
	logs := captureLogs(t)
	outOfBudget, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	for cause, ctx := range map[error]context.Context{
		errors.New("boom"): t.Context(), context.DeadlineExceeded: outOfBudget, context.Canceled: t.Context(),
	} {
		for name, query := range executorQueries(NewExecutor(streamConn{err: cause, midStream: true})) {
			logs.Reset()
			if err := query(ctx); !errors.Is(err, cause) {
				t.Errorf("%s (%v): err = %v", name, cause, err)
			}
			if !strings.Contains(logs.String(), "iteration failed") || strings.Count(logs.String(), "\n") != 1 {
				t.Errorf("%s (%v) did not log the failed stream once:\n%s", name, cause, logs)
			}
		}
	}
}

// The rows before one that can't be read are no answer.
func TestARowThatDoesNotScanFailsItsQuery(t *testing.T) {
	logs := captureLogs(t)
	cause := errors.New("boom")
	for name, query := range executorQueries(NewExecutor(badRowConn{err: cause})) {
		logs.Reset()
		if err := query(t.Context()); !errors.Is(err, cause) {
			t.Errorf("%s: err = %v, want %v", name, err, cause)
		}
		if !strings.Contains(logs.String(), "scan failed") || strings.Count(logs.String(), "\n") != 1 {
			t.Errorf("%s did not log the failed scan once:\n%s", name, logs)
		}
	}
}
