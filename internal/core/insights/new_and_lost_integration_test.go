package insights_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// newAndLostReq asks who was new and who was lost among those who did kind in the five weeks from Monday, 2 March 2026.
func newAndLostReq(kind string) *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build(),
			}.Build()},
		}.Build(),
		TimeRange:   statsRange(utc(3, 2, 0, 0), utc(4, 6, 0, 0)),
		Granularity: insightsv1.Granularity_GRANULARITY_WEEK.Enum(),
		Timezone:    proto.String("UTC"),
	}.Build()
}

// newAndLost asks req about project at now, and writes the answer as text: a line for each period, and since when
// people do the event.
func newAndLost(t *testing.T, e *insights.Executor, project string, req *insightsv1.QueryRequest, now time.Time) string {
	t.Helper()
	resp, err := insights.ExecuteQuery(t.Context(), e, project, req, now)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.HasNewAndLost() {
		t.Fatalf("no new and lost answer: %v", resp)
	}
	result := resp.GetNewAndLost()
	if result.GetGranularity() != req.GetGranularity() {
		t.Errorf("the answer is by %s, want %s", result.GetGranularity(), req.GetGranularity())
	}
	zone, err := time.LoadLocation(req.GetTimezone())
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, p := range result.GetPeriods() {
		if !p.HasNewCount() || !p.HasBackCount() || !p.HasStayedCount() {
			t.Errorf("a count is missing: %v", p)
		}
		at := p.GetTime().AsTime().In(zone)
		line := fmt.Sprintf("%s: %d new, %d back, %d stayed", at.Format("2 Jan"), p.GetNewCount(), p.GetBackCount(), p.GetStayedCount())
		if at.Hour() != 0 || at.Minute() != 0 {
			line = at.Format("15:04 ") + line
		}
		if p.HasLostCount() {
			line += fmt.Sprintf(", %d lost", p.GetLostCount())
		}
		lines = append(lines, line)
	}
	if result.HasHistoryStartTime() {
		lines = append(lines, "since "+result.GetHistoryStartTime().AsTime().In(zone).Format("2 Jan 2006 15:04"))
	}
	return strings.Join(lines, "\n")
}

// opened is an "open" by user at each of times.
func opened(user string, times ...time.Time) []action {
	events := make([]action, len(times))
	for i, at := range times {
		events[i] = action{kind: "open", user: user, at: at}
	}
	return events
}

func TestIntegration_NewAndLost(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)

	const day, week, month = insightsv1.Granularity_GRANULARITY_DAY, insightsv1.Granularity_GRANULARITY_WEEK, insightsv1.Granularity_GRANULARITY_MONTH
	type ask func(*insightsv1.QueryRequest)
	from := func(from, to time.Time) ask {
		return func(req *insightsv1.QueryRequest) { req.SetTimeRange(statsRange(from, to)) }
	}
	by := func(g insightsv1.Granularity) ask {
		return func(req *insightsv1.QueryRequest) { req.SetGranularity(g) }
	}
	in := func(tz string) ask { return func(req *insightsv1.QueryRequest) { req.SetTimezone(tz) } }
	anyEvent := func(req *insightsv1.QueryRequest) { req.GetSpec().GetEvents()[0].GetEvent().ClearKind() }
	withBots := func(req *insightsv1.QueryRequest) { req.GetSpec().SetIncludeBots(true) }
	fromUS := func(req *insightsv1.QueryRequest) {
		req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
	}
	paidBy := func(card string) ask {
		return func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{equals("paid_by", card)})
		}
	}
	zone := func(name string) *time.Location {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		return loc
	}
	kolkata, newYork := zone("Asia/Kolkata"), zone("America/New_York")
	noon := func(month time.Month, day int) time.Time { return utc(month, day, 12, 0) }
	with := func(events []action, props ...string) []action {
		for i := range events {
			events[i].props = props
		}
		return events
	}

	// Every group has somebody in it.
	shop := slices.Concat(
		opened("ann", noon(3, 3), noon(3, 4), noon(3, 10), noon(3, 25)),
		opened("bob", noon(1, 14), noon(3, 12)),
		opened("cat", noon(2, 24)),
		opened("dan", noon(2, 28), noon(3, 7)),
		opened("eve", noon(3, 30)),
		opened("fay", noon(3, 28), noon(3, 31)),
	)
	const shopWeeks = "2 Mar: 1 new, 0 back, 1 stayed, 1 lost\n" +
		"9 Mar: 0 new, 1 back, 1 stayed, 1 lost\n" +
		"16 Mar: 0 new, 0 back, 0 stayed, 2 lost\n" +
		"23 Mar: 1 new, 1 back, 0 stayed, 0 lost\n"
	const shopSince = "\nsince 14 Jan 2026 12:00"

	// Each case is a project of its own.
	for _, c := range []struct {
		name   string
		events []action
		asks   []ask
		now    time.Time
		want   string
	}{
		// ann didn't come yet in the last week, and may still.
		{"who is new, back, stayed and lost", shop, nil, noon(4, 1), shopWeeks + "30 Mar: 1 new, 0 back, 1 stayed" + shopSince},
		{"a week that is over in a millisecond", shop, nil, utc(4, 6, 0, 0).Add(-time.Millisecond), shopWeeks + "30 Mar: 1 new, 0 back, 1 stayed" + shopSince},
		{"a week that is just over", shop, nil, utc(4, 6, 0, 0), shopWeeks + "30 Mar: 1 new, 0 back, 1 stayed, 1 lost" + shopSince},
		{"an end after now", shop, []ask{from(utc(3, 23, 0, 0), utc(5, 1, 0, 0))}, noon(4, 1),
			"23 Mar: 1 new, 1 back, 0 stayed, 0 lost\n30 Mar: 1 new, 0 back, 1 stayed" + shopSince},
		{"dates to come", shop, []ask{from(utc(4, 6, 0, 0), utc(4, 20, 0, 0))}, noon(4, 1), ""},
		// ann is new two days before the range begins, and gus the day after it ends.
		{"dates in the middle of a week", slices.Concat(shop, opened("gus", noon(3, 19))), []ask{from(noon(3, 5), noon(3, 18))}, noon(4, 1),
			"2 Mar: 1 new, 0 back, 1 stayed, 1 lost\n9 Mar: 0 new, 1 back, 1 stayed, 1 lost\n16 Mar: 1 new, 0 back, 0 stayed, 2 lost" + shopSince},

		{"weeks without anybody", opened("ann", noon(3, 3)), nil, noon(4, 1),
			"2 Mar: 1 new, 0 back, 0 stayed, 0 lost\n9 Mar: 0 new, 0 back, 0 stayed, 1 lost\n16 Mar: 0 new, 0 back, 0 stayed, 0 lost\n" +
				"23 Mar: 0 new, 0 back, 0 stayed, 0 lost\n30 Mar: 0 new, 0 back, 0 stayed\nsince 3 Mar 2026 12:00"},
		{"nobody at all", nil, []ask{from(utc(3, 2, 0, 0), utc(3, 16, 0, 0))}, noon(4, 1),
			"2 Mar: 0 new, 0 back, 0 stayed, 0 lost\n9 Mar: 0 new, 0 back, 0 stayed, 0 lost"},
		{"the first and the last moment of a week", slices.Concat(
			opened("ann", utc(3, 9, 0, 0)), opened("bob", utc(3, 16, 0, 0).Add(-time.Millisecond)), opened("cat", utc(3, 16, 0, 0))),
			[]ask{from(utc(3, 9, 0, 0), utc(3, 16, 0, 0))}, noon(4, 1), "9 Mar: 2 new, 0 back, 0 stayed, 0 lost\nsince 9 Mar 2026 00:00"},

		{"by day", slices.Concat(opened("ann", noon(3, 1), noon(3, 2), noon(3, 4)), opened("bob", noon(3, 3), noon(3, 4))),
			[]ask{by(day), from(utc(3, 1, 0, 0), utc(3, 5, 0, 0))}, noon(3, 4),
			"1 Mar: 1 new, 0 back, 0 stayed, 0 lost\n2 Mar: 0 new, 0 back, 1 stayed, 0 lost\n3 Mar: 1 new, 0 back, 0 stayed, 1 lost\n4 Mar: 0 new, 1 back, 1 stayed\nsince 1 Mar 2026 12:00"},
		{"by month, over the end of a year", slices.Concat(
			opened("ann", noon(1, 1).AddDate(0, 0, -1), noon(1, 31), noon(3, 1)), opened("bob", noon(1, 1).AddDate(0, 0, -40), noon(1, 1), noon(2, 28))),
			[]ask{by(month), from(utc(1, 1, 0, 0).AddDate(0, 0, -5), noon(3, 2))}, noon(3, 2),
			"1 Dec: 1 new, 0 back, 0 stayed, 1 lost\n1 Jan: 0 new, 1 back, 1 stayed, 0 lost\n1 Feb: 0 new, 0 back, 1 stayed, 1 lost\n1 Mar: 0 new, 1 back, 0 stayed\nsince 22 Nov 2025 12:00"},
		// Sunday, 19:00 in London is Monday in Kolkata.
		{"weeks in Kolkata", opened("ann", utc(3, 8, 19, 0), utc(3, 15, 18, 0)),
			[]ask{in("Asia/Kolkata"), from(time.Date(2026, 3, 2, 0, 0, 0, 0, kolkata), time.Date(2026, 3, 23, 0, 0, 0, 0, kolkata))}, noon(4, 1),
			"2 Mar: 0 new, 0 back, 0 stayed, 0 lost\n9 Mar: 1 new, 0 back, 0 stayed, 0 lost\n16 Mar: 0 new, 0 back, 0 stayed, 1 lost\nsince 9 Mar 2026 00:30"},
		{"days in New York, whose 8 March has 23 hours", opened("ann",
			time.Date(2026, 3, 7, 23, 30, 0, 0, newYork), time.Date(2026, 3, 8, 23, 30, 0, 0, newYork), time.Date(2026, 3, 9, 0, 30, 0, 0, newYork)),
			[]ask{by(day), in("America/New_York"), from(time.Date(2026, 3, 7, 0, 0, 0, 0, newYork), time.Date(2026, 3, 10, 0, 0, 0, 0, newYork))}, noon(4, 1),
			"7 Mar: 1 new, 0 back, 0 stayed, 0 lost\n8 Mar: 0 new, 0 back, 1 stayed, 0 lost\n9 Mar: 0 new, 0 back, 1 stayed, 0 lost\nsince 7 Mar 2026 23:30"},

		// ann read before she ever opened.
		{"one event", slices.Concat([]action{{kind: "read", user: "ann", at: noon(2, 10)}}, opened("ann", noon(3, 10))),
			[]ask{from(utc(3, 2, 0, 0), utc(3, 16, 0, 0))}, noon(4, 1),
			"2 Mar: 0 new, 0 back, 0 stayed, 0 lost\n9 Mar: 1 new, 0 back, 0 stayed, 0 lost\nsince 10 Mar 2026 12:00"},
		{"any event", slices.Concat([]action{{kind: "read", user: "ann", at: noon(2, 10)}}, opened("ann", noon(3, 10))),
			[]ask{anyEvent, from(utc(3, 2, 0, 0), utc(3, 16, 0, 0))}, noon(4, 1),
			"2 Mar: 0 new, 0 back, 0 stayed, 0 lost\n9 Mar: 0 new, 1 back, 0 stayed, 0 lost\nsince 10 Feb 2026 12:00"},
		// ann first pays by card in the second week, and bob did so before the first.
		{"the event's filter is part of it", slices.Concat(
			with(opened("ann", noon(3, 3)), "paid_by", "cash"), with(opened("ann", noon(3, 10)), "paid_by", "card"),
			with(opened("bob", noon(2, 3)), "paid_by", "card"), with(opened("bob", noon(3, 3)), "paid_by", "cash"), with(opened("bob", noon(3, 10)), "paid_by", "card")),
			[]ask{paidBy("card"), from(utc(3, 2, 0, 0), utc(3, 16, 0, 0))}, noon(4, 1),
			"2 Mar: 0 new, 0 back, 0 stayed, 0 lost\n9 Mar: 1 new, 1 back, 0 stayed, 0 lost\nsince 3 Feb 2026 12:00"},
		{"any event with a filter", slices.Concat(
			with(opened("ann", noon(3, 3)), "paid_by", "cash"), with([]action{{kind: "order", user: "ann", at: noon(3, 10)}}, "paid_by", "card"),
			with([]action{{kind: "order", user: "bob", at: noon(2, 3)}}, "paid_by", "card"), with(opened("bob", noon(3, 10)), "paid_by", "card")),
			[]ask{anyEvent, paidBy("card"), from(utc(3, 2, 0, 0), utc(3, 16, 0, 0))}, noon(4, 1),
			"2 Mar: 0 new, 0 back, 0 stayed, 0 lost\n9 Mar: 1 new, 1 back, 0 stayed, 0 lost\nsince 3 Feb 2026 12:00"},
		// ann first came from India, two weeks before she came from the US. bob did both in one week.
		{"the report's filter makes nobody new", slices.Concat(
			with(opened("ann", noon(3, 3)), "$country", "IN"), with(opened("ann", noon(3, 17), noon(3, 24)), "$country", "US"),
			with(opened("bob", noon(3, 16)), "$country", "IN"), with(opened("bob", noon(3, 18)), "$country", "US")),
			[]ask{fromUS, from(utc(3, 2, 0, 0), utc(3, 30, 0, 0))}, noon(4, 1),
			"2 Mar: 0 new, 0 back, 0 stayed, 0 lost\n9 Mar: 0 new, 0 back, 0 stayed, 0 lost\n16 Mar: 1 new, 1 back, 0 stayed, 0 lost\n23 Mar: 0 new, 0 back, 1 stayed, 1 lost\nsince 3 Mar 2026 12:00"},
		{"the report's filter, with any event", slices.Concat(
			with([]action{{kind: "read", user: "ann", at: noon(2, 3)}}, "$country", "IN"), with(opened("ann", noon(3, 3)), "$country", "US"),
			with(opened("bob", noon(3, 3)), "$country", "US"), with(opened("cat", noon(3, 3)), "$country", "IN")),
			[]ask{anyEvent, fromUS, from(utc(3, 2, 0, 0), utc(3, 9, 0, 0))}, noon(4, 1), "2 Mar: 1 new, 1 back, 0 stayed, 0 lost\nsince 3 Feb 2026 12:00"},

		// ann's phone was once taken for a robot.
		{"without bots", slices.Concat(with(opened("ann", noon(2, 3)), "$bot", "true"), opened("ann", noon(3, 3)), with(opened("crawler", noon(3, 3)), "$bot", "true")),
			[]ask{from(utc(3, 2, 0, 0), utc(3, 9, 0, 0))}, noon(4, 1), "2 Mar: 1 new, 0 back, 0 stayed, 0 lost\nsince 3 Mar 2026 12:00"},
		{"any event without bots", slices.Concat(with(opened("ann", noon(2, 3)), "$bot", "true"), opened("ann", noon(3, 3)), with(opened("crawler", noon(3, 3)), "$bot", "true")),
			[]ask{anyEvent, from(utc(3, 2, 0, 0), utc(3, 9, 0, 0))}, noon(4, 1), "2 Mar: 1 new, 0 back, 0 stayed, 0 lost\nsince 3 Mar 2026 12:00"},
		{"with bots", slices.Concat(with(opened("ann", noon(2, 3)), "$bot", "true"), opened("ann", noon(3, 3)), with(opened("crawler", noon(3, 3)), "$bot", "true")),
			[]ask{withBots, from(utc(3, 2, 0, 0), utc(3, 9, 0, 0))}, noon(4, 1), "2 Mar: 1 new, 1 back, 0 stayed, 0 lost\nsince 3 Feb 2026 12:00"},
		{"any event with bots", slices.Concat(with(opened("ann", noon(2, 3)), "$bot", "true"), opened("ann", noon(3, 3)), with(opened("crawler", noon(3, 3)), "$bot", "true")),
			[]ask{anyEvent, withBots, from(utc(3, 2, 0, 0), utc(3, 9, 0, 0))}, noon(4, 1), "2 Mar: 1 new, 1 back, 0 stayed, 0 lost\nsince 3 Feb 2026 12:00"},
		{"never cookieless visitors", slices.Concat(opened("cookieless-1", noon(2, 25), noon(3, 3)), opened("ann", noon(3, 3))),
			[]ask{from(utc(3, 2, 0, 0), utc(3, 9, 0, 0))}, noon(4, 1), "2 Mar: 1 new, 0 back, 0 stayed, 0 lost\nsince 3 Mar 2026 12:00"},
		{"any event, never cookieless visitors", slices.Concat(opened("cookieless-1", noon(2, 25), noon(3, 3)), opened("ann", noon(3, 3))),
			[]ask{anyEvent, from(utc(3, 2, 0, 0), utc(3, 9, 0, 0))}, noon(4, 1), "2 Mar: 1 new, 0 back, 0 stayed, 0 lost\nsince 3 Mar 2026 12:00"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if len(c.events) > 0 {
				insertActions(t, ch.Conn, c.name, c.events...)
				insertActions(t, ch.Conn, "another project", c.events...)
			}
			req := newAndLostReq("open")
			for _, ask := range c.asks {
				ask(req)
			}
			if got := newAndLost(t, e, c.name, req, c.now); got != c.want {
				t.Errorf("got\n%s\nwant\n%s", got, c.want)
			}
		})
	}
}

// nullsConn runs every query with join_use_nulls on, as a server's settings can have it. What a join doesn't find is then NULL,
// such as the profile of somebody who never signed in.
type nullsConn struct{ driver.Conn }

func (c nullsConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	return c.Conn.Query(clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"join_use_nulls": 1})), query, args...)
}

// Whoever signs in is one person on all of their devices, also in the weeks before they did. mia looks around on her phone
// in the first week and on her laptop in the second, and signs up in the third. noa has long been a customer when she opens
// the app on a new tablet.
func TestIntegration_NewAndLostOnSeveralDevices(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	const strangers, known = "nobody signed in", "both signed in"
	for _, project := range []string{strangers, known} {
		insertActions(t, ch.Conn, project, slices.Concat(
			opened("anon-phone", utc(3, 3, 12, 0)), opened("anon-laptop", utc(3, 10, 12, 0)), opened("mia", utc(3, 17, 12, 0)),
			opened("noa", utc(1, 5, 12, 0)), opened("anon-tablet", utc(3, 18, 12, 0)),
		)...)
	}
	for _, id := range [][2]string{{"anon-phone", "mia"}, {"anon-laptop", "mia"}, {"anon-tablet", "noa"}} {
		alias, person := id[0], id[1]
		if err := ch.Conn.Exec(t.Context(), `INSERT INTO profiles (id, project_id, external_id, properties, create_time, update_time, insert_time)
			VALUES (?, ?, ?, '{}', now64(3), now64(3), now64(3))`, "p-"+person, known, person); err != nil {
			t.Fatal(err)
		}
		if err := ch.Conn.Exec(t.Context(), "INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)",
			alias, "p-"+person, person, known); err != nil {
			t.Fatal(err)
		}
	}

	e, withNulls := insights.NewExecutor(ch.Conn), insights.NewExecutor(nullsConn{ch.Conn})
	for _, c := range []struct{ project, want string }{
		{strangers, "2 Mar: 1 new, 0 back, 0 stayed, 0 lost\n9 Mar: 1 new, 0 back, 0 stayed, 1 lost\n16 Mar: 2 new, 0 back, 0 stayed, 1 lost"},
		{known, "2 Mar: 1 new, 0 back, 0 stayed, 0 lost\n9 Mar: 0 new, 0 back, 1 stayed, 0 lost\n16 Mar: 0 new, 1 back, 1 stayed, 0 lost"},
	} {
		// The first time ever of any event comes from another table.
		for _, kind := range []string{"open", ""} {
			req := newAndLostReq(kind)
			req.SetTimeRange(statsRange(utc(3, 2, 0, 0), utc(3, 23, 0, 0)))
			want := c.want + "\nsince 5 Jan 2026 12:00"
			if got := newAndLost(t, e, c.project, req, utc(4, 1, 12, 0)); got != want {
				t.Errorf("%s, event %q: got\n%s\nwant\n%s", c.project, kind, got, want)
			}
			if got := newAndLost(t, withNulls, c.project, req, utc(4, 1, 12, 0)); got != want {
				t.Errorf("%s, event %q, where joins give NULL: got\n%s\nwant\n%s", c.project, kind, got, want)
			}
		}
	}
}

// A device with a wrong clock dates its events years back. So the first of every 200 people don't say since when there are
// events, and neither does whoever came after the range.
func TestIntegration_NewAndLostSinceWhen(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	e := insights.NewExecutor(ch.Conn)
	events := slices.Concat(opened("person-0", utc(2, 1, 0, 0).AddDate(-7, 0, 0)), opened("person-1", utc(2, 1, 0, 0).AddDate(-3, 0, 0)))
	for i := range 400 {
		// An hour after the one before.
		events = append(events, opened(fmt.Sprintf("person-%d", i), utc(2, 1, i, 0))...)
		events = append(events, opened(fmt.Sprintf("later-%d", i), utc(5, 1, i, 0))...)
	}
	insertActions(t, ch.Conn, "acme", events...)
	for _, kind := range []string{"open", ""} {
		_, since, _ := strings.Cut(newAndLost(t, e, "acme", newAndLostReq(kind), utc(6, 1, 0, 0)), "\nsince ")
		if want := "1 Feb 2026 02:00"; since != want {
			t.Errorf("event %q: since %s, want %s", kind, since, want)
		}
	}
}

// Of an event that was stored twice only the newest copy counts, before the range as well as in it.
func TestIntegration_NewAndLostReadsTheNewestCopy(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	// The copies have to stay apart for as long as the test asks.
	if err := ch.Conn.Exec(t.Context(), "SYSTEM STOP MERGES events"); err != nil {
		t.Fatal(err)
	}
	// ann paid by card in the first week alone, and bob did by the first copies in every week.
	copies := func(how string) []action {
		events := opened("bob", utc(2, 10, 12, 0), utc(3, 3, 12, 0), utc(3, 10, 12, 0))
		for i := range events {
			events[i].id, events[i].props = fmt.Sprintf("00000000-0000-0000-0000-%012d", i), []string{"paid_by", how, "$country", map[string]string{"card": "US", "cash": "IN"}[how]}
		}
		return events
	}
	insertActions(t, ch.Conn, "acme", append(copies("card"), action{kind: "open", user: "ann", at: utc(3, 3, 12, 0), props: []string{"paid_by", "card", "$country", "US"}})...)
	time.Sleep(5 * time.Millisecond) // so that the second ones are newer
	insertActions(t, ch.Conn, "acme", copies("cash")...)
	insertActions(t, ch.Conn, "acme", action{kind: "open", user: "bob", at: utc(3, 18, 12, 0), props: []string{"paid_by", "card", "$country", "US"}})
	var stored uint64
	if err := ch.Conn.QueryRow(t.Context(), "SELECT count() FROM events").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 8 {
		t.Fatalf("%d events are stored, so this shows nothing about copies", stored)
	}

	e := insights.NewExecutor(ch.Conn)
	for _, c := range []struct {
		name string
		ask  func(*insightsv1.InsightQuerySpec)
		want string
	}{
		{"the event's filter", func(s *insightsv1.InsightQuerySpec) {
			s.GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{equals("paid_by", "card")})
		}, "2 Mar: 1 new, 0 back, 0 stayed, 0 lost\n9 Mar: 0 new, 0 back, 0 stayed, 1 lost\n16 Mar: 1 new, 0 back, 0 stayed, 0 lost\nsince 3 Mar 2026 12:00"},
		{"the report's filter", func(s *insightsv1.InsightQuerySpec) { s.SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()}) },
			"2 Mar: 1 new, 0 back, 0 stayed, 0 lost\n9 Mar: 0 new, 0 back, 0 stayed, 1 lost\n16 Mar: 0 new, 1 back, 0 stayed, 0 lost\nsince 10 Feb 2026 12:00"},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := newAndLostReq("open")
			req.SetTimeRange(statsRange(utc(3, 2, 0, 0), utc(3, 23, 0, 0)))
			c.ask(req.GetSpec())
			if got := newAndLost(t, e, "acme", req, utc(4, 1, 12, 0)); got != c.want {
				t.Errorf("got\n%s\nwant\n%s", got, c.want)
			}
		})
	}
}

// Every number is the one that counting people by hand gives, whatever they did and wherever the project is. The server's
// time zone is none of the UTC project's.
func TestIntegration_NewAndLostMatchesACount(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouseIST(t)
	random := rand.New(rand.NewPCG(1, 2))
	start, now := utc(1, 1, 0, 0), utc(12, 16, 15, 30)

	// Some people have several devices, come for a while, stay away and come again.
	type did struct {
		person, kind, country string
		at                    time.Time
		bot, pro              bool
	}
	var log []did
	var events []action
	for i := range 150 {
		person := fmt.Sprintf("person-%d", i)
		devices, pro := []string{person}, i%6 == 0
		if i%3 == 0 {
			if err := ch.Conn.Exec(t.Context(), `INSERT INTO profiles (id, project_id, external_id, properties, create_time, update_time, insert_time)
				VALUES (?, 'acme', ?, ?, now64(3), now64(3), now64(3))`, "p-"+person, person, map[bool]string{true: `{"plan": "pro"}`, false: "{}"}[pro]); err != nil {
				t.Fatal(err)
			}
			for n := range 1 + random.IntN(2) {
				device := fmt.Sprintf("anon-%d-%d", i, n)
				if err := ch.Conn.Exec(t.Context(), "INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, 'acme')",
					device, "p-"+person, person); err != nil {
					t.Fatal(err)
				}
				devices = append(devices, device)
			}
		}
		often := time.Duration(1+random.IntN(12)) * 12 * time.Hour
		for at := start.Add(time.Duration(random.Int64N(int64(now.Sub(start))))); at.Before(now); at = at.Add(time.Duration(random.Int64N(int64(2 * often)))) {
			if random.IntN(12) == 0 {
				at = at.Add(time.Duration(random.IntN(60*24)) * time.Hour)
				continue
			}
			d := did{person: person, kind: []string{"open", "open", "read"}[random.IntN(3)], country: []string{"US", "IN"}[random.IntN(2)],
				at: at.Truncate(time.Millisecond), bot: random.IntN(20) == 0, pro: pro}
			if !d.at.Before(now) {
				break
			}
			log = append(log, d)
			props := []string{"$country", d.country}
			if d.bot {
				props = append(props, "$bot", "true")
			}
			events = append(events, action{kind: d.kind, user: devices[random.IntN(len(devices))], at: d.at, props: props})
		}
	}
	insertActions(t, ch.Conn, "acme", events...)
	t.Logf("%d events", len(events))

	const day, week, month = insightsv1.Granularity_GRANULARITY_DAY, insightsv1.Granularity_GRANULARITY_WEEK, insightsv1.Granularity_GRANULARITY_MONTH
	fromUS, inUS := []*insightsv1.FilterGroup{countryIsUS()}, func(d did) bool { return d.country == "US" }
	e := insights.NewExecutor(ch.Conn)
	for _, tz := range []string{"UTC", "Asia/Kolkata", "America/New_York", "America/Santiago", "Australia/Lord_Howe"} {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name        string
			by          insightsv1.Granularity
			from, to    time.Time
			kind        string
			filters     []*insightsv1.FilterGroup
			passes      func(did) bool // whether what somebody did passes filters
			eventFromUS bool
			withBots    bool
		}{
			{name: "any event by day", by: day, from: start, to: now},
			{name: "one event by day", by: day, from: utc(9, 1, 5, 0), to: utc(11, 10, 7, 0), kind: "open"},
			{name: "any event by week", by: week, from: utc(2, 11, 9, 0), to: now},
			{name: "one event by week, with bots", by: week, from: start, to: now, kind: "open", withBots: true},
			{name: "one event by month", by: month, from: start, to: now, kind: "read"},
			{name: "any event by month, with bots", by: month, from: utc(3, 3, 3, 0), to: utc(10, 3, 0, 0), withBots: true},
			{name: "a country by week", by: week, from: utc(2, 11, 9, 0), to: now, kind: "open", filters: fromUS, passes: inUS},
			{name: "a country by day, any event", by: day, from: utc(8, 20, 0, 0), to: utc(9, 20, 0, 0), filters: fromUS, passes: inUS},
			{name: "people of a plan by week", by: week, from: utc(2, 11, 9, 0), to: now, kind: "open", filters: planProGroups(), passes: func(d did) bool { return d.pro }},
			{name: "the event's filter by week", by: week, from: utc(2, 11, 9, 0), to: now, kind: "open", eventFromUS: true},
			{name: "any event with a filter by month", by: month, from: start, to: now, eventFromUS: true},
		} {
			t.Run(tz+", "+c.name, func(t *testing.T) {
				// A period is its first date.
				periodOf := func(at time.Time) time.Time {
					y, m, d := at.In(loc).Date()
					date := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
					if c.by == week {
						return date.AddDate(0, 0, -(int(date.Weekday())+6)%7)
					}
					if c.by == month {
						return date.AddDate(0, 0, 1-d)
					}
					return date
				}
				move := func(period time.Time, by int) time.Time {
					if c.by == month {
						return period.AddDate(0, by, 0)
					}
					if c.by == week {
						by *= 7
					}
					return period.AddDate(0, 0, by)
				}
				first := map[string]time.Time{}
				active := map[time.Time]map[string]bool{}
				for _, d := range log {
					if d.bot && !c.withBots || c.kind != "" && d.kind != c.kind || c.eventFromUS && d.country != "US" {
						continue
					}
					if at, ok := first[d.person]; !ok || d.at.Before(at) {
						first[d.person] = d.at
					}
					if c.passes != nil && !c.passes(d) {
						continue
					}
					p := periodOf(d.at)
					if active[p] == nil {
						active[p] = map[string]bool{}
					}
					active[p][d.person] = true
				}
				var want []string
				since := now
				for _, at := range first {
					if at.Before(since) {
						since = at
					}
				}
				for p := periodOf(c.from); !p.After(periodOf(c.to.Add(-time.Millisecond))); p = move(p, 1) {
					var isNew, back, stayed, lost int
					for person := range active[p] {
						switch {
						case periodOf(first[person]).Equal(p):
							isNew++
						case active[move(p, -1)][person]:
							stayed++
						default:
							back++
						}
					}
					for person := range active[move(p, -1)] {
						if !active[p][person] {
							lost++
						}
					}
					// The first moment of the date, which isn't 0:00 where the clocks skip that.
					at := time.Date(p.Year(), p.Month(), p.Day(), 12, 0, 0, 0, loc)
					for at.Add(-30*time.Minute).Day() == p.Day() {
						at = at.Add(-30 * time.Minute)
					}
					line := fmt.Sprintf("%s: %d new, %d back, %d stayed", p.Format("2 Jan"), isNew, back, stayed)
					if at.Hour() != 0 || at.Minute() != 0 {
						line = at.Format("15:04 ") + line
					}
					if periodOf(now).After(p) {
						line += fmt.Sprintf(", %d lost", lost)
					}
					want = append(want, line)
				}
				want = append(want, "since "+since.In(loc).Format("2 Jan 2006 15:04"))

				req := newAndLostReq(c.kind)
				req.SetTimezone(tz)
				req.SetGranularity(c.by)
				req.SetTimeRange(statsRange(c.from, c.to))
				req.GetSpec().SetIncludeBots(c.withBots)
				req.GetSpec().SetFilterGroups(c.filters)
				if c.eventFromUS {
					req.GetSpec().GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{equals("$country", "US")})
				}
				got := strings.Split(newAndLost(t, e, "acme", req, now), "\n")
				for i := range max(len(got), len(want)) {
					g, w := "nothing", "nothing"
					if i < len(got) {
						g = got[i]
					}
					if i < len(want) {
						w = want[i]
					}
					if g != w {
						t.Errorf("line %d: got  %s\nwant %s", i, g, w)
					}
				}
			})
		}
	}
}
