package seed

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	chdeps "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
)

// asyncInserts connects to the ClickHouse at address with async inserts on, as they are by default since ClickHouse 26. Here they are
// stored a minute later.
func asyncInserts(t *testing.T, address string) *chdeps.Conn {
	t.Helper()
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("async_insert", "1")
	q.Set("wait_for_async_insert", "0")
	q.Set("async_insert_use_adaptive_busy_timeout", "0")
	q.Set("async_insert_busy_timeout_max_ms", "60000")
	u.RawQuery = q.Encode()
	ch, err := chdeps.NewWriterPool(t.Context(), &chdeps.Config{URL: u.String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	return ch
}

// TestPlayer has three players write one story. The second goes on after an insert of which ClickHouse stored a part, and the third two
// days after the second. Every event is stored once.
func TestPlayer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx, tc, s := t.Context(), testutil.SetupClickHouse(t), testScript(0.02)
	ch, now := asyncInserts(t, tc.URL), s.Start.Add(3*oneDay)
	newPlayer := func() *Player {
		t.Helper()
		p, err := NewPlayer(ctx, ch, s, now)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	play := func(p *Player, until time.Time) {
		t.Helper()
		for p.At().Before(until) {
			before := p.At()
			if err := p.Step(ctx, until); err != nil {
				t.Fatal(err)
			}
			if took := p.At().Sub(before); took <= 0 || took > 6*time.Hour {
				t.Fatalf("the step from %s took %s", before, took)
			}
		}
	}

	// The project's public key lets anyone send events, dated today or from before the shop was there.
	const stranger = "visitor-1"
	strangers := []event{
		storedEvent(stranger, "web", "page_view", s.Start.Add(-time.Hour), nil), storedEvent(stranger, "web", "page_view", now, nil),
	}
	if err := (chStore{ch: tc.Conn}).insertEvents(ctx, s.ProjectID, strangers); err != nil {
		t.Fatal(err)
	}
	if first, err := FirstEvent(ctx, ch, s.ProjectID); err != nil || !first.IsZero() {
		t.Errorf("before the script began its first event is of %s (err %v)", first, err)
	}
	first := newPlayer()
	if !first.At().Equal(s.Start) {
		t.Errorf("a new demo begins at %s, want %s", first.At(), s.Start)
	}
	play(first, s.Start.Add(40*time.Hour))

	// A third of the next insert is stored when the second player looks where to go on, a third lands after that, and the rest never.
	var thirds [3][]LiveEvent
	next := testStream(t, s, first.At()).Until(first.At().Add(6 * time.Hour)).Events
	for i, e := range next {
		n := (len(next) - 1 - i) % 3
		thirds[n] = append(thirds[n], e)
	}
	// Also one of the script's events is there that lies ahead, from a clock that was wrong.
	ahead := testStream(t, s, now.Add(time.Hour)).Until(now.Add(2 * time.Hour)).Events[:1]
	for _, events := range [][]LiveEvent{thirds[0], ahead} {
		if err := first.insertEvents(ctx, events); err != nil {
			t.Fatal(err)
		}
	}
	second := newPlayer()
	if err := first.insertEvents(ctx, thirds[1]); err != nil {
		t.Fatal(err)
	}
	play(second, now)
	if err := second.Step(ctx, now); err != nil || !second.At().Equal(now) {
		t.Errorf("with nothing to play a step ends at %s (err %v), want %s", second.At(), err, now)
	}
	now = now.Add(3 * time.Hour)
	play(second, now)
	now = now.Add(2 * oneDay)
	play(newPlayer(), now)

	type row struct {
		ID, Person, Session, Kind string
		At                        time.Time
	}
	want := testStream(t, s, s.Start).Until(now)
	var wantEvents, gotEvents []row
	for _, e := range want.Events {
		wantEvents = append(wantEvents, row{e.EventID, e.DistinctID, e.SessionID, e.Kind, e.OccurTime})
	}
	if err := ch.Select(ctx, &gotEvents, `
		SELECT toString(event_id) AS ID, distinct_id AS Person, toString(session_id) AS Session, kind AS Kind, occur_time AS At
		FROM events WHERE project_id = ? AND distinct_id != ? ORDER BY occur_time, ID`, s.ProjectID, stranger); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantEvents, gotEvents); diff != "" {
		t.Errorf("events (-script +stored):\n%.3000s", diff)
	}
	// A merge can have removed a copy from the events by now. The rollup keeps it.
	var counted uint64
	if err := ch.QueryRow(ctx, "SELECT sum(cnt) FROM dashboard_event_rollup_daily WHERE project_id = ? AND dim_name = '$__total__'", s.ProjectID).
		Scan(&counted); err != nil || counted != uint64(len(want.Events)+len(strangers)) {
		t.Errorf("the rollup counts %d events (err %v), want %d and %d of strangers", counted, err, len(want.Events), len(strangers))
	}
	if got, err := FirstEvent(ctx, ch, s.ProjectID); err != nil || !got.Equal(want.Events[0].OccurTime) {
		t.Errorf("the script's first event is of %s (err %v), want %s", got, err, want.Events[0].OccurTime)
	}

	type profile struct {
		ID, ExternalID, Properties string
		CreateTime, UpdateTime     time.Time
	}
	inOrder := func(properties []byte) string { // ClickHouse has an order and escapes of its own
		var all map[string]any
		if err := json.Unmarshal(properties, &all); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(all)
	}
	var wantProfiles, gotProfiles []profile
	for _, p := range want.Profiles {
		properties, err := json.Marshal(p.Properties)
		if err != nil {
			t.Fatal(err)
		}
		wantProfiles = append(wantProfiles, profile{p.ID, p.ExternalID, inOrder(properties), p.CreateTime, p.UpdateTime})
	}
	slices.SortFunc(wantProfiles, func(a, b profile) int { return strings.Compare(a.ID, b.ID) })
	if err := ch.Select(ctx, &gotProfiles, `
		SELECT id AS ID, external_id AS ExternalID, toString(properties) AS Properties, create_time AS CreateTime, update_time AS UpdateTime
		FROM profiles FINAL WHERE project_id = ? ORDER BY id`, s.ProjectID); err != nil {
		t.Fatal(err)
	}
	for i := range gotProfiles {
		gotProfiles[i].Properties = inOrder([]byte(gotProfiles[i].Properties))
	}
	if len(wantProfiles) < 10 {
		t.Errorf("only %d people have a profile", len(wantProfiles))
	}
	if diff := cmp.Diff(wantProfiles, gotProfiles); diff != "" {
		t.Errorf("profiles (-script +stored):\n%.3000s", diff)
	}
}
