package cron

import "testing"

// iota already guarantees this. The test is here for the day someone assigns an
// explicit value, because a duplicate key fails silently: the second job sees the
// lock held, decides another pass is covering it, and exits 0 having done nothing.
func TestLockKeysAreUnique(t *testing.T) {
	seen := map[LockKey]bool{}
	for _, j := range AllJobs {
		if seen[j.Key] {
			t.Errorf("job %s has another job's lock key %d", j.Name, j.Key)
		}
		seen[j.Key] = true
	}
	// Catches a key declared without being added here, which would otherwise leave
	// the uniqueness check above asserting over a stale list.
	if len(AllJobs) != int(lockKeyCount) {
		t.Errorf("AllJobs has %d entries, want %d declared keys", len(AllJobs), lockKeyCount)
	}
}
