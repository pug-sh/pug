package lastknown_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/profiles/lastknown"
	"github.com/pug-sh/pug/internal/testutil"
)

// before025 is a database as it was before migration 025, which tells passive events apart.
func before025(t *testing.T) upgrade {
	t.Helper()
	return databaseAt(t, testutil.SetupClickHouse, 24)
}

// did is one event, in a session that events share by its name. A kind such as payment_succeeded is passive.
func did(who, kind, session string, at time.Time) testutil.Event {
	return testutil.Event{
		EventID: uuid.NewString(), ProjectID: project, DistinctID: who, Kind: kind,
		SessionID: uuid.NewSHA1(uuid.Nil, []byte(who+session)).String(), OccurTime: at,
	}
}

// insertAsBefore inserts events as a worker from before migration 025 does, whose statement doesn't name passive. Each
// comes in as it happens, unless it says when it did.
func (u upgrade) insertAsBefore(ctx context.Context, events ...testutil.Event) error {
	batch, err := u.Conn.PrepareBatch(ctx, "INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, bot, insert_time)")
	if err != nil {
		return err
	}
	for _, e := range events {
		if e.InsertTime.IsZero() {
			e.InsertTime = e.OccurTime
		}
		if err := batch.Append(e.EventID, e.ProjectID, e.DistinctID, e.Kind, e.SessionID, e.OccurTime, e.Auto["$bot"] == "true", e.InsertTime); err != nil {
			return err
		}
	}
	return batch.Send()
}

// fillsActive says whether query fills in what people did in a month. That comes after the passive events of every month.
func fillsActive(query, month string) bool {
	return fills(query, month) && strings.Contains(query, "AND NOT passive\n")
}

// holdEvents keeps ClickHouse from rewriting events, so that every change of them waits.
func (u upgrade) holdEvents() {
	u.t.Helper()
	u.exec("SYSTEM STOP MERGES events")
	u.t.Cleanup(func() {
		_ = u.Conn.Exec(context.Background(), "SYSTEM START MERGES events")
	})
}

// activity is what somebody did, apart from what came to them.
type activity struct {
	Active, Passive time.Time // the latest event of each, zero for none
	Sessions        uint64    // of active events
}

// activities reads everybody's from distinct_id_activity_states, or from their events.
func (u upgrade) activities(from string) map[string]activity {
	u.t.Helper()
	query := "SELECT distinct_id, maxMerge(last_active_state), maxMerge(last_passive_state), uniqMerge(active_sessions_state)" +
		" FROM distinct_id_activity_states WHERE project_id = ? GROUP BY distinct_id"
	if from == "events" {
		query = "SELECT distinct_id, maxIf(occur_time, NOT passive), maxIf(occur_time, passive), uniqIf(session_id, NOT passive)" +
			" FROM events WHERE project_id = ? AND NOT startsWith(distinct_id, 'cookieless-') GROUP BY distinct_id"
	}
	rows, err := u.Conn.Query(u.t.Context(), query, project)
	if err != nil {
		u.t.Fatalf("read activities from %s: %v", from, err)
	}
	defer func() { _ = rows.Close() }()
	got := map[string]activity{}
	for rows.Next() {
		var id string
		var a activity
		if err := rows.Scan(&id, &a.Active, &a.Passive, &a.Sessions); err != nil {
			u.t.Fatalf("scan: %v", err)
		}
		for _, at := range []*time.Time{&a.Active, &a.Passive} {
			if *at = at.UTC(); at.Unix() == 0 {
				*at = time.Time{}
			}
		}
		got[id] = a
	}
	if err := rows.Err(); err != nil {
		u.t.Fatalf("read activities from %s: %v", from, err)
	}
	return got
}

// wantActivities compares everybody's, and checks that nothing else of them changed.
func (u upgrade) wantActivities(when string, want map[string]activity, rest map[string]seen) {
	u.t.Helper()
	if diff := cmp.Diff(want, u.activities("states")); diff != "" {
		u.t.Errorf("%s (-want +got):\n%s", when, diff)
	}
	if diff := cmp.Diff(rest, u.people()); diff != "" {
		u.t.Errorf("%s, what else the rows say (-want +got):\n%s", when, diff)
	}
}

// TestActiveBackfillRepairsWhoeverHadPassiveEvents upgrades a database whose people came before migration 025. Their
// newest event counts as something they did until migration 026, and a session that only a payment made counts as a
// visit. A second run changes nothing, and neither does a merge. The server is in Asia/Kolkata, where the last hours of
// September in UTC are October already. The backfill goes by UTC months, so it has to find September by the only event
// that is from it.
func TestActiveBackfillRepairsWhoeverHadPassiveEvents(t *testing.T) {
	u := databaseAt(t, testutil.SetupClickHouseIST, 24)
	lateInSeptember := time.Date(2026, 9, 30, 20, 0, 0, 0, time.UTC)
	bot := did("human-and-bot", "page_view", "crawl", inNovember.AddDate(0, 0, 9))
	bot.Auto = map[string]string{"$bot": "true"}
	if err := u.insertAsBefore(t.Context(),
		did("visitor", "page_view", "1", inOctober), did("visitor", "page_view", "2", inNovember),
		did("paid-later", "page_view", "1", inOctober), did("paid-later", "payment_succeeded", "payment", inNovember),
		did("came-in-september", "page_view", "1", lateInSeptember), did("came-in-september", "payment_succeeded", "payment", inNovember),
		did("failed-in-a-visit", "page_view", "1", inNovember), did("failed-in-a-visit", "payment_failed", "1", inNovember.Add(time.Minute)),
		did("failed-in-a-visit", "page_view", "1", inNovember.Add(2*time.Minute)),
		did("never-came", "notification_received", "1", inOctober), did("never-came", "notification_received", "2", inNovember),
		did("human-and-bot", "page_view", "1", inOctober), did("human-and-bot", "payment_succeeded", "payment", inNovember), bot,
		did("back-later", "payment_succeeded", "payment", inOctober),
		did("gone", "payment_succeeded", "payment", inOctober),
		did("cookieless-1", "payment_succeeded", "payment", inOctober),
	); err != nil {
		t.Fatal(err)
	}
	// Somebody whose row a retention run deleted, while an event of theirs stayed.
	u.exec("ALTER TABLE distinct_id_activity_states DELETE WHERE distinct_id = 'gone' SETTINGS mutations_sync = 1")

	u.migrate(25)
	if got, want := u.activities("states")["paid-later"], (activity{Active: inNovember, Sessions: 2}); got != want {
		t.Errorf("paid-later is %v before the backfill, want %v, or this proves nothing", got, want)
	}
	// These go through the new view: one from a worker that is still the old one, one from a new one.
	if err := u.insertAsBefore(t.Context(), did("back-later", "page_view", "1", inNovember), did("old-worker", "payment_succeeded", "payment", inNovember)); err != nil {
		t.Fatal(err)
	}
	own := did("says-so", "order_shipped", "parcel", inNovember)
	own.Auto = map[string]string{"$passive": "true"}
	testutil.InsertEvents(t.Context(), t, u.Conn, own)

	want := map[string]activity{
		"visitor":           {Active: inNovember, Sessions: 2},
		"paid-later":        {Active: inOctober, Passive: inNovember, Sessions: 1},
		"came-in-september": {Active: lateInSeptember, Passive: inNovember, Sessions: 1},
		"failed-in-a-visit": {Active: inNovember.Add(2 * time.Minute), Passive: inNovember.Add(time.Minute), Sessions: 1},
		"never-came":        {Passive: inNovember},
		// Its bot events are a row of their own, which this read adds to the other.
		"human-and-bot": {Active: inNovember.AddDate(0, 0, 9), Passive: inNovember, Sessions: 2},
		"back-later":    {Active: inNovember, Passive: inOctober, Sessions: 1},
		"old-worker":    {Passive: inNovember},
		"says-so":       {Passive: inNovember},
	}
	rest := u.people()
	u.migrate(26)
	u.wantActivities("after migration 026", want, rest)
	var human time.Time
	if err := u.Conn.QueryRow(t.Context(), "SELECT maxMerge(last_active_state) FROM distinct_id_activity_states WHERE distinct_id = 'human-and-bot' AND bot = 0").Scan(&human); err != nil {
		t.Fatal(err)
	}
	if !human.Equal(inOctober) {
		t.Errorf("without bots, human-and-bot was last active %s, want %s", human, inOctober)
	}

	if err := lastknown.BackfillActive(t.Context(), u.db); err != nil {
		t.Fatalf("a second run: %v", err)
	}
	u.wantActivities("after a second run", want, rest)
	u.exec("OPTIMIZE TABLE distinct_id_activity_states FINAL")
	u.wantActivities("once the rows are merged", want, rest)

	// Back before both, and there again.
	if _, err := u.provider.DownTo(t.Context(), 24); err != nil {
		t.Fatalf("DownTo(24): %v", err)
	}
	if diff := cmp.Diff(rest, u.people()); diff != "" {
		t.Errorf("after the way back (-want +got):\n%s", diff)
	}
	if err := u.insertAsBefore(t.Context(), did("visitor", "payment_succeeded", "payment", inNovember.Add(time.Hour))); err != nil {
		t.Fatalf("an insert after the way back: %v", err)
	}
	u.migrate(25)
	u.migrate(26)
	want["visitor"] = activity{Active: inNovember, Passive: inNovember.Add(time.Hour), Sessions: 2}
	want["says-so"] = activity{Active: inNovember, Sessions: 1} // What it said went with its column.
	if diff := cmp.Diff(want, u.activities("states")); diff != "" {
		t.Errorf("up again (-want +got):\n%s", diff)
	}
}

// TestActiveBackfillKeepsWhatRetentionDeleted has retention delete the events of September and October: before the
// upgrade, or as it begins and ClickHouse only queues that, or between the backfill's two passes, or after a run that was
// cut off once it had filled in September. Nobody may seem to have been away for longer, or to have come less often, only
// because nothing tells any more.
//
// Right after the delete, a push and a visit come in late, from before what was deleted. Each looks like the first event
// that its person ever had, and events holds nothing of what they did after it. Somebody imported has only late events,
// and all of them.
func TestActiveBackfillKeepsWhatRetentionDeleted(t *testing.T) {
	inSeptember, later := inOctober.AddDate(0, -1, 0), inNovember.AddDate(0, 0, 4)
	late := func(e testutil.Event) testutil.Event {
		e.InsertTime = later.AddDate(0, 1, 0)
		return e
	}
	for when, upgradeWith := range map[string]func(u upgrade, retention func(sync int)){
		"before the upgrade": func(u upgrade, retention func(int)) {
			retention(1)
			u.migrate(25)
			u.migrate(26)
		},
		"queued": func(u upgrade, retention func(int)) {
			u.holdEvents()
			retention(0)
			u.migrate(25)
			u.migrate(26)
		},
		"between the passes": func(u upgrade, retention func(int)) {
			u.migrate(25)
			deleted := false
			err := lastknown.BackfillActive(u.t.Context(), u.hooked(func(ctx context.Context, query string) (context.Context, error) {
				if fillsActive(query, "2026-09") {
					deleted = true
					retention(1)
				}
				return ctx, nil
			}))
			if err != nil || !deleted {
				u.t.Fatalf("BackfillActive = %v, with the events deleted: %t", err, deleted)
			}
		},
		"after a run that was cut off": func(u upgrade, retention func(int)) {
			u.migrate(25)
			cutOff := errors.New("cut off")
			if err := lastknown.BackfillActive(u.t.Context(), u.hooked(func(ctx context.Context, query string) (context.Context, error) {
				if fillsActive(query, "2026-10") {
					return nil, cutOff
				}
				return ctx, nil
			})); !errors.Is(err, cutOff) {
				u.t.Fatalf("BackfillActive = %v, want %v", err, cutOff)
			}
			retention(1)
			u.migrate(26)
		},
	} {
		t.Run(when, func(t *testing.T) {
			u := before025(t)
			if err := u.insertAsBefore(t.Context(),
				did("visits-left", "page_view", "1", inOctober), did("visits-left", "page_view", "2", inNovember), did("visits-left", "payment_succeeded", "payment", later),
				did("no-visit-left", "page_view", "1", inOctober), did("no-visit-left", "payment_succeeded", "payment", later),
				did("two-visits-gone", "page_view", "1", inSeptember), did("two-visits-gone", "page_view", "2", inOctober), did("two-visits-gone", "payment_succeeded", "payment", later),
				did("all-left", "page_view", "1", inNovember), did("all-left", "payment_succeeded", "payment", later),
				did("never-came", "payment_succeeded", "payment", later),
				did("renewed", "checkout_step_completed", "1", inOctober), did("renewed", "subscription_renewed", "1", later), // by a server that keeps the session
				did("late-push", "page_view", "1", inOctober), did("late-push", "payment_succeeded", "payment", later),
				did("late-visit", "page_view", "1", inOctober), did("late-visit", "payment_succeeded", "payment", later),
				late(did("imported", "page_view", "1", inNovember)), late(did("imported", "payment_succeeded", "payment", later)),
			); err != nil {
				t.Fatal(err)
			}
			var rest map[string]seen
			upgradeWith(u, func(sync int) {
				u.exec(fmt.Sprintf("ALTER TABLE events DELETE WHERE occur_time < ? SETTINGS mutations_sync = %d", sync), inNovember.AddDate(0, 0, -4))
				if err := u.insertAsBefore(t.Context(), late(did("late-push", "notification_received", "push", inSeptember)),
					late(did("late-visit", "page_view", "2", inSeptember))); err != nil {
					t.Fatal(err)
				}
				rest = u.people()
			})
			u.wantActivities("in the end", map[string]activity{
				"visits-left":     {Active: inNovember, Passive: later, Sessions: 3},
				"no-visit-left":   {Active: later, Passive: later, Sessions: 2},
				"two-visits-gone": {Active: later, Passive: later, Sessions: 3},
				"all-left":        {Active: inNovember, Passive: later, Sessions: 1},
				"never-came":      {Passive: later},
				"renewed":         {Active: later, Passive: later, Sessions: 1},
				"late-push":       {Active: later, Passive: later, Sessions: 3},
				"late-visit":      {Active: later, Passive: later, Sessions: 3},
				"imported":        {Active: inNovember, Passive: later, Sessions: 1},
			}, rest)
		})
	}
}

// TestActiveBackfillWaitsForInserts keeps two inserts open. The first picked the view from before migration 025, so its
// row counts the payment as a visit, and the backfill has to begin after it. The second begins while the backfill
// empties what it is about to fill in, which can take its row before its events are there to read.
func TestActiveBackfillWaitsForInserts(t *testing.T) {
	u := before025(t)
	defer lastknown.SetInsertWait(30 * time.Second)()
	open := func(ctx context.Context, who string) (func() error, error) {
		batch, err := u.Conn.PrepareBatch(ctx, "INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time)")
		if err != nil {
			return nil, err
		}
		for _, e := range []testutil.Event{did(who, "page_view", "1", inOctober), did(who, "payment_succeeded", "payment", inNovember)} {
			if err := batch.Append(e.EventID, e.ProjectID, e.DistinctID, e.Kind, e.SessionID, e.OccurTime); err != nil {
				return nil, err
			}
		}
		return batch.Send, nil
	}
	if err := u.insertAsBefore(t.Context(), did("visitor", "page_view", "1", inOctober), did("visitor", "payment_succeeded", "payment", inNovember)); err != nil {
		t.Fatal(err)
	}
	first, err := open(t.Context(), "first")
	if err != nil {
		t.Fatal(err)
	}
	u.migrate(25)

	ended := make(chan error, 2)
	var firstEnds, secondEnds atomic.Bool
	go func() {
		time.Sleep(700 * time.Millisecond)
		firstEnds.Store(true)
		ended <- first()
	}()
	emptied, filled := false, false
	db := u.hooked(func(ctx context.Context, query string) (context.Context, error) {
		switch {
		case strings.HasPrefix(query, "ALTER TABLE") && !emptied:
			emptied = true
			if !firstEnds.Load() {
				t.Error("the backfill began before the insert through the old view had ended")
			}
			second, err := open(t.Context(), "second")
			if err != nil {
				return nil, err
			}
			go func() {
				time.Sleep(1500 * time.Millisecond)
				secondEnds.Store(true)
				ended <- second()
			}()
		case strings.HasPrefix(query, fill) && emptied && !filled:
			filled = true
			if !secondEnds.Load() {
				t.Error("the backfill read the events before an insert from the time of its emptying had ended")
			}
		}
		return ctx, nil
	})
	if err := lastknown.BackfillActive(t.Context(), db); err != nil {
		t.Fatalf("BackfillActive: %v", err)
	}
	if !emptied || !filled {
		t.Fatalf("emptied %t, filled %t, want both", emptied, filled)
	}
	for range 2 {
		if err := <-ended; err != nil {
			t.Fatalf("an insert: %v", err)
		}
	}
	paid := activity{Active: inOctober, Passive: inNovember, Sessions: 1}
	if diff := cmp.Diff(map[string]activity{"visitor": paid, "first": paid, "second": paid}, u.activities("states")); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

// TestActiveBackfillBesideHalfAnInsert sends each of two people a push: the first as the backfill empties what it is about
// to fill in, the second as it looks for whom events can't tell. Their row is in the table by then while the event can't
// be read, as it can be during an insert. So they have fewer sessions in events than in the table, though nothing of them
// was deleted, and their payment still isn't something they did.
func TestActiveBackfillBesideHalfAnInsert(t *testing.T) {
	u := before025(t)
	if err := u.insertAsBefore(t.Context(), did("first", "page_view", "1", inOctober), did("first", "payment_succeeded", "payment", inNovember),
		did("second", "page_view", "1", inOctober), did("second", "payment_succeeded", "payment", inNovember)); err != nil {
		t.Fatal(err)
	}
	u.migrate(25)
	pushed := inNovember.AddDate(0, 0, 9)
	push := func(who string) error {
		e := did(who, "notification_received", "push", pushed)
		if err := u.insertAsBefore(t.Context(), e); err != nil {
			return err
		}
		return u.Conn.Exec(t.Context(), "ALTER TABLE events DELETE WHERE event_id = ? SETTINGS mutations_sync = 1", e.EventID)
	}
	step := 0
	db := u.hooked(func(ctx context.Context, query string) (context.Context, error) {
		switch {
		case step == 0 && strings.HasPrefix(query, "ALTER TABLE"):
			step++
			return ctx, push("first")
		case step == 1 && fillsActive(query, "2026-11"):
			step++
		case step == 2 && strings.HasPrefix(query, fill):
			step++
			return ctx, push("second")
		}
		return ctx, nil
	})
	if err := lastknown.BackfillActive(t.Context(), db); err != nil {
		t.Fatalf("BackfillActive: %v", err)
	}
	if step != 3 {
		t.Fatalf("%d of 3 steps came", step)
	}
	want := activity{Active: inOctober, Passive: pushed, Sessions: 1}
	if diff := cmp.Diff(map[string]activity{"first": want, "second": want}, u.activities("states")); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

// TestActiveBackfillStartsOver cuts the backfill off in its second month, and has one fail whose change to the table
// ClickHouse can't carry out. That one may not stay behind, since the deletes of erasure would wait for it. The next
// run makes up for both.
func TestActiveBackfillStartsOver(t *testing.T) {
	u := before025(t)
	if err := u.insertAsBefore(t.Context(), did("visitor", "page_view", "1", inOctober), did("visitor", "page_view", "2", inNovember),
		did("visitor", "payment_succeeded", "payment", inNovember.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	u.migrate(25)

	cutOff := errors.New("cut off")
	err := lastknown.BackfillActive(t.Context(), u.hooked(func(ctx context.Context, query string) (context.Context, error) {
		if fillsActive(query, "2026-11") {
			return nil, cutOff
		}
		return ctx, nil
	}))
	if !errors.Is(err, cutOff) {
		t.Fatalf("BackfillActive = %v, want %v", err, cutOff)
	}
	if got, want := u.activities("states")["visitor"], (activity{Active: inOctober, Passive: inNovember.Add(time.Hour), Sessions: 1}); got != want {
		t.Errorf("cut off after October, visitor is %v, want %v", got, want)
	}

	restore := lastknown.SetEmptyTimeout(time.Second)
	u.exec("SYSTEM STOP MERGES distinct_id_activity_states")
	err = lastknown.BackfillActive(t.Context(), u.db)
	u.exec("SYSTEM START MERGES distinct_id_activity_states")
	restore()
	if err == nil {
		t.Fatal("BackfillActive went on without its change to the table")
	}
	if n := u.number("SELECT count() FROM system.mutations WHERE database = currentDatabase() AND table = 'distinct_id_activity_states' AND NOT is_done"); n != 0 {
		t.Errorf("%d changes of the failed run still wait", n)
	}

	u.migrate(26)
	if diff := cmp.Diff(u.activities("events"), u.activities("states")); diff != "" {
		t.Errorf("after the next run (-events +states):\n%s", diff)
	}
}

// TestActiveBackfillTakesBackWhatItWroteForTheErased erases two people as the backfill is about to write their passive
// events, and two as it is about to write the active ones. One of each came back after that and keeps what came since,
// but nothing from before. The last one is erased as it is about to keep what the table said of whom events can't tell.
func TestActiveBackfillTakesBackWhatItWroteForTheErased(t *testing.T) {
	for _, merged := range []bool{false, true} {
		t.Run(fmt.Sprintf("merged=%t", merged), func(t *testing.T) {
			u := before025(t)
			var before []testutil.Event
			for _, who := range []string{"erased", "came-back", "erased-later", "paid-since", "erased-last", "stays"} {
				before = append(before, did(who, "page_view", "1", inOctober), did(who, "payment_succeeded", "payment", inNovember))
			}
			if err := u.insertAsBefore(t.Context(), before...); err != nil {
				t.Fatal(err)
			}
			u.migrate(25)
			back, paid := inNovember.AddDate(0, 0, 9), activity{Active: inOctober, Passive: inNovember, Sessions: 1}
			step := 0
			db := u.hooked(func(ctx context.Context, query string) (context.Context, error) {
				switch {
				case step == 0 && fills(query, "2026-11"):
					step++
					u.holdDeletes()
					u.erase("erased")
					u.erase("came-back")
					return ctx, u.insertAsBefore(t.Context(), did("came-back", "page_view", "2", back))
				case step == 1 && strings.HasPrefix(query, "ALTER TABLE"):
					step++
					u.exec("SYSTEM START MERGES distinct_id_activity_states")
				case step == 2 && fillsActive(query, "2026-10"):
					step++
					u.holdDeletes()
					u.erase("erased-later")
					u.erase("paid-since")
					return ctx, u.insertAsBefore(t.Context(), did("paid-since", "payment_succeeded", "payment 2", back))
				case step == 3 && fillsActive(query, "2026-11"):
					step++
				case step == 4 && strings.HasPrefix(query, fill):
					step++
					u.erase("erased-last")
					u.exec("ALTER TABLE events DELETE WHERE distinct_id = 'erased-last' SETTINGS mutations_sync = 0")
				case step == 5 && !strings.HasPrefix(query, fill):
					step++
					written := map[string]activity{
						"erased": paid, "came-back": {Active: back, Passive: inNovember, Sessions: 2},
						"erased-later": paid, "paid-since": {Active: inOctober, Passive: back, Sessions: 1}, "stays": paid,
						"erased-last": {Active: inNovember, Passive: inNovember, Sessions: 2},
					}
					if diff := cmp.Diff(written, u.activities("states")); diff != "" {
						t.Fatalf("the backfill wrote something else for the erased, so this proves nothing (-want +got):\n%s", diff)
					}
					if merged {
						u.settle()
						u.exec("OPTIMIZE TABLE distinct_id_activity_states FINAL")
					}
				}
				return ctx, nil
			})
			if err := lastknown.BackfillActive(t.Context(), db); err != nil {
				t.Fatalf("BackfillActive: %v", err)
			}
			if step != 6 {
				t.Fatalf("%d of 6 steps came", step)
			}
			u.settle()
			want := map[string]activity{
				"came-back":  {Active: back, Sessions: 1},
				"paid-since": {Active: back, Sessions: 1}, // until their next event
				"stays":      paid,
			}
			if diff := cmp.Diff(want, u.activities("states")); diff != "" {
				t.Errorf("once the deletes are done (-want +got):\n%s", diff)
			}
		})
	}
}

// TestActiveBackfillRunsBesideAWaitingRewrite upgrades from before migration 020 in one go, so that its rewrite of every
// event still waits as the backfill reads them.
func TestActiveBackfillRunsBesideAWaitingRewrite(t *testing.T) {
	u := databaseAt(t, testutil.SetupClickHouse, 19)
	u.exec("ALTER TABLE events DROP COLUMN passive")
	if err := u.insertAsBefore(t.Context(), did("visitor", "page_view", "1", inOctober), did("visitor", "payment_succeeded", "payment", inNovember),
		did("being-erased", "page_view", "1", inOctober), did("being-erased", "payment_succeeded", "payment", inNovember)); err != nil {
		t.Fatal(err)
	}
	u.holdEvents()
	u.migrate(20)
	u.exec("ALTER TABLE events DELETE WHERE distinct_id = 'being-erased' SETTINGS mutations_sync = 0")
	for _, version := range []int64{21, 22, 23, 24, 25, 26} {
		u.migrate(version)
	}
	if n := u.number("SELECT count() FROM system.mutations WHERE database = currentDatabase() AND table = 'events' AND NOT is_done"); n != 3 {
		t.Fatalf("%d changes wait on events, want the rewrite of two columns and the delete, or this proves nothing", n)
	}
	want := activity{Active: inOctober, Passive: inNovember, Sessions: 1}
	if got := u.activities("states")["visitor"]; got != want {
		t.Errorf("visitor is %v, want %v", got, want)
	}
}

// TestActiveUpgradeWhileEventsArrive runs both migrations, and the backfill once more, while a worker from before them
// writes. In the end everybody's row says what their events do.
func TestActiveUpgradeWhileEventsArrive(t *testing.T) {
	u := before025(t)
	const people = 11
	// Everybody has their first event before all this, or one could be on its way as the backfill looks for it.
	for i := range people {
		if err := u.insertAsBefore(t.Context(), did(fmt.Sprintf("person-%d", i), "page_view", "first", inOctober.Add(-time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	type result struct {
		inserts int
		err     error
	}
	started, done := make(chan struct{}), make(chan result, 1)
	go func() {
		n := 0
		for ; ctx.Err() == nil; n++ {
			var events []testutil.Event
			for i := range 4 {
				row := n*4 + i
				kind := "page_view"
				if (row*31)%7 < 3 {
					kind = "payment_succeeded"
				}
				// Later rows aren't always later events, and they are from two months.
				at := inOctober.Add(time.Duration((row*7919)%50021) * time.Minute)
				events = append(events, did(fmt.Sprintf("person-%d", row%people), kind, strconv.Itoa(row/40), at))
			}
			if err := u.insertAsBefore(context.WithoutCancel(ctx), events...); err != nil {
				done <- result{n, err}
				return
			}
			if n == 10 {
				close(started)
			}
			time.Sleep(5 * time.Millisecond)
		}
		done <- result{n, nil}
	}()
	select {
	case <-started:
	case r := <-done:
		t.Fatalf("write: %v", r.err)
	}
	u.migrate(25)
	time.Sleep(200 * time.Millisecond)
	u.migrate(26)
	time.Sleep(200 * time.Millisecond)
	if err := lastknown.BackfillActive(t.Context(), u.db); err != nil {
		t.Fatalf("a second run: %v", err)
	}
	stop()
	r := <-done
	if r.err != nil {
		t.Fatalf("write: %v", r.err)
	}
	t.Logf("%d inserts beside the migrations", r.inserts)
	want := u.activities("events")
	if len(want) != people {
		t.Fatalf("events of %d people, want %d", len(want), people)
	}
	if diff := cmp.Diff(want, u.activities("states")); diff != "" {
		t.Errorf("people against their events (-events +states):\n%s", diff)
	}
}
