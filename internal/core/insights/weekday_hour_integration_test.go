package insights_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func weekdayHourReq(kind, tz string, agg insightsv1.AggregationType, from, to time.Time) *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build(), Aggregation: agg.Enum(),
			}.Build()},
		}.Build(),
		TimeRange:   statsRange(from, to),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		Timezone:    proto.String(tz),
	}.Build()
}

// visit is an event of a naive count.
type visit struct {
	at         time.Time
	user, from string
	bot        uint8
}

// Each square is the average that a count of its own finds: it walks the range minute by minute, puts every
// event in the hour that the clock on the wall shows, and leaves out an hour that lacks a minute.
func TestIntegration_WeekdayHourMatchesACount(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouseIST(t)
	seedVisits(t.Context(), t, ch, "acme")
	seedVisits(t.Context(), t, ch, "other")
	rows, err := ch.Conn.Query(t.Context(), `SELECT occur_time, distinct_id, country, toUInt8(bot) FROM events
		WHERE project_id = 'acme' AND kind = 'page_view'`)
	if err != nil {
		t.Fatal(err)
	}
	var visits []visit
	for rows.Next() {
		var v visit
		if err := rows.Scan(&v.at, &v.user, &v.from, &v.bot); err != nil {
			t.Fatal(err)
		}
		visits = append(visits, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	total, users := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	for _, tc := range []struct {
		name, tz, from, to, now string
		until                   string // the last instant that counts, when it isn't to
		rollup                  bool
		skipped, twice          int // the hour of a Sunday that the clocks skip, or that comes twice, or -1
	}{
		{name: "four weeks", tz: "UTC", from: "2026-03-02 00:00:00", to: "2026-03-30 00:00:00", now: "2026-04-10 00:00:00", rollup: true, skipped: -1, twice: -1},
		{name: "until now, from 10:20 on", tz: "Asia/Kolkata", from: "2026-03-10 10:20:00", to: "2026-03-18 15:20:00", now: "2026-03-18 15:20:00", rollup: true, skipped: -1, twice: -1},
		{name: "an end after now", tz: "Asia/Kolkata", from: "2026-03-10 00:00:00", to: "2026-03-19 00:00:00", now: "2026-03-18 15:20:00", until: "2026-03-18 15:20:00", rollup: true, skipped: -1, twice: -1},
		// The app ends a week a millisecond early, and its last hour counts all the same.
		{name: "an end as the app sends it", tz: "Asia/Kolkata", from: "2026-03-09 00:00:00", to: "2026-03-22 23:59:59.999", now: "2026-04-10 00:00:00", until: "2026-03-23 00:00:00", rollup: true, skipped: -1, twice: -1},
		{name: "the clocks go forward", tz: "America/New_York", from: "2026-03-01 00:00:00", to: "2026-03-22 00:00:00", now: "2026-04-10 00:00:00", rollup: true, skipped: 2, twice: -1},
		{name: "the clocks go back", tz: "Australia/Sydney", from: "2026-03-22 00:00:00", to: "2026-04-12 00:00:00", now: "2026-04-20 00:00:00", rollup: true, skipped: -1, twice: 2},
		{name: "a zone 45 minutes off", tz: "Asia/Kathmandu", from: "2026-03-10 00:00:00", to: "2026-03-19 23:59:59.999", now: "2026-04-10 00:00:00", until: "2026-03-20 00:00:00", skipped: -1, twice: -1},
	} {
		loc, err := time.LoadLocation(tc.tz)
		if err != nil {
			t.Fatal(err)
		}
		local := func(s string) time.Time {
			t.Helper()
			at, err := time.ParseInLocation("2006-01-02 15:04:05", s, loc)
			if err != nil {
				t.Fatal(err)
			}
			return at
		}
		from, to, now := local(tc.from), local(tc.to), local(tc.now)
		until := to
		if tc.until != "" {
			until = local(tc.until)
		}
		// An hour is its date and its number, and its offset too, since one can come twice.
		type hour struct {
			date      string
			n, offset int
		}
		hourOf := func(at time.Time) hour {
			at = at.In(loc)
			_, offset := at.Zone()
			return hour{at.Format("2006-01-02"), at.Hour(), offset}
		}
		minutes, weekday := map[hour]int{}, map[hour]int{}
		for at := from; at.Before(until); at = at.Add(time.Minute) {
			h := hourOf(at)
			minutes[h]++
			weekday[h] = (int(at.In(loc).Weekday()) + 6) % 7 // from Monday
		}

		for _, m := range []struct {
			name             string
			agg              insightsv1.AggregationType
			cookieless, bots bool
			country          string
		}{
			{name: "events", agg: total},
			{name: "people", agg: users},
			{name: "people with cookieless visitors and bots", agg: users, cookieless: true, bots: true},
			{name: "events from Germany", agg: total, country: "DE"},
		} {
			events, people := map[hour]float64{}, map[hour]map[string]bool{}
			for _, v := range visits {
				if v.at.Before(from) || !v.at.Before(until) || v.bot == 1 && !m.bots || m.country != "" && v.from != m.country {
					continue
				}
				h := hourOf(v.at)
				events[h]++
				if m.cookieless || !strings.HasPrefix(v.user, "cookieless-") {
					if people[h] == nil {
						people[h] = map[string]bool{}
					}
					people[h][v.user] = true
				}
			}
			var sums [7 * 24]float64
			var counts [7 * 24]int32
			for h, n := range minutes {
				if n != 60 {
					continue
				}
				i := weekday[h]*24 + h.n
				counts[i]++
				if m.agg == users {
					sums[i] += float64(len(people[h]))
				} else {
					sums[i] += events[h]
				}
			}

			for _, rollup := range []bool{false, true} {
				name := tc.name + ", " + m.name + ", from events"
				if rollup {
					name = tc.name + ", " + m.name + ", with the rollup"
				}
				t.Run(name, func(t *testing.T) {
					req := weekdayHourReq("page_view", tc.tz, m.agg, from, to)
					req.GetSpec().SetIncludeCookieless(m.cookieless)
					req.GetSpec().SetIncludeBots(m.bots)
					if m.country != "" {
						req.GetSpec().GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{equals("$country", m.country)})
					}
					if serves := insights.Rollup30mServes(req, now); serves != (tc.rollup && m.country == "") {
						t.Fatalf("the rollup serves it: %v", serves)
					}
					resp, err := insights.ExecuteQuery(t.Context(), insights.NewExecutor(ch.Conn, insights.WithRollup30m(rollup)), "acme", req, now)
					if err != nil {
						t.Fatal(err)
					}
					squares := resp.GetWeekdayHour().GetHours()
					if len(squares) != 7*24 {
						t.Fatalf("%d squares", len(squares))
					}
					var most float64
					for i, s := range squares {
						if s.GetWeekday() != int32(i/24+1) || s.GetHour() != int32(i%24) {
							t.Fatalf("square %d is weekday %d, hour %d", i, s.GetWeekday(), s.GetHour())
						}
						want := sums[i] / float64(counts[i])
						if s.GetHourCount() != counts[i] || s.HasValue() != (counts[i] > 0) || counts[i] > 0 && math.Abs(s.GetValue()-want) > 1e-9 {
							t.Errorf("weekday %d, hour %d: %v on average of %d, want %v of %d", i/24+1, i%24, s.GetValue(), s.GetHourCount(), want, counts[i])
						}
						most = max(most, s.GetValue())
					}
					if most == 0 {
						t.Fatal("nobody came, so this compares nothing")
					}
					other := squares[6*24+12].GetHourCount() // Sunday 12:00
					if n := tc.skipped; n >= 0 && squares[6*24+n].GetHourCount() != other-1 {
						t.Errorf("%d Sundays have an hour that the clocks skipped on one of %d", squares[6*24+n].GetHourCount(), other)
					}
					if n := tc.twice; n >= 0 && squares[6*24+n].GetHourCount() != other+1 {
						t.Errorf("an hour that came twice counts %d times on %d Sundays", squares[6*24+n].GetHourCount(), other)
					}
				})
			}
		}
	}
}

// An hour without events is a 0 in the average, a range without a whole hour has no averages at all, and an event
// whose name is left open counts whoever did anything once.
func TestIntegration_WeekdayHourWithFewEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	monday := utc(3, 2, 0, 0)
	insertActions(t, ch.Conn, "acme",
		action{kind: "buy", user: "ann", at: monday.Add(10 * time.Hour)},
		action{kind: "buy", user: "ann", at: monday.Add(10*time.Hour + 59*time.Minute)},
		action{kind: "view", user: "ann", at: monday.Add(10*time.Hour + 5*time.Minute)},
		action{kind: "buy", user: "bob", at: monday.Add(11 * time.Hour)})
	total, users := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	for _, rollup := range []bool{false, true} {
		e := insights.NewExecutor(ch.Conn, insights.WithRollup30m(rollup))
		ask := func(kind string, agg insightsv1.AggregationType, from, to time.Time) []*insightsv1.WeekdayHour {
			t.Helper()
			resp, err := insights.ExecuteQuery(t.Context(), e, "acme", weekdayHourReq(kind, "", agg, from, to), utc(4, 1, 0, 0))
			if err != nil {
				t.Fatal(err)
			}
			if n := len(resp.GetWeekdayHour().GetHours()); n != 7*24 {
				t.Fatalf("%d squares", n)
			}
			return resp.GetWeekdayHour().GetHours()
		}
		for _, tc := range []struct {
			kind string
			agg  insightsv1.AggregationType
			want map[int]float64
		}{
			{"buy", total, map[int]float64{10: 1, 11: 0.5}},
			{"buy", users, map[int]float64{10: 0.5, 11: 0.5}},
			{"", total, map[int]float64{10: 1.5, 11: 0.5}},
			{"", users, map[int]float64{10: 0.5, 11: 0.5}},
			{"refund", total, nil},
		} {
			for i, s := range ask(tc.kind, tc.agg, monday, monday.AddDate(0, 0, 14)) {
				if !s.HasValue() || s.GetValue() != tc.want[i] || s.GetHourCount() != 2 {
					t.Errorf("rollup %v, %q, %s, square %d: %v of %d, want %v of 2", rollup, tc.kind, tc.agg, i, s.GetValue(), s.GetHourCount(), tc.want[i])
				}
			}
		}
		for i, s := range ask("buy", total, monday.Add(10*time.Hour+time.Minute), monday.Add(11*time.Hour+59*time.Minute)) {
			if s.HasValue() || s.GetHourCount() != 0 {
				t.Errorf("rollup %v, no whole hour: square %d is %v of %d", rollup, i, s.GetValue(), s.GetHourCount())
			}
		}
	}
}
