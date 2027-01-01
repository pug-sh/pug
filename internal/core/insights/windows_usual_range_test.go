package insights

import (
	"errors"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// Only exactly one hour, day or week that is over has a usual range, by the clock of the chart. 30 November 2026 is a Monday.
func TestWhichWindowsHaveAUsualRange(t *testing.T) {
	const none = insightsv1.Granularity_GRANULARITY_UNSPECIFIED
	for _, c := range []struct {
		name, tz, from, to string
		now                string // 20 December unless set
		want               insightsv1.Granularity
	}{
		{name: "an hour", tz: "UTC", from: "Nov 30 10:00", to: "Nov 30 11:00", want: byHour},
		{name: "an hour up to its last millisecond", tz: "UTC", from: "Nov 30 10:00", to: "Nov 30 10:59:59.999", want: byHour},
		{name: "an hour that has just ended", tz: "UTC", from: "Nov 30 10:00", to: "Nov 30 11:00", now: "Nov 30 11:00", want: byHour},
		{name: "an hour that isn't over", tz: "UTC", from: "Nov 30 10:00", to: "Nov 30 10:20", now: "Nov 30 10:20", want: none},
		{name: "a part of an hour", tz: "UTC", from: "Nov 30 10:00", to: "Nov 30 10:20", want: none},
		{name: "an hour from half past", tz: "UTC", from: "Nov 30 10:30", to: "Nov 30 11:30", want: none},
		{name: "an hour and a half", tz: "UTC", from: "Nov 30 10:00", to: "Nov 30 11:30", want: none},
		{name: "a day", tz: "Asia/Kolkata", from: "Nov 30 00:00", to: "Dec 1 00:00", want: byDay},
		{name: "a day, as the app ends it", tz: "Asia/Kolkata", from: "Nov 30 00:00", to: "Nov 30 23:59:59.999", want: byDay},
		{name: "a day by another clock", tz: "Asia/Kolkata", from: "Nov 30 05:30", to: "Dec 1 05:30", want: none},
		{name: "a day of 23 hours", tz: "America/New_York", from: "Mar 8 00:00", to: "Mar 9 00:00", want: byDay},
		{name: "a day of 25 hours", tz: "America/New_York", from: "Nov 1 00:00", to: "Nov 2 00:00", want: byDay},
		{name: "the first 24 of them", tz: "America/New_York", from: "Nov 1 00:00", to: "Nov 1 23:00", want: none},
		{name: "a day and a bit", tz: "UTC", from: "Nov 30 00:00", to: "Dec 1 00:00:00.5", want: none},
		{name: "a day that isn't over", tz: "UTC", from: "Nov 30 00:00", to: "Nov 30 15:00", now: "Nov 30 15:00", want: none},
		{name: "a day in its last second", tz: "UTC", from: "Nov 30 00:00", to: "Nov 30 23:59:59.5", now: "Nov 30 23:59:59.5", want: none},
		{name: "two days", tz: "UTC", from: "Nov 30 00:00", to: "Dec 2 00:00", want: none},
		{name: "a week", tz: "UTC", from: "Nov 30 00:00", to: "Dec 7 00:00", want: byWeek},
		{name: "seven days from a Sunday", tz: "UTC", from: "Nov 29 00:00", to: "Dec 6 00:00", want: none},
		{name: "a month", tz: "UTC", from: "Nov 1 00:00", to: "Dec 1 00:00", want: none},
	} {
		t.Run(c.name, func(t *testing.T) {
			now := "Dec 20 12:00"
			if c.now != "" {
				now = c.now
			}
			req := usualTrend(t, byDay, c.tz, "Jan 1 00:00", "Jan 3 00:00") // dates of its own, which play no part
			_, u, err := usualOfBucket(req, TimeWindow{clock(t, c.tz, c.from), clock(t, c.tz, c.to)}, clock(t, c.tz, now))
			if err != nil {
				t.Fatal(err)
			}
			got := none
			if u != nil {
				got = u.by
			}
			if got != c.want {
				t.Errorf("%s, want %s", got, c.want)
			}
		})
	}
}

// Without the days before, a count goes out without a range. But a ClickHouse that fails, or doesn't answer, would fail what is asked
// beside it too.
func TestUsualOfWindow_WhenTheDaysBeforeCannotBeRead(t *testing.T) {
	broken := errors.New("broken")
	events := usualTrend(t, byDay, "UTC", "Jan 1 00:00", "Jan 3 00:00")
	sessions := proto.CloneOf(events)
	sessions.GetSpec().SetEvents(nil)
	sessions.GetSpec().SetSession(insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build())
	day := TimeWindow{clock(t, "UTC", "Nov 30 00:00"), clock(t, "UTC", "Dec 1 00:00")}
	now := clock(t, "UTC", "Dec 20 12:00")
	for _, c := range []struct {
		name  string
		req   *insightsv1.QueryRequest
		cause error // that the failure names; a trend's names none
	}{{"events", events, broken}, {"sessions", sessions, nil}} {
		t.Run(c.name, func(t *testing.T) {
			if _, _, ok, err := NewExecutor(insightstest.OverMemory{}).UsualOfWindow(t.Context(), "proj", c.req, nil, day, now); ok || err != nil {
				t.Errorf("past a limit: %t, %v; want no range and no error", ok, err)
			}
			failing := heldConn{started: make(chan struct{}, 8), ends: make(chan heldResult, 1)}
			failing.ends <- heldResult{err: broken}
			if _, _, ok, err := NewExecutor(failing).UsualOfWindow(t.Context(), "proj", c.req, nil, day, now); ok || err == nil || c.cause != nil && !errors.Is(err, c.cause) {
				t.Errorf("a broken ClickHouse: %t, %v; want an error, %v", ok, err, c.cause)
			}
			silent := lateConn{err: clickhouse.ErrAcquireConnTimeout}
			if _, _, ok, err := NewExecutor(silent).UsualOfWindow(t.Context(), "proj", c.req, nil, day, now); ok || !errors.Is(err, errStalled) || !isLimit(err) {
				t.Errorf("no answer from ClickHouse: %t, %v; want an error, %v", ok, err, errStalled)
			}
			two := TimeWindow{day.From, day.To.AddDate(0, 0, 1)}
			unread := heldConn{started: make(chan struct{}, 8)}
			if _, _, ok, err := NewExecutor(unread).UsualOfWindow(t.Context(), "proj", c.req, nil, two, now); ok || err != nil || len(unread.started) != 0 {
				t.Errorf("two days: %t, %v after %d queries; want no range, no error and no query", ok, err, len(unread.started))
			}
		})
	}
}

// A chart can hold a formula. The count is its event's own all the same, and the chart stays as it is.
func TestUsualOfBucket_LeavesTheChartAlone(t *testing.T) {
	req := usualTrend(t, byHour, "UTC", "Jan 1 00:00", "Jan 3 00:00")
	req.GetSpec().SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A * 2")}.Build()})
	before := proto.CloneOf(req)
	_, u, err := usualOfBucket(req, TimeWindow{clock(t, "UTC", "Nov 30 00:00"), clock(t, "UTC", "Dec 1 00:00")}, clock(t, "UTC", "Dec 20 12:00"))
	if err != nil || u == nil {
		t.Fatalf("%v, %v; want a day", u, err)
	}
	if u.formula != nil || !u.counts() {
		t.Error("the range is that of the formula")
	}
	if !proto.Equal(req, before) {
		t.Errorf("the chart is now %v, want %v", req, before)
	}
}
