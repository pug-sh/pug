package erasure

import (
	"slices"
	"testing"
	"time"
)

func TestCheckPoint(t *testing.T) {
	for _, tt := range []struct{ age, want time.Duration }{
		{-time.Minute, 0},
		{0, 0},
		{4*time.Minute + 59*time.Second, 0},
		{5 * time.Minute, 5 * time.Minute},
		{9*time.Minute + 59*time.Second, 5 * time.Minute},
		{10 * time.Minute, 10 * time.Minute},
		{20 * time.Minute, 20 * time.Minute},
		{79 * time.Minute, 40 * time.Minute},
		{80 * time.Minute, 80 * time.Minute},
		{139 * time.Minute, 80 * time.Minute},
		{140 * time.Minute, 140 * time.Minute},
		{200 * time.Minute, 200 * time.Minute},
		{259 * time.Minute, 200 * time.Minute},
		{25 * time.Hour, 24*time.Hour + 20*time.Minute},
	} {
		if got := checkPoint(tt.age); got != tt.want {
			t.Errorf("checkPoint(%s) = %s, want %s", tt.age, got, tt.want)
		}
	}
}

func TestOnTable(t *testing.T) {
	b := &batch{id: batchB1}
	r := &batchedRequest{id: "r1", projectID: "p1", ids: []string{"a", "b"}, batch: b, first: 3, count: 2}
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	later := at.Add(time.Second)
	id := func(n int) statementID { return statementID{batchB1, "events", n} }
	for _, tt := range []struct {
		name string
		sts  map[statementID]*statementState
		want onTable
	}{
		{"one of two done", map[statementID]*statementState{id(3): {queuedAt: at, done: true}, id(4): {queuedAt: later}},
			onTable{queued: true, cut: later}},
		{"both done, the latest cut", map[statementID]*statementState{id(3): {queuedAt: later, done: true}, id(4): {queuedAt: at, done: true}},
			onTable{done: true, queued: true, cut: later}},
		{"one unqueued", map[statementID]*statementState{id(3): {queuedAt: at, done: true}, id(4): {}},
			onTable{cut: at}},
		{"one with no row", map[statementID]*statementState{id(3): {queuedAt: at, done: true}},
			onTable{cut: at}},
		{"one vanished", map[statementID]*statementState{id(3): {queuedAt: at, vanished: true}, id(4): {queuedAt: at, done: true}},
			onTable{queued: true, cut: at, vanished: true}},
	} {
		got := r.on(eventsTable, tt.sts)
		if got.done != tt.want.done || got.queued != tt.want.queued || !got.cut.Equal(tt.want.cut) || got.vanished != tt.want.vanished {
			t.Errorf("%s: done %t, queued %t, cut %s, vanished %t; want %t, %t, %s, %t", tt.name,
				got.done, got.queued, got.cut, got.vanished, tt.want.done, tt.want.queued, tt.want.cut, tt.want.vanished)
		}
		if want := append(statementPairs(eventsTable, r.frozen, 3, 2, 3), statementPairs(eventsTable, r.frozen, 3, 2, 4)...); !slices.Equal(got.pairs, want) {
			t.Errorf("%s: pairs %v, want %v", tt.name, got.pairs, want)
		}
	}
	if o := r.on(aliasesTable, nil); len(o.pairs) != 0 {
		t.Errorf("a request without a profile has pairs %v on profile_aliases, want none", o.pairs)
	}
}
