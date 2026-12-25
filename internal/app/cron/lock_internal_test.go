package cron

import (
	"errors"
	"testing"
)

// A rollback that fails after contention fails the pass. Every job exits 0 on
// errors.Is(err, ErrLockHeld), which a join of the two errors still matches.
func TestFailedRollbackAfterContentionIsNotContention(t *testing.T) {
	rollbackErr := errors.New("the connection is gone")
	if err := withRollbackError(ErrLockHeld, rollbackErr); errors.Is(err, ErrLockHeld) || !errors.Is(err, rollbackErr) {
		t.Errorf("contention, then a failed rollback = %v; want the rollback's error, and not ErrLockHeld", err)
	}
	passErr := errors.New("the pass failed")
	if err := withRollbackError(passErr, rollbackErr); !errors.Is(err, passErr) || !errors.Is(err, rollbackErr) {
		t.Errorf("a failed pass, then a failed rollback = %v; want both errors", err)
	}
	if err := withRollbackError(nil, rollbackErr); !errors.Is(err, rollbackErr) {
		t.Errorf("a pass, then a failed rollback = %v; want the rollback's error", err)
	}
}
