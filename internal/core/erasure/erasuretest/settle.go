// Package erasuretest runs the erasure pass from other packages' tests, which
// record erase requests and check what is left once the pass carried them out.
package erasuretest

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pug-sh/pug/internal/core/erasure"
)

// Pass runs one erasure pass, as at now. A failed pass fails the test: a request
// the pass can't erase is marked failed, which is no error of the pass's.
func Pass(t testing.TB, pgW *pgxpool.Pool, ch driver.Conn) {
	t.Helper()
	if err := erasure.NewService(pgW, ch, noAnswers{}).Pass(t.Context(), time.Now()); err != nil {
		t.Fatalf("erasure pass: %v", err)
	}
}

// noAnswers stands in for Redis, which the packages using Pass store no answers in.
type noAnswers struct{}

func (noAnswers) Erase(context.Context, string) error { return nil }

// Settle runs the erasure pass every 200ms until request requestID of project
// projectID is completed or failed, and returns which. It fails the test after a
// minute.
func Settle(t testing.TB, pgW *pgxpool.Pool, ch driver.Conn, projectID, requestID string) string {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		Pass(t, pgW, ch)
		var status string
		if err := pgW.QueryRow(t.Context(),
			"select status from compliance_requests where id = $1 and project_id = $2",
			requestID, projectID).Scan(&status); err != nil {
			t.Fatalf("read erase request %s: %v", requestID, err)
		}
		if status == "completed" || status == "failed" {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("erase request %s still %s after a minute of passes", requestID, status)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
