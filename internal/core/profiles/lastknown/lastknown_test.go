package lastknown_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/pressly/goose/v3"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles/lastknown"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/pug-sh/pug/schema/clickhouse/migrations"
)

func TestMain(m *testing.M) { testutil.Main(m) }

const project = "proj-backfill"

// upgrade is a database on its way to migration 023.
type upgrade struct {
	*testutil.TestClickHouse
	t        *testing.T
	db       *sql.DB
	provider *goose.Provider
}

// before022 is a database as it was before migration 022, whose view keeps only
// what a person's latest event says.
func before022(t *testing.T) upgrade {
	t.Helper()
	return databaseAt(t, testutil.SetupClickHouse, 21)
}

// databaseAt is a database from setup whose last migration was version.
func databaseAt(t *testing.T, setup func(*testing.T) *testutil.TestClickHouse, version int64) upgrade {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := setup(t)
	db, err := sql.Open("clickhouse", ch.URL)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	provider, err := goose.NewProvider(goose.DialectClickHouse, db, os.DirFS("../../../../schema/clickhouse/migrations"),
		goose.WithGoMigrations(migrations.Go()...), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if _, err := provider.DownTo(t.Context(), version); err != nil {
		t.Fatalf("DownTo(%d): %v", version, err)
	}
	return upgrade{TestClickHouse: ch, t: t, db: db, provider: provider}
}

// migrate applies the next migration, which must be version.
func (u upgrade) migrate(version int64) {
	u.t.Helper()
	res, err := u.provider.UpByOne(u.t.Context())
	if err != nil {
		u.t.Fatalf("migration %d: %v", version, err)
	}
	if v := res.Source.Version; v != version {
		u.t.Fatalf("applied migration %d, want %d", v, version)
	}
}

func (u upgrade) exec(query string, args ...any) {
	u.t.Helper()
	if err := u.Conn.Exec(u.t.Context(), query, args...); err != nil {
		u.t.Fatalf("%v\n%s", err, query)
	}
}

// seen is what distinct_id_activity_states says of one person: what they show, and
// the counts that a backfill must leave alone.
type seen struct {
	Place, Client              string
	Events, Pageviews, Session uint64
	First, Last                time.Time
}

// people reads everybody in the project from distinct_id_activity_states.
func (u upgrade) people() map[string]seen {
	u.t.Helper()
	query, args, err := chq.NewQuery().Select(
		"s.distinct_id",
		"concatWithSeparator('/', "+chq.LastCountry.FromStates("s")+", "+chq.LastRegion.FromStates("s")+", "+chq.LastCity.FromStates("s")+")",
		"concatWithSeparator('/', "+chq.LastBrowser.FromStates("s")+", "+chq.LastBrowserVersion.FromStates("s")+", "+
			chq.LastOS.FromStates("s")+", "+chq.LastOSVersion.FromStates("s")+", "+chq.LastDevice.FromStates("s")+")",
		"countMerge(s.total_events_state)", "sumMerge(s.pageviews_state)", "uniqMerge(s.sessions_state)",
		"minMerge(s.first_seen_state)", "maxMerge(s.last_seen_state)",
	).From("distinct_id_activity_states s").Where(chq.Eq("s.project_id", project)).GroupBy("s.distinct_id").Build()
	if err != nil {
		u.t.Fatalf("build: %v", err)
	}
	rows, err := u.Conn.Query(u.t.Context(), query, args...)
	if err != nil {
		u.t.Fatalf("read people: %v", err)
	}
	defer func() { _ = rows.Close() }()
	got := map[string]seen{}
	for rows.Next() {
		var id string
		var p seen
		if err := rows.Scan(&id, &p.Place, &p.Client, &p.Events, &p.Pageviews, &p.Session, &p.First, &p.Last); err != nil {
			u.t.Fatalf("scan a person: %v", err)
		}
		got[id] = p
	}
	if err := rows.Err(); err != nil {
		u.t.Fatalf("read people: %v", err)
	}
	return got
}

// place is what people show as their place, and only that.
func place(people map[string]seen) map[string]string {
	places := map[string]string{}
	for id, p := range people {
		places[id] = p.Place
	}
	return places
}

func event(distinctID string, at time.Time, auto map[string]string) testutil.Event {
	return testutil.Event{
		EventID: uuid.NewString(), ProjectID: project, DistinctID: distinctID, Kind: "page_view",
		SessionID: uuid.NewString(), Auto: auto, OccurTime: at,
	}
}

var (
	inIndia = map[string]string{"$country": "IN", "$region": "Kerala", "$city": "Kochi"}
	inPeru  = map[string]string{"$country": "PE", "$city": "Lima"}
	onPhone = map[string]string{"$os": "iOS", "$osVersion": "18", "$device": "iPhone"}
)

// TestBackfillRepairsPeopleTheOldViewWrote upgrades a database whose people visited
// before migration 022, some with an event from a server after their visit. Their
// place and client come back, whatever month they are from, and nothing else of
// them changes. A second run changes nothing at all.
func TestBackfillRepairsPeopleTheOldViewWrote(t *testing.T) {
	u := before022(t)
	october, november := time.Date(2026, 10, 31, 23, 59, 59, 999e6, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	insert := func(events ...testutil.Event) {
		t.Helper()
		testutil.InsertEvents(t.Context(), t, u.Conn, events...)
	}
	bot := map[string]string{"$bot": "true", "$bot_reason": "user_agent", "$country": "US"}
	insert(
		event("visitor", october, inIndia), event("visitor", november.AddDate(0, 0, 9), nil),
		event("two-months", october.AddDate(0, 0, -9), inIndia), event("two-months", november, onPhone),
		event("moved", october.AddDate(0, 0, -20), inIndia), event("moved", october, inPeru),
		event("back-later", october, inIndia),
		event("server-only", november, nil),
		event("human-and-bot", october, inPeru), event("human-and-bot", november, bot),
		// The first and the last times that ClickHouse's driver stores.
		event("wrong-clock", time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC), inIndia),
		event("wrong-clock", time.Date(2262, 4, 11, 0, 0, 0, 0, time.UTC), onPhone),
		event("gone", october, inIndia),
		event("cookieless-1", october, inIndia),
	)
	// Somebody whose row a retention run deleted, while an event of theirs stayed.
	u.exec("ALTER TABLE distinct_id_activity_states DELETE WHERE distinct_id = 'gone' SETTINGS mutations_sync = 1")

	u.migrate(22)
	before := u.people()
	if len(before) != 7 {
		t.Fatalf("%d people before the backfill, want 7: %v", len(before), before)
	}
	for id, p := range before {
		if p.Place != "//" || p.Client != "////" {
			t.Errorf("%s has %s and %s before the backfill, so it proves nothing", id, p.Place, p.Client)
		}
	}
	// This one goes through the new view.
	insert(event("back-later", november.AddDate(0, 0, 9), inPeru))

	want := u.people()
	for id, known := range map[string][2]string{
		"visitor":     {"IN/Kerala/Kochi", "////"},
		"two-months":  {"IN/Kerala/Kochi", "//iOS/18/iPhone"},
		"moved":       {"PE//Lima", "////"},
		"back-later":  {"PE//Lima", "////"},
		"server-only": {"//", "////"},
		// Its bot events are a row of their own, which this read adds to the other.
		"human-and-bot": {"US//", "////"},
		"wrong-clock":   {"IN/Kerala/Kochi", "//iOS/18/iPhone"},
	} {
		p := want[id]
		p.Place, p.Client = known[0], known[1]
		want[id] = p
	}
	u.migrate(23)
	if diff := cmp.Diff(want, u.people()); diff != "" {
		t.Errorf("after migration 023 (-want +got):\n%s", diff)
	}
	var human string
	if err := u.Conn.QueryRow(t.Context(), "SELECT "+chq.LastCountry.FromStates("")+
		" FROM distinct_id_activity_states WHERE distinct_id = 'human-and-bot' AND bot = 0").Scan(&human); err != nil {
		t.Fatalf("read the human events' row: %v", err)
	}
	if human != "PE" {
		t.Errorf("without bots, human-and-bot is in %q, want PE", human)
	}

	if err := lastknown.Backfill(t.Context(), u.db); err != nil {
		t.Fatalf("a second Backfill: %v", err)
	}
	if diff := cmp.Diff(want, u.people()); diff != "" {
		t.Errorf("after a second backfill (-want +got):\n%s", diff)
	}
	u.exec("OPTIMIZE TABLE distinct_id_activity_states FINAL")
	if diff := cmp.Diff(want, u.people()); diff != "" {
		t.Errorf("once the rows are merged (-want +got):\n%s", diff)
	}
}

// TestBackfillInAnotherTimeZone runs on a server in Asia/Kolkata, where the last
// hours of October in UTC are November already. The backfill goes by UTC months, so
// it has to find October by the only events that are from it.
func TestBackfillInAnotherTimeZone(t *testing.T) {
	u := databaseAt(t, testutil.SetupClickHouseIST, 21)
	october := time.Date(2026, 10, 31, 20, 0, 0, 0, time.UTC)
	testutil.InsertEvents(t.Context(), t, u.Conn,
		event("october", october, inIndia), event("october", october.Add(time.Hour), nil),
		event("november", october.AddDate(0, 0, 9), inPeru),
		// The end of November in UTC, which is December there.
		event("december", october.AddDate(0, 1, -1), inIndia),
	)
	u.migrate(22)
	u.migrate(23)
	want := map[string]string{"october": "IN/Kerala/Kochi", "november": "PE//Lima", "december": "IN/Kerala/Kochi"}
	if diff := cmp.Diff(want, place(u.people())); diff != "" {
		t.Errorf("places after the upgrade (-want +got):\n%s", diff)
	}
}

// TestBackfillRunsBesideAWaitingRewrite upgrades from before migration 020, which
// queues a rewrite of every event for its two new columns. The backfill reads events
// with the deletes that wait on them applied. The rewrite waits there too, and must
// neither stop it nor hide a delete queued behind it.
func TestBackfillRunsBesideAWaitingRewrite(t *testing.T) {
	u := databaseAt(t, testutil.SetupClickHouse, 19)
	at := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	testutil.InsertEvents(t.Context(), t, u.Conn,
		event("visitor", at, inIndia), event("visitor", at.AddDate(0, 0, 1), nil),
		event("being-erased", at, inPeru),
	)
	u.exec("SYSTEM STOP MERGES events")
	t.Cleanup(func() {
		_ = u.Conn.Exec(context.Background(), "SYSTEM START MERGES events")
	})
	u.migrate(20)
	u.exec("ALTER TABLE events DELETE WHERE distinct_id = 'being-erased' SETTINGS mutations_sync = 0")
	u.migrate(21)
	u.migrate(22)
	u.migrate(23)

	// The rewrite is a row for each of its columns.
	var rewrites, deletes uint64
	if err := u.Conn.QueryRow(t.Context(), "SELECT countIf(position(command, 'MATERIALIZE COLUMN') > 0), countIf(position(command, 'DELETE WHERE') > 0)"+
		" FROM system.mutations WHERE database = currentDatabase() AND table = 'events' AND NOT is_done").Scan(&rewrites, &deletes); err != nil {
		t.Fatalf("count what waits on events: %v", err)
	}
	if rewrites != 2 || deletes != 1 {
		t.Fatalf("%d columns and %d deletes wait on events, want 2 and 1, or this proves nothing", rewrites, deletes)
	}
	want := map[string]string{"visitor": "IN/Kerala/Kochi", "being-erased": "//"}
	if diff := cmp.Diff(want, place(u.people())); diff != "" {
		t.Errorf("places after the upgrade (-want +got):\n%s", diff)
	}
}

// openInsert starts an insert of one event, which is under way until send. It
// picked the view it writes to when it started.
func (u upgrade) openInsert(ctx context.Context, distinctID, country string) (send func() error, err error) {
	batch, err := u.Conn.PrepareBatch(ctx, "INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, country)")
	if err != nil {
		return nil, fmt.Errorf("prepare: %w", err)
	}
	u.t.Cleanup(func() { _ = batch.Abort() })
	if err := batch.Append(uuid.New(), project, distinctID, "page_view", uuid.New(), time.Now().Add(-time.Hour), country); err != nil {
		return nil, fmt.Errorf("append: %w", err)
	}
	return batch.Send, nil
}

// TestBackfillWaitsForInsertsUnderWay keeps an insert open while the view changes.
// It writes its row through the old view, and its event isn't there to read until it
// ends, so a backfill that doesn't wait for it leaves that person without a place.
// One that starts later writes through the new view, and nothing waits for it.
func TestBackfillWaitsForInsertsUnderWay(t *testing.T) {
	u := before022(t)
	defer lastknown.SetInsertWait(30 * time.Second)()
	send, err := u.openInsert(t.Context(), "under-way", "IN")
	if err != nil {
		t.Fatal(err)
	}
	u.migrate(22)

	ended := make(chan error, 1)
	go func() {
		time.Sleep(time.Second)
		if _, err := u.openInsert(t.Context(), "later", "PE"); err != nil {
			ended <- err
			return
		}
		time.Sleep(500 * time.Millisecond)
		ended <- send()
	}()
	start := time.Now()
	u.migrate(23)
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("migration 023 took %s, so it waited for the insert that started later", took)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("the inserts: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the insert never ended")
	}
	if diff := cmp.Diff(map[string]string{"under-way": "IN//"}, place(u.people())); diff != "" {
		t.Errorf("places (-want +got):\n%s", diff)
	}
}

// TestBackfillWaitsOnlySoLong runs the backfill beside an insert that doesn't end,
// and without the right to see which inserts run. It goes on after its wait both
// times, and not before.
func TestBackfillWaitsOnlySoLong(t *testing.T) {
	u := before022(t)
	testutil.InsertEvents(t.Context(), t, u.Conn, event("visitor", time.Now().Add(-time.Hour), inPeru))
	u.migrate(22)
	const wait = 1200 * time.Millisecond
	defer lastknown.SetInsertWait(wait)()

	backfill := func(ctx context.Context, t *testing.T) {
		t.Helper()
		start := time.Now()
		if err := lastknown.Backfill(ctx, u.db); err != nil {
			t.Fatalf("Backfill: %v", err)
		}
		if took := time.Since(start); took < wait || took > wait+20*time.Second {
			t.Errorf("Backfill took %s, want a wait of %s", took, wait)
		}
		if diff := cmp.Diff(map[string]string{"visitor": "PE//Lima"}, place(u.people())); diff != "" {
			t.Errorf("places (-want +got):\n%s", diff)
		}
	}

	t.Run("an insert that doesn't end", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if _, err := u.openInsert(ctx, "never-ends", "IN"); err != nil {
			t.Fatal(err)
		}
		backfill(t.Context(), t)
	})
	t.Run("no right to see the inserts", func(t *testing.T) {
		u.exec("TRUNCATE TABLE distinct_id_activity_states SYNC")
		u.exec("INSERT INTO distinct_id_activity_states (project_id, distinct_id, bot) VALUES (?, 'visitor', 0)", project)
		backfill(clickhouse.Context(t.Context(), clickhouse.WithSettings(clickhouse.Settings{
			"additional_table_filters": "{'system.processes': 'throwIf(1, \\'no grant\\') = 0'}",
		})), t)
	})
}

// TestUpgradeWhileEventsArrive runs both migrations, and the backfill once more,
// while events keep coming in. In the end everybody shows what their events say,
// counted once each, whichever of the two views took them and however often the
// backfill read them.
func TestUpgradeWhileEventsArrive(t *testing.T) {
	u := before022(t)
	const people = 11
	// A year of its own per writer keeps every time apart, so no two events of a person tie.
	write := func(ctx context.Context, writer, n int) error {
		base := time.Date(2024+writer, 3, 1, 0, 0, 0, 0, time.UTC)
		batch, err := u.Conn.PrepareBatch(ctx, "INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, country, city, browser, os)")
		if err != nil {
			return err
		}
		for i := range 4 {
			row := n*4 + i
			var country, city, browser, os string
			switch row % 3 {
			case 0:
				country, city = fmt.Sprintf("country-%d", row), fmt.Sprintf("city-%d", row)
			case 1:
				browser, os = fmt.Sprintf("browser-%d", row), fmt.Sprintf("os-%d", row)
			}
			// Later rows aren't always later events.
			at := base.Add(time.Duration((row*7919)%100003) * time.Minute)
			if err := batch.Append(uuid.New(), project, fmt.Sprintf("person-%d", row%people), "page_view", uuid.New(), at, country, city, browser, os); err != nil {
				return err
			}
		}
		return batch.Send()
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	const writers = 2
	wrote, failed := make(chan int, writers), make(chan error, writers)
	started := make(chan struct{}, writers)
	for w := range writers {
		go func() {
			n := 0
			for ; ctx.Err() == nil; n++ {
				if err := write(context.WithoutCancel(ctx), w, n); err != nil {
					failed <- err
					break
				}
				if n == 5 {
					started <- struct{}{}
				}
				time.Sleep(5 * time.Millisecond)
			}
			wrote <- n
		}()
	}
	for range writers {
		select {
		case <-started:
		case err := <-failed:
			t.Fatalf("write: %v", err)
		}
	}
	u.migrate(22)
	time.Sleep(300 * time.Millisecond)
	u.migrate(23)
	time.Sleep(300 * time.Millisecond)
	if err := lastknown.Backfill(t.Context(), u.db); err != nil {
		t.Fatalf("a second Backfill: %v", err)
	}
	stop()
	total := 0
	for range writers {
		total += <-wrote
	}
	select {
	case err := <-failed:
		t.Fatalf("write: %v", err)
	default:
	}
	t.Logf("%d inserts beside the migrations", total)

	query, args, err := chq.NewQuery().Select(
		"distinct_id",
		"concatWithSeparator('/', "+chq.LastCountry.FromEvents()+", "+chq.LastRegion.FromEvents()+", "+chq.LastCity.FromEvents()+")",
		"concatWithSeparator('/', "+chq.LastBrowser.FromEvents()+", "+chq.LastBrowserVersion.FromEvents()+", "+
			chq.LastOS.FromEvents()+", "+chq.LastOSVersion.FromEvents()+", "+chq.LastDevice.FromEvents()+")",
		"count()", "countIf(kind = 'page_view')", "uniq(session_id)", "min(occur_time)", "max(occur_time)",
	).From("events").Where(chq.Eq("project_id", project)).GroupBy("distinct_id").Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	rows, err := u.Conn.Query(t.Context(), query, args...)
	if err != nil {
		t.Fatalf("read the events: %v", err)
	}
	defer func() { _ = rows.Close() }()
	want := map[string]seen{}
	for rows.Next() {
		var id string
		var p seen
		if err := rows.Scan(&id, &p.Place, &p.Client, &p.Events, &p.Pageviews, &p.Session, &p.First, &p.Last); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if p.Place == "//" || p.Client == "////" {
			t.Fatalf("the events say %s and %s of %s, which proves little", p.Place, p.Client, id)
		}
		want[id] = p
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the events: %v", err)
	}
	if len(want) != people {
		t.Fatalf("events of %d people, want %d", len(want), people)
	}
	if diff := cmp.Diff(want, u.people()); diff != "" {
		t.Errorf("people against their events (-events +states):\n%s", diff)
	}
}

// TestBackfillRepeatsOnlyRecentErasures queues two deletes with erasure's marker, one
// before migration 022 and one after it, and runs the backfill with a margin that
// leaves out the first and with one that takes it in. Repeating an old one would
// delete somebody who has come back since their erasure. A run sends each delete
// once, however many copies the runs before it left.
func TestBackfillRepeatsOnlyRecentErasures(t *testing.T) {
	u := before022(t)
	erase := func(person string) {
		t.Helper()
		u.exec("ALTER TABLE distinct_id_activity_states DELETE WHERE distinct_id = '" + person + "' AND 'erasure:" + person + ":0' != ''")
	}
	copies := func() map[string]uint64 {
		t.Helper()
		n := map[string]uint64{}
		for _, person := range []string{"before", "after"} {
			var c uint64
			if err := u.Conn.QueryRow(t.Context(), "SELECT count() FROM system.mutations WHERE database = currentDatabase()"+
				" AND table = 'distinct_id_activity_states' AND position(command, ?) > 0", "erasure:"+person+":").Scan(&c); err != nil {
				t.Fatalf("count %s's deletes: %v", person, err)
			}
			n[person] = c
		}
		return n
	}
	erase("before")
	// ClickHouse keeps both times in whole seconds.
	time.Sleep(1100 * time.Millisecond)
	u.migrate(22)
	erase("after")

	restore := lastknown.SetErasureMargin(0)
	defer restore()
	u.migrate(23)
	if diff := cmp.Diff(map[string]uint64{"before": 1, "after": 2}, copies()); diff != "" {
		t.Errorf("each person's deletes without a margin (-want +got):\n%s", diff)
	}
	restore()
	if err := lastknown.Backfill(t.Context(), u.db); err != nil {
		t.Fatalf("a second Backfill: %v", err)
	}
	if diff := cmp.Diff(map[string]uint64{"before": 2, "after": 3}, copies()); diff != "" {
		t.Errorf("each person's deletes after a run with the margin (-want +got):\n%s", diff)
	}
}
