package insights

import (
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// The names of top users come from a query of their own. The ranking stands without them.
func TestTopUsersWhoseNamesHitALimitComeWithoutThem(t *testing.T) {
	conn := heldConn{started: make(chan struct{}, 2), ends: make(chan heldResult)}
	go func() {
		conn.ends <- heldResult{text: "ada", value: 1}
		conn.ends <- heldResult{err: insightstest.ErrOverMemory}
	}()
	resp, err := ExecuteQuery(t.Context(), NewExecutor(conn), "proj", topK(storedNow, insightsv1.TopKQuery_DIMENSION_USER), storedNow)
	got := resp.GetTopK().GetRows()
	if err != nil || len(got) != 1 {
		t.Fatalf("answer = %v, %v; want one row", resp, err)
	}
	if got[0].GetDimensionValue() != "ada" || got[0].GetValue() != 1 || got[0].GetProfile() != nil {
		t.Errorf("row = %v, want ada at 1 with no profile", got[0])
	}
}

// Viewers who waited for a cron run that hit its limit don't get its error. One of them asks again.
func TestThoseWaitingForACronRunAtItsLimitAskAgain(t *testing.T) {
	skipWithoutRedis(t)
	later := storedNow.Add(2 * time.Hour)
	s := newStored(t, testutil.SetupRedis(t).Client)
	s.answer(longRuns, 1, storedNow)
	go func() { _, _, _ = s.Refresh(t.Context(), "proj", total(later, -1), 1, later) }()
	s.runs()
	a := s.ask(t.Context(), later, time.Hour)
	a.joins()
	s.conn.ends <- heldResult{err: insightstest.ErrOverMemory}
	s.runs()
	s.conn.ends <- heldResult{value: 2}
	a.want(2, later)
}
