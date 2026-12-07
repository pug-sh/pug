package protocol

import (
	"testing"
	"time"
)

func TestLogLimiter(t *testing.T) {
	now := time.Unix(0, 0)
	l := newLogLimiter(time.Hour, 2, func() time.Time { return now })
	if !l.allow("a") || l.allow("a") {
		t.Fatal("a: want allowed once within the hour")
	}
	if !l.allow("b") {
		t.Fatal("b: want allowed")
	}
	if l.allow("c") {
		t.Fatal("c: the limiter is full, want refused")
	}
	now = now.Add(time.Hour)
	if !l.allow("c") || !l.allow("a") {
		t.Fatal("after an hour: want c and a allowed again")
	}
}
