package protocol

import (
	"maps"
	"sync"
	"time"
)

// logLimiter lets a key through once per period, so an SDK that calls CheckCompatibility at
// every start logs its shortfall once an hour, not once a call. It holds at
// most size keys, so callers can't grow it without bound: when full it drops
// the expired keys, and refuses new ones while none has expired.
type logLimiter struct {
	mu    sync.Mutex
	every time.Duration
	size  int
	now   func() time.Time
	last  map[string]time.Time
}

func newLogLimiter(every time.Duration, size int, now func() time.Time) *logLimiter {
	return &logLimiter{every: every, size: size, now: now, last: map[string]time.Time{}}
}

func (l *logLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if last, ok := l.last[key]; ok && now.Sub(last) < l.every {
		return false
	}
	if _, ok := l.last[key]; !ok && len(l.last) >= l.size {
		maps.DeleteFunc(l.last, func(_ string, last time.Time) bool { return now.Sub(last) >= l.every })
		if len(l.last) >= l.size {
			return false
		}
	}
	l.last[key] = now
	return true
}
