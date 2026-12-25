package annotations

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

func TestBigSurge(t *testing.T) {
	const day = 24 * time.Hour
	began := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		visitors int64
		usual    *int64        // the project's visitors in the 28 days before, or since it was created
		existed  time.Duration // how long the project had
		want     bool
	}{
		{"a fifth of a usual day", 30, proto.Int64(28 * 150), 365 * day, true},
		{"less than a fifth", 29, proto.Int64(28 * 150), 365 * day, false},
		{"a fifth, project 2 days old", 30, proto.Int64(300), 2 * day, true},
		{"less than a fifth, project 2 days old", 29, proto.Int64(300), 2 * day, false},
		{"a fifth, project an hour old", 30, proto.Int64(150), time.Hour, true},
		{"less than a fifth, project an hour old", 29, proto.Int64(150), time.Hour, false},
		{"a project created since", 30, proto.Int64(150), -time.Hour, true},
		{"nobody usually", 1, proto.Int64(0), 365 * day, true},
		{"a usual day not counted yet", 500, nil, 365 * day, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := annotationsv1.TrafficSourceDetails_builder{
				Outcome: annotationsv1.TrafficSourceOutcome_builder{UsualVisitorCount: tc.usual}.Build(),
			}.Build()
			if got := BigSurge(tc.visitors, d, began, began.Add(-tc.existed)); got != tc.want {
				t.Errorf("BigSurge = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestMostlyAutomated(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 5, 12, 9, minute, 0, 0, time.UTC) }
	surge := Span{Start: at(0), End: at(30)}
	burst := func(referred int64, from, to int) BurstVisitors {
		return BurstVisitors{Span: Span{Start: at(from), End: at(to)}, Count: 500, Referred: referred}
	}
	for _, tc := range []struct {
		name     string
		visitors int64
		bursts   []BurstVisitors
		want     bool
	}{
		{"half of them", 100, []BurstVisitors{burst(50, 10, 12)}, true},
		{"less than half", 101, []BurstVisitors{burst(50, 10, 12)}, false},
		{"half of them in two bursts", 100, []BurstVisitors{burst(25, 10, 12), burst(25, 20, 21)}, true},
		{"a burst that nobody sent", 100, []BurstVisitors{burst(0, 10, 12)}, false},
		{"a burst over all of the surge", 100, []BurstVisitors{burst(50, -5, 40)}, true},
		// A burst's end is when its last visitor came, a surge's when it was over.
		{"a burst whose last visitor came as it began", 100, []BurstVisitors{burst(50, -5, 0)}, true},
		{"a burst before it", 100, []BurstVisitors{burst(50, -5, -1)}, false},
		{"a burst that began as it ended", 100, []BurstVisitors{burst(50, 30, 32)}, false},
		{"no burst", 100, nil, false},
		{"no burst and nobody", 0, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := MostlyAutomated(tc.visitors, surge, tc.bursts); got != tc.want {
				t.Errorf("MostlyAutomated = %t, want %t", got, tc.want)
			}
		})
	}
}

// Whether anyone sent a burst's visitors says nothing about the pages they saw.
func TestMostlyAutomatedPage(t *testing.T) {
	first := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	week := Span{Start: first, End: first.AddDate(0, 0, 6)}
	burst := func(visitors int64, day int) BurstVisitors {
		at := first.AddDate(0, 0, day)
		return BurstVisitors{Span: Span{Start: at, End: at.Add(time.Minute)}, Count: visitors, Referred: 1}
	}
	for _, tc := range []struct {
		name     string
		visitors int64
		bursts   []BurstVisitors
		want     bool
	}{
		{"half of them, in two bursts", 100, []BurstVisitors{burst(20, 1), burst(30, 3)}, true},
		{"less than half", 101, []BurstVisitors{burst(20, 1), burst(30, 3)}, false},
		{"a burst from before the page", 100, []BurstVisitors{burst(50, -1)}, false},
		{"no burst", 100, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := MostlyAutomatedPage(tc.visitors, week, tc.bursts); got != tc.want {
				t.Errorf("MostlyAutomatedPage = %t, want %t", got, tc.want)
			}
		})
	}
}
