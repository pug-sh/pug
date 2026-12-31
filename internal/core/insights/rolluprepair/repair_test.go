package rolluprepair_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/insights/rolluprepair"
	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// db is a test's ClickHouse, on a server in Kolkata, whose days aren't UTC's.
type db struct {
	*testutil.TestClickHouse
	t *testing.T
}

func setup(t *testing.T) db {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	d := db{testutil.SetupClickHouseIST(t), t}
	d.exec("SYSTEM STOP MERGES events") // both copies of an event stay until a test merges them
	return d
}

func (d db) exec(query string, args ...any) {
	d.t.Helper()
	if err := d.Conn.Exec(d.t.Context(), query, args...); err != nil {
		d.t.Fatalf("%s: %v", query, err)
	}
}

// with is a connection to the same database that sends settings along, each a name and a value, as a server's profile might.
func (d db) with(settings ...string) *chdep.Conn {
	d.t.Helper()
	u, err := url.Parse(d.URL)
	if err != nil {
		d.t.Fatal(err)
	}
	q := u.Query()
	for i := 0; i < len(settings); i += 2 {
		q.Set(settings[i], settings[i+1])
	}
	u.RawQuery = q.Encode()
	conn, err := chdep.NewWriterPool(d.t.Context(), &chdep.Config{URL: u.String()})
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// onBoth runs query, about a rollup and its time column, on both.
func (d db) onBoth(query string) {
	d.t.Helper()
	d.exec(fmt.Sprintf(query, "dashboard_event_rollup_30m", "bucket"))
	d.exec(fmt.Sprintf(query, "dashboard_event_rollup_daily", "day"))
}

var both = []rolluprepair.Rollup{rolluprepair.HalfHours, rolluprepair.Days}

// long is long enough ago for an event to have settled.
const long = 10 * time.Minute

// event is an event of Acme's from country at occurred, which arrived ago. It has a value of its own in every dimension.
func event(occurred, country string, ago time.Duration) testutil.Event {
	at, err := time.Parse(time.RFC3339, occurred)
	if err != nil {
		panic(err)
	}
	auto := map[string]string{"$country": country}
	for _, name := range []string{
		"$region", "$city", "$os", "$browser", "$device", "$platform", "$utmSource", "$utmMedium", "$utmCampaign", "$pathname",
		"$hostname", "$referrerDomain", "$channel", "$locale", "$screenSize", "$utmTerm", "$utmContent", "$browserVersion", "$osVersion",
	} {
		auto[name] = "a " + name[1:]
	}
	id := uuid.NewString()
	return testutil.Event{
		EventID: id, ProjectID: "acme", DistinctID: "user-" + id[:8], Kind: "purchase", SessionID: uuid.NewString(),
		Auto: auto, OccurTime: at, InsertTime: time.Now().Add(-ago),
	}
}

func (d db) send(events ...testutil.Event) {
	d.t.Helper()
	testutil.InsertEvents(d.t.Context(), d.t, d.Conn, events...)
}

// again returns events as they come a second time, a second after the first.
func again(events ...testutil.Event) []testutil.Event {
	copies := slices.Clone(events)
	for i := range copies {
		copies[i].InsertTime = copies[i].InsertTime.Add(time.Second)
	}
	return copies
}

// twice sends events and then sends them again.
func (d db) twice(events ...testutil.Event) {
	d.t.Helper()
	d.send(events...)
	d.send(again(events...)...)
}

// off counts the values of a rollup whose count isn't that of events, and those that miss a visitor. It asks events for each
// dimension by its column's name, as a chart with a filter does.
func (d db) off(r rolluprepair.Rollup) (counts, visitors uint64) {
	d.t.Helper()
	start, of := "bucket", "toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC')"
	if r == rolluprepair.Days {
		start, of = "day", "toDate(occur_time)"
	}
	const dims = `[('$__total__', ''), ('$country', country), ('$region', region), ('$city', city), ('$os', os), ('$browser', browser),
		('$device', device), ('$platform', platform), ('$utmSource', utm_source), ('$utmMedium', utm_medium), ('$utmCampaign', utm_campaign),
		('$pathname', pathname), ('$hostname', hostname), ('$referrerDomain', referrer_domain), ('$channel', channel), ('$locale', locale),
		('$screenSize', screen_size), ('$utmTerm', utm_term), ('$utmContent', utm_content), ('$browserVersion', browser_version),
		('$osVersion', os_version)]`
	keys := "project_id, start, kind, dim_name, dim_value, cookieless, bot"
	if err := d.Conn.QueryRow(d.t.Context(), `SELECT countIf(s != c), countIf(v > cv) FROM (
		SELECT `+keys+`, sum(stored) AS s, sum(counted) AS c, uniqMerge(visitors) AS v, uniqMerge(counted_visitors) AS cv FROM (
			SELECT project_id, toUnixTimestamp(toDateTime(`+of+`)) AS start, kind, dim.1 AS dim_name, dim.2 AS dim_value,
				toUInt8(startsWith(distinct_id, 'cookieless-')) AS cookieless, toUInt8(bot) AS bot,
				toInt64(count()) AS stored, toInt64(0) AS counted,
				uniqState(distinct_id) AS visitors, arrayReduce('uniqState', emptyArrayString()) AS counted_visitors
			FROM events FINAL ARRAY JOIN `+dims+` AS dim GROUP BY `+keys+`
			UNION ALL
			SELECT project_id, toUnixTimestamp(toDateTime(`+start+`)) AS start, kind, dim_name, dim_value, cookieless, bot,
				toInt64(0), sum(toInt64(cnt) + correction), arrayReduce('uniqState', emptyArrayString()), uniqMergeState(uniq_state)
			FROM `+r.Table+` GROUP BY `+keys+`
		) GROUP BY `+keys+`)`).Scan(&counts, &visitors); err != nil {
		d.t.Fatalf("compare %s with events: %v", r.Table, err)
	}
	return counts, visitors
}

// checkRight fails unless a rollup counts as events does.
func (d db) checkRight(r rolluprepair.Rollup) {
	d.t.Helper()
	if counts, visitors := d.off(r); counts != 0 || visitors != 0 {
		d.t.Errorf("%s: %d counts are off, and %d values miss a visitor", r.Table, counts, visitors)
	}
}

// repair corrects what Find finds of scope, and returns that.
func (d db) repair(r rolluprepair.Rollup, scope rolluprepair.Scope) []rolluprepair.Group {
	d.t.Helper()
	repairer := rolluprepair.New(d.Conn)
	groups, err := repairer.Find(d.t.Context(), r, scope)
	if err != nil {
		d.t.Fatalf("Find: %v", err)
	}
	if err := repairer.Correct(d.t.Context(), r, groups); err != nil {
		d.t.Fatalf("Correct: %v", err)
	}
	return groups
}

func day(s string) time.Time {
	at, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return at
}

// december is a scope of every project's events in it.
var december = rolluprepair.Scope{From: day("2026-12-01"), To: day("2027-01-01")}

// The steps of issue 467: five events arrive, and then the same five in reverse order.
func TestIntegration_RepairCountsAnEventSentTwiceOnce(t *testing.T) {
	d := setup(t)
	var events []testutil.Event
	for i := range 5 {
		events = append(events, event(fmt.Sprintf("2026-12-09T20:05:0%dZ", i), "DE", long))
	}
	d.send(events...)
	slices.Reverse(events)
	d.send(again(events...)...)

	for r, start := range map[rolluprepair.Rollup]time.Time{
		rolluprepair.HalfHours: day("2026-12-09").Add(20 * time.Hour),
		rolluprepair.Days:      day("2026-12-10"), // in Kolkata
	} {
		want := []rolluprepair.Group{{ProjectID: "acme", Kind: "purchase", Start: start, Stored: 5, Counted: 10}}
		if got := d.repair(r, december); !slices.Equal(got, want) {
			t.Errorf("%s: found %v, want %v", r.Table, got, want)
		}
		d.checkRight(r)
		if got := d.repair(r, december); len(got) != 0 {
			t.Errorf("%s: found %v after the repair", r.Table, got)
		}
	}
}

// What can be wrong with a half hour, each with nothing else wrong.
func TestIntegration_RepairLeavesNothingOff(t *testing.T) {
	const at = "2026-12-09T10:05:00Z"
	for name, disturb := range map[string]func(d db){
		"copies that ClickHouse merged away": func(d db) {
			d.twice(event(at, "DE", long), event(at, "FR", long))
			d.exec("SYSTEM START MERGES events")
			d.exec("OPTIMIZE TABLE events FINAL")
		},
		"a copy from another country": func(d db) {
			e := event(at, "DE", long)
			d.send(e)
			e.Auto = map[string]string{"$country": "FR"}
			d.send(again(e)...)
		},
		"events that the views missed": func(d db) {
			d.send(event(at, "DE", long), event(at, "FR", long))
			d.onBoth("TRUNCATE TABLE %[1]s")
			d.send(event(at, "DE", long))
		},
		"a copy and a missed event that cancel out": func(d db) {
			d.send(event(at, "FR", long))
			d.onBoth("TRUNCATE TABLE %[1]s")
			d.twice(event(at, "DE", long))
		},
		"a correction that was cut off after the total": func(d db) {
			d.twice(event(at, "DE", long))
			d.onBoth(`INSERT INTO %[1]s (project_id, %[2]s, kind, dim_name, dim_value, cookieless, bot, correction)
				SELECT project_id, %[2]s, kind, dim_name, dim_value, cookieless, bot, -1 FROM %[1]s
				WHERE dim_name = '$__total__' LIMIT 1`)
		},
		"a crawler's and a cookieless visitor's copies": func(d db) {
			crawler, visitor := event(at, "DE", long), event(at, "DE", long)
			crawler.Auto["$bot"], visitor.DistinctID = "true", "cookieless-1"
			d.twice(crawler, visitor)
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := setup(t)
			disturb(d)
			d.send(event("2026-12-09T11:05:00Z", "DE", long), event("2026-12-08T10:05:00Z", "DE", long)) // counted right
			for _, r := range both {
				if counts, _ := d.off(r); counts == 0 {
					t.Fatalf("%s: nothing is off before the repair", r.Table)
				}
				// The second half hour is on the first one's day.
				if groups := d.repair(r, december); len(groups) != 1 {
					t.Errorf("%s: found %v, want one", r.Table, groups)
				}
				d.checkRight(r)
			}
		})
	}
}

// An event that comes twice, and later twice again, needs the same correction twice. A table that drops an insert it has had
// before, as a replicated one does, must not take the second for the first.
func TestIntegration_RepairWritesTheSameCorrectionTwice(t *testing.T) {
	d := setup(t)
	d.onBoth("ALTER TABLE %[1]s MODIFY SETTING non_replicated_deduplication_window = 100")
	// ClickHouse then drops what a query inserts again, as it did by default before 26.1. It knows the rows again only in the same
	// order, which one thread keeps.
	dropping := db{&testutil.TestClickHouse{
		Conn: d.with("deduplicate_insert_select", "enable_even_for_bad_queries", "max_threads", "1"), URL: d.URL,
	}, t}
	e := event("2026-12-09T10:05:00Z", "DE", long)
	d.twice(e)
	for round := range 2 {
		for _, r := range both {
			if got := dropping.repair(r, december); len(got) != 1 {
				t.Errorf("round %d, %s: found %v, want one", round, r.Table, got)
			}
			d.checkRight(r)
		}
		e.InsertTime = e.InsertTime.Add(2 * time.Second)
		d.send(e)
	}
}

// Another repair can come between Find and Correct, and most values of a half hour are right anyway.
func TestIntegration_CorrectWritesOnlyWhatIsOff(t *testing.T) {
	d := setup(t)
	d.onBoth("SYSTEM STOP MERGES %[1]s")
	d.twice(event("2026-12-09T10:05:00Z", "DE", long))
	d.send(event("2026-12-09T10:06:00Z", "FR", long))
	for _, r := range both {
		rows := func() (n uint64) {
			if err := d.Conn.QueryRow(t.Context(), "SELECT count() FROM "+r.Table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		before := rows()
		groups := d.repair(r, december)
		if n := rows() - before; n != 21 { // each dimension's value of the copy, and not France
			t.Errorf("%s: the correction has %d rows, want 21", r.Table, n)
		}
		if err := rolluprepair.New(d.Conn).Correct(t.Context(), r, groups); err != nil {
			t.Fatal(err)
		}
		if n := rows() - before; n != 21 {
			t.Errorf("%s: a second correction wrote %d rows", r.Table, n-21)
		}
	}
}

// The driver gives up on a query after its read_timeout, five minutes unless set, if the context has no deadline.
func TestIntegration_RepairOutlastsTheDriversTimeout(t *testing.T) {
	d := setup(t)
	d.twice(event("2026-12-09T10:05:00Z", "DE", long))
	groups, err := rolluprepair.New(d.Conn).Find(t.Context(), rolluprepair.HalfHours, december)
	if err != nil {
		t.Fatal(err)
	}
	slow := rolluprepair.New(d.with("read_timeout", "1s", "sleep_after_receiving_query_ms", "1500"))
	var wg sync.WaitGroup
	for name, run := range map[string]func() error{
		"Find": func() error {
			_, err := slow.Find(t.Context(), rolluprepair.HalfHours, december)
			return err
		},
		"Losses": func() error {
			_, err := slow.Losses(t.Context(), rolluprepair.HalfHours, groups)
			return err
		},
		"Correct": func() error { return slow.Correct(t.Context(), rolluprepair.HalfHours, groups) },
	} {
		wg.Go(func() {
			if err := run(); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
	wg.Wait()
	if counts, _ := d.off(rolluprepair.HalfHours); counts != 0 {
		t.Errorf("%d values are still off", counts)
	}
}

// An insert reaches events before the rollups, so a value with a new event may be about to be counted.
func TestIntegration_RepairLeavesAValueWithANewEvent(t *testing.T) {
	d := setup(t)
	old, young := event("2026-12-09T10:05:00Z", "DE", long), event("2026-12-09T10:06:00Z", "FR", long)
	d.twice(old)
	d.send(young)
	young.InsertTime = time.Now()
	d.send(young)

	for _, r := range both {
		d.repair(r, december)
		for _, want := range []struct {
			name, value string
			n           int64
		}{
			{"$country", "DE", 1},
			{"$country", "FR", 2}, // as before, since one is new
			{"$__total__", "", 4}, // as before, since one is new
		} {
			var n int64
			if err := d.Conn.QueryRow(t.Context(), "SELECT sum(toInt64(cnt) + correction) FROM "+r.Table+" WHERE dim_name = ? AND dim_value = ?",
				want.name, want.value).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != want.n {
				t.Errorf("%s counts %d events of %s %q, want %d", r.Table, n, want.name, want.value, want.n)
			}
		}
	}
}

// Retention and a deleted project take events away. What is left of their counts isn't a repair's business.
func TestIntegration_RepairLeavesWhatHasNoEventsLeft(t *testing.T) {
	d := setup(t)
	d.send(event("2026-12-09T10:05:00Z", "DE", long))
	d.exec("TRUNCATE TABLE events")
	for _, r := range both {
		if got := d.repair(r, december); len(got) != 0 {
			t.Errorf("%s: found %v, whose events are gone", r.Table, got)
		}
		if counts, _ := d.off(r); counts != 21 {
			t.Errorf("%s: %d values are left, want all 21", r.Table, counts)
		}
	}
}

func TestIntegration_FindKeepsToItsScope(t *testing.T) {
	d := setup(t)
	d.twice(event("2026-12-09T10:05:00Z", "DE", long))
	other := event("2026-12-09T10:05:00Z", "DE", long)
	other.ProjectID = "globex"
	d.twice(other)
	signup := event("2026-12-09T10:05:00Z", "DE", long)
	signup.Kind = "signup"
	d.twice(signup)
	d.twice(event("2026-12-09T18:30:00Z", "DE", long))        // the 10th begins in Kolkata
	d.twice(event("2026-12-09T23:59:59.5Z", "DE", long))      // which ClickHouse 26.6 misses by a limit in whole seconds
	d.twice(event("2026-12-10T00:00:00Z", "DE", long))        // and in UTC
	d.twice(event("2026-12-12T10:05:00Z", "DE", 3*time.Hour)) // came long before the others

	purchases := rolluprepair.Scope{ProjectID: "acme", Kind: "purchase"}
	lately := purchases
	lately.Since = time.Now().Add(-time.Hour)
	ninth := purchases
	ninth.From, ninth.To = day("2026-12-09"), day("2026-12-10")
	latelyOnNinth := ninth
	latelyOnNinth.Since = lately.Since
	for name, c := range map[string]struct {
		scope           rolluprepair.Scope
		halfHours, days []string
	}{
		"everything": {rolluprepair.Scope{},
			[]string{"acme purchase 09 10:00", "acme signup 09 10:00", "globex purchase 09 10:00", "acme purchase 09 18:30", "acme purchase 09 23:30",
				"acme purchase 10 00:00", "acme purchase 12 10:00"},
			[]string{"acme purchase 09 00:00", "acme signup 09 00:00", "globex purchase 09 00:00", "acme purchase 10 00:00", "acme purchase 12 00:00"}},
		"a project": {rolluprepair.Scope{ProjectID: "globex"}, []string{"globex purchase 09 10:00"}, []string{"globex purchase 09 00:00"}},
		"an event":  {rolluprepair.Scope{Kind: "signup"}, []string{"acme signup 09 10:00"}, []string{"acme signup 09 00:00"}},
		// The day is the rollup's own: UTC's, and for the daily one ClickHouse's.
		"a day": {ninth, []string{"acme purchase 09 10:00", "acme purchase 09 18:30", "acme purchase 09 23:30"}, []string{"acme purchase 09 00:00"}},
		"what got events lately": {lately,
			[]string{"acme purchase 09 10:00", "acme purchase 09 18:30", "acme purchase 09 23:30", "acme purchase 10 00:00"},
			[]string{"acme purchase 09 00:00", "acme purchase 10 00:00"}},
		"what got events lately on a day": {latelyOnNinth,
			[]string{"acme purchase 09 10:00", "acme purchase 09 18:30", "acme purchase 09 23:30"}, []string{"acme purchase 09 00:00"}},
	} {
		for r, want := range map[rolluprepair.Rollup][]string{rolluprepair.HalfHours: c.halfHours, rolluprepair.Days: c.days} {
			groups, err := rolluprepair.New(d.Conn).Find(t.Context(), r, c.scope)
			if err != nil {
				t.Fatalf("%s of %s: %v", name, r.Table, err)
			}
			var got []string
			for _, g := range groups {
				got = append(got, g.ProjectID+" "+g.Kind+" "+g.Start.Format("02 15:04"))
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s of %s: found %q, want %q", name, r.Table, got, want)
			}
		}
	}
}

// A long list goes to ClickHouse in several statements.
func TestIntegration_RepairOfManyHalfHours(t *testing.T) {
	d := setup(t)
	var events []testutil.Event
	first := event("2026-11-01T00:05:00Z", "DE", long)
	for i := range 2100 {
		e := first
		e.EventID, e.OccurTime = uuid.NewString(), first.OccurTime.Add(time.Duration(i)*30*time.Minute)
		events = append(events, e)
	}
	d.twice(events...)
	if got := d.repair(rolluprepair.HalfHours, rolluprepair.Scope{}); len(got) != 2100 {
		t.Errorf("found %d half hours, want 2100", len(got))
	}
	d.checkRight(rolluprepair.HalfHours)
}

// Two corrections at once would both take the copies off. ClickHouse refuses the second, also while the first one's client is gone,
// by an id that every version of pug has to send.
func TestIntegration_CorrectRefusesASecondOneAtOnce(t *testing.T) {
	d := setup(t)
	d.twice(event("2026-12-09T10:05:00Z", "DE", long))
	groups, err := rolluprepair.New(d.Conn).Find(t.Context(), rolluprepair.HalfHours, december)
	if err != nil {
		t.Fatal(err)
	}
	var database string
	if err := d.Conn.QueryRow(t.Context(), "SELECT currentDatabase()").Scan(&database); err != nil {
		t.Fatal(err)
	}
	id := "repair of dashboard_event_rollup_30m in " + database

	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { // stands in for the first
		ended <- d.Conn.Exec(clickhouse.Context(ctx, clickhouse.WithQueryID(id)),
			"SELECT count() FROM numbers(600) WHERE NOT ignore(sleepEachRow(0.1)) SETTINGS max_block_size = 1")
	}()
	for running := uint64(0); running == 0; {
		select {
		case err := <-ended:
			t.Fatalf("the first one ended: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		if err := d.Conn.QueryRow(t.Context(), "SELECT count() FROM system.processes WHERE query_id = ?", id).Scan(&running); err != nil {
			t.Fatal(err)
		}
	}
	err = rolluprepair.New(d.Conn).Correct(t.Context(), rolluprepair.HalfHours, groups)
	cancel()
	if err := <-ended; err == nil {
		t.Error("the first one had ended by itself")
	}
	if !errors.Is(err, rolluprepair.ErrRunning) {
		t.Fatalf("Correct beside another one: %v, want ErrRunning", err)
	}
	if counts, _ := d.off(rolluprepair.HalfHours); counts == 0 {
		t.Error("the refused correction wrote something")
	}
}

// Nobody waits for a repair, so it leaves most of ClickHouse's cores to those who wait for a chart.
func TestIntegration_RepairIsGentle(t *testing.T) {
	d := setup(t)
	d.twice(event("2026-12-09T10:05:00Z", "DE", long))
	d.Conn = d.with("max_threads", "8")
	d.repair(rolluprepair.HalfHours, december)
	d.exec("SYSTEM FLUSH LOGS")
	var sent []string
	if err := d.Conn.QueryRow(t.Context(), `SELECT arraySort(groupArray(toString(query_kind) || ': ' || Settings['max_threads'] || ' threads, ' || Settings['max_memory_usage'] || ' bytes'))
		FROM system.query_log WHERE type = 'QueryFinish' AND current_database = currentDatabase()
		AND position(query, 'cityHash64') + position(query, 'uniqMergeState') > 0 AND position(query, 'query_log') = 0`).Scan(&sent); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Insert: 2 threads, 4294967296 bytes", "Select: 2 threads, 4294967296 bytes"}; !slices.Equal(sent, want) {
		t.Errorf("it ran %q, want %q", sent, want)
	}
}

// A server can be set to go on with what it has once a limit is reached, and no error. What is worked out from that would be wrong.
func TestIntegration_RepairNeedsAllOfItsRows(t *testing.T) {
	d := setup(t)
	d.twice(event("2026-12-09T10:05:00Z", "DE", long), event("2026-12-09T11:05:00Z", "DE", long))
	scope := december
	scope.Since = time.Now().Add(-time.Hour)
	groups, err := rolluprepair.New(d.Conn).Find(t.Context(), rolluprepair.HalfHours, scope)
	if err != nil || len(groups) != 2 {
		t.Fatalf("Find: %v, %v, want two half hours", groups, err)
	}
	for _, c := range []struct {
		limit, mode, value string
		corrects           bool // whether a correction meets this limit too
	}{
		{"max_rows_to_read", "read_overflow_mode", "break", true},
		{"max_rows_to_group_by", "group_by_overflow_mode", "any", true},
		{"max_rows_in_set", "set_overflow_mode", "break", true},
		{"max_rows_to_sort", "sort_overflow_mode", "break", false},
		{"max_result_rows", "result_overflow_mode", "break", false},
	} {
		repairer := rolluprepair.New(d.with(c.limit, "1", c.mode, c.value))
		if got, err := repairer.Find(t.Context(), rolluprepair.HalfHours, scope); err == nil {
			t.Errorf("Find past %s: %v, want an error", c.limit, got)
		}
		if !c.corrects {
			continue
		}
		if err := repairer.Correct(t.Context(), rolluprepair.HalfHours, groups); err == nil {
			t.Errorf("Correct past %s: no error", c.limit)
		}
	}
	if counts, _ := d.off(rolluprepair.HalfHours); counts != 42 {
		t.Errorf("%d values are off, want all 42 as before", counts)
	}
}

// Copies seldom make up more than half of a month. More likely somebody has deleted events, and wants to keep their counts.
func TestIntegration_Losses(t *testing.T) {
	d := setup(t)
	d.send(event("2026-11-20T10:05:00Z", "DE", long)) // right
	thrice := event("2026-12-09T10:05:00Z", "DE", long)
	d.twice(thrice)
	d.send(again(again(thrice)...)...)
	d.send(event("2026-12-30T10:05:00Z", "DE", long)) // right, in the same month
	other := event("2026-12-09T10:05:00Z", "DE", long)
	other.ProjectID = "globex"
	d.twice(other) // loses half, not more

	for _, r := range both {
		repairer := rolluprepair.New(d.Conn)
		groups, err := repairer.Find(t.Context(), r, rolluprepair.Scope{})
		if err != nil || len(groups) != 2 {
			t.Fatalf("%s: Find: %v, %v, want acme's and globex's", r.Table, groups, err)
		}
		losses, err := repairer.Losses(t.Context(), r, groups)
		if err != nil {
			t.Fatal(err)
		}
		if len(losses) != 0 { // acme's December loses 2 of 4
			t.Errorf("%s: losses = %v, want none", r.Table, losses)
		}
	}

	d.send(again(again(again(thrice)...)...)...)
	// Initech's December would lose 3 of 4, and get 3 on the next day that the views missed.
	for range 3 {
		missed := event("2026-12-10T10:05:00Z", "DE", long)
		missed.ProjectID = "initech"
		d.send(missed)
	}
	d.onBoth("ALTER TABLE %[1]s DELETE WHERE project_id = 'initech' SETTINGS mutations_sync = 2")
	copied := event("2026-12-09T10:05:00Z", "DE", long)
	copied.ProjectID = "initech"
	d.twice(copied)
	d.twice(copied)
	for _, r := range both {
		repairer := rolluprepair.New(d.Conn)
		groups, err := repairer.Find(t.Context(), r, rolluprepair.Scope{})
		if err != nil {
			t.Fatal(err)
		}
		losses, err := repairer.Losses(t.Context(), r, groups)
		if err != nil {
			t.Fatal(err)
		}
		want := []rolluprepair.Loss{
			{ProjectID: "acme", Month: day("2026-12-01"), Counted: 5, TooMany: 3},
			{ProjectID: "initech", Month: day("2026-12-01"), Counted: 4, TooMany: 3},
		}
		if !slices.Equal(losses, want) {
			t.Errorf("%s: losses = %v, want %v", r.Table, losses, want)
		}
	}
}

// Deletes that wait on events, and a rebuild, would leave a correction without the rows that it is about.
func TestIntegration_State(t *testing.T) {
	d := setup(t)
	state := func(r rolluprepair.Rollup) rolluprepair.State {
		t.Helper()
		s, err := rolluprepair.New(d.Conn).State(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	check := func(when string, halfHours, days bool) {
		t.Helper()
		if got := state(rolluprepair.HalfHours).Busy; (got != "") != halfHours {
			t.Errorf("%s, the 30-minute rollup is busy with %q", when, got)
		}
		if got := state(rolluprepair.Days).Busy; (got != "") != days {
			t.Errorf("%s, the daily rollup is busy with %q", when, got)
		}
	}
	d.send(event("2026-12-09T10:05:00Z", "DE", long))
	check("at rest", false, false)
	halfHours, days := state(rolluprepair.HalfHours), state(rolluprepair.Days)
	d.repair(rolluprepair.HalfHours, december)
	if state(rolluprepair.HalfHours) != halfHours {
		t.Error("a repair changed the state")
	}

	d.exec("SYSTEM STOP MERGES dashboard_event_rollup_daily") // a delete waits while they are stopped
	d.exec("ALTER TABLE dashboard_event_rollup_daily DELETE WHERE project_id = 'acme' SETTINGS mutations_sync = 0")
	check("with a delete unfinished on the daily rollup", false, true)
	d.exec("SYSTEM START MERGES dashboard_event_rollup_daily")
	d.exec("ALTER TABLE dashboard_event_rollup_daily DELETE WHERE project_id = 'globex' SETTINGS mutations_sync = 2")
	check("with every delete done", false, false)
	if state(rolluprepair.Days) == days {
		t.Error("two deletes came and went, and the daily rollup's state is the same")
	}
	if state(rolluprepair.HalfHours) != halfHours {
		t.Error("a delete on the daily rollup changed the state of the 30-minute one")
	}

	d.exec("ALTER TABLE events DELETE WHERE project_id = 'acme' SETTINGS mutations_sync = 0") // setup stopped the merges of events
	check("with a delete unfinished on events", true, true)
	d.exec("SYSTEM START MERGES events")
	d.exec("ALTER TABLE events DELETE WHERE project_id = 'globex' SETTINGS mutations_sync = 2")
	check("with that done too", false, false)
	if state(rolluprepair.HalfHours) == halfHours {
		t.Error("two deletes on events came and went, and the 30-minute rollup's state is the same")
	}

	d.exec("DROP VIEW dashboard_event_rollup_30m_mv SYNC")
	check("while the 30-minute rollup is rebuilt", true, false)
}
