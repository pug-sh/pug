package seed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/pug-sh/pug/internal/crawler"
	chdeps "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/pug-sh/pug/internal/wellknown"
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

// TestPlayer has two players write one story. The second goes on after an insert of which ClickHouse stored a part. Every event is
// stored once.
func TestPlayer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx, tc, s := t.Context(), testutil.SetupClickHouse(t), testScript(0.02)
	ch, now := asyncInserts(t, tc.URL), s.Start.Add(3*oneDay)
	newPlayer := func(at time.Time) *Player {
		t.Helper()
		p, err := NewPlayer(ctx, ch, s, at)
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

	first := newPlayer(s.Start)
	play(first, s.Start.Add(40*time.Hour))
	// Every other event of the next insert is stored, and one that lies ahead, from a clock that was wrong.
	var part []LiveEvent
	for i, e := range testStream(t, s, first.At()).Until(first.At().Add(6 * time.Hour)).Events {
		if i%2 == 1 {
			part = append(part, e)
		}
	}
	part = append(part, testStream(t, s, now.Add(time.Hour)).Until(now.Add(2 * time.Hour)).Events[0])
	inTime, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := first.insertEvents(inTime, part); err != nil {
		t.Fatal(err)
	}
	// Whoever plays on after a player waits only so long for its last insert.
	if err := ch.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatal(err)
	}
	var limit uint64
	if err := ch.QueryRow(ctx, `SELECT max(toUInt64OrZero(Settings['max_execution_time'])) FROM system.query_log
		WHERE type = 'QueryFinish' AND query_kind = 'Insert' AND current_database = currentDatabase()`).Scan(&limit); err != nil || limit < 30 || limit > 35 {
		t.Errorf("ClickHouse gave the insert %d seconds (err %v), want 30 to 35", limit, err)
	}
	second := newPlayer(first.At())
	play(second, now)
	if err := second.Step(ctx, now); err != nil || !second.At().Equal(now) {
		t.Errorf("with nothing to play a step ends at %s (err %v), want %s", second.At(), err, now)
	}
	now = now.Add(3 * time.Hour)
	play(second, now)

	type row struct {
		ID, Person, Session, Kind string
		At                        time.Time
		Passive                   bool
	}
	want := testStream(t, s, s.Start).Until(now)
	var wantEvents, gotEvents []row
	for _, e := range want.Events {
		wantEvents = append(wantEvents, row{e.EventID, e.DistinctID, e.SessionID, e.Kind, e.OccurTime, wellknown.Passive(e.Kind)})
	}
	if err := ch.Select(ctx, &gotEvents, `
		SELECT toString(event_id) AS ID, distinct_id AS Person, toString(session_id) AS Session, kind AS Kind, occur_time AS At,
			passive AS Passive
		FROM events WHERE project_id = ? ORDER BY occur_time, ID`, s.ProjectID); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantEvents, gotEvents); diff != "" {
		t.Errorf("events (-script +stored):\n%.3000s", diff)
	}
	// A merge can have removed a copy from the events by now. The rollup keeps it.
	var counted uint64
	if err := ch.QueryRow(ctx, "SELECT sum(cnt) FROM dashboard_event_rollup_daily WHERE project_id = ? AND dim_name = '$__total__'", s.ProjectID).
		Scan(&counted); err != nil || counted != uint64(len(want.Events)) {
		t.Errorf("the rollup counts %d events (err %v), want %d", counted, err, len(want.Events))
	}
	// A crawler's request has what pug's pages about crawlers read in columns and in a number's slot.
	var requests, readable uint64
	if err := ch.QueryRow(ctx, `
		SELECT count(), countIf(bot AND bot_reason != '' AND pathname != '' AND hostname = 'pugandpals.example.com'
			AND variantElement(auto_properties['$status_code'], 'Int64') >= 200)
		FROM events WHERE project_id = ? AND kind = ?`, s.ProjectID, crawler.EventKind).
		Scan(&requests, &readable); err != nil || requests == 0 || readable != requests {
		t.Errorf("%d of %d crawler requests can be read (err %v)", readable, requests, err)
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
