package protocol

import (
	"testing"
	"time"
)

func TestLogLimiter(t *testing.T) {
	now := time.Unix(0, 0)
	l := newLogLimiter(time.Hour, func() time.Time { return now })
	if !l.allow("a") || l.allow("a") {
		t.Fatal("a: want allowed once within the hour")
	}
	if !l.allow("b") {
		t.Fatal("b: want allowed, whatever a's turn")
	}
	now = now.Add(time.Hour - time.Nanosecond)
	if l.allow("a") {
		t.Fatal("a, just under an hour later: want refused")
	}
	now = now.Add(time.Nanosecond)
	if !l.allow("a") {
		t.Fatal("a, an hour later: want allowed again")
	}
}
