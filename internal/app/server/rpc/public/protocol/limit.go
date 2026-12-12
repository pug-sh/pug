package protocol

import (
	"sync"
	"time"
)

// logLimiter lets a key through once per period, so an SDK that calls
// CheckCompatibility at every start logs its shortfall once an hour, not once
// a call. It never forgets a key, so its keys must come from a fixed set, never
// from what a caller sends: CheckCompatibility's are an SDK's label and a
// package of the answer.
type logLimiter struct {
	mu    sync.Mutex
	every time.Duration
	now   func() time.Time
	last  map[string]time.Time
}

func newLogLimiter(every time.Duration, now func() time.Time) *logLimiter {
	return &logLimiter{every: every, now: now, last: map[string]time.Time{}}
}

func (l *logLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if last, ok := l.last[key]; ok && now.Sub(last) < l.every {
		return false
	}
	l.last[key] = now
	return true
}
