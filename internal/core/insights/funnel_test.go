package insights_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/core/insights"
)

var ctx = context.Background()

// peopleConn answers a funnel's query for step times with people, and the one for its counts with nobody.
type peopleConn struct {
	driver.Conn
	people *peopleRows
}

func (c peopleConn) Query(_ context.Context, sql string, _ ...any) (driver.Rows, error) {
	if strings.Contains(sql, "step_matches") {
		return c.people, nil
	}
	return &peopleRows{}, nil
}

// peopleRows is a row of events for each of left people. It counts whose were still in memory once the next was due.
type peopleRows struct {
	driver.Rows
	left, kept int
	events     weak.Pointer[time.Time]
}

func (r *peopleRows) Next() bool {
	runtime.GC()
	if r.events.Value() != nil {
		r.kept++
	}
	r.left--
	return r.left >= 0
}

func (r *peopleRows) Scan(dest ...any) error {
	times, steps := make([]time.Time, 1000), make([]int64, 1000)
	r.events = weak.Make(&times[0])
	*dest[1].(*[]time.Time), *dest[2].(*[]int64) = times, steps
	return nil
}

func (r *peopleRows) Err() error   { return nil }
func (r *peopleRows) Close() error { return nil }

// Everybody's events together can be more than a server's memory.
func TestFunnelTimingHoldsOnePersonsEvents(t *testing.T) {
	people := &peopleRows{left: 3}
	req := funnelReq(0, funnelStep("sign_up"), funnelStep("purchase"))
	if _, err := insights.ExecuteQuery(ctx, insights.NewExecutor(peopleConn{people: people}), "p", req, utc(3, 20, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if people.left != -1 || people.kept != 0 {
		t.Errorf("%d people weren't read, and the events of %d were still in memory once the next was due", people.left+1, people.kept)
	}
}

// valueConn answers a split funnel's query for step times with somebody for each of values, who took both steps.
type valueConn struct {
	driver.Conn
	values []string
}

func (c valueConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	return &valueRows{values: c.values}, nil
}

type valueRows struct {
	peopleRows
	values []string
	value  string
}

func (r *valueRows) Next() bool {
	if len(r.values) == 0 {
		return false
	}
	r.value, r.values = r.values[0], r.values[1:]
	return true
}

func (r *valueRows) Scan(dest ...any) error {
	at := utc(3, 4, 0, 0)
	*dest[1].(*[]time.Time), *dest[2].(*[]int64) = []time.Time{at, at.Add(time.Minute)}, []int64{0, 1}
	*dest[3].(*string) = r.value
	return nil
}

// Everybody can have a value of their own, and a chart shows a few of them.
func TestFunnelTimingHoldsTheValuesShown(t *testing.T) {
	q, err := insights.BuildFunnelTimingQuery(splitFunnel(funnelReq(0, funnelStep("sign_up"), funnelStep("purchase")), 2, "via"), "p", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e := insights.NewExecutor(valueConn{values: []string{"ad", "post", "email", "ad", "search"}})
	rows, err := e.QueryFunnelTiming(ctx, "p", q, map[string]bool{"ad": true, "email": true, "$others": true})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprint(r.Breakdowns, r.StepIndex, r.Value))
	}
	if want := []string{"[ad] 0 2", "[ad] 1 2", "[email] 0 1", "[email] 1 1"}; !slices.Equal(got, want) {
		t.Errorf("got the times of %q, want %q", got, want)
	}
}

func TestFunnelTimingSample(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	users := make([]insights.FunnelUserEvents, 257)
	for i := range users {
		delta := time.Duration(256-i) * 250 * time.Millisecond
		users[i] = insights.FunnelUserEvents{
			Times:       []time.Time{start, start.Add(delta)},
			StepMatches: []int64{0, 1},
		}
	}
	rows, err := insights.ComputeFunnelTiming(users, []string{"cart", "purchase"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	series, err := insights.GroupFunnelSeries(ctx, rows, nil)
	if err != nil {
		t.Fatal(err)
	}
	timing := series[0].GetSteps()[1].GetTiming()
	sample := timing.GetSampleSeconds()
	if len(sample) != 128 || !slices.IsSorted(sample) {
		t.Fatalf("want 128 sorted sample values, got %v", sample)
	}
	if sample[0] != 0 || sample[1] != 0.5 || sample[127] != 64 {
		t.Errorf("sample lost its endpoints or subsecond precision: %v", sample)
	}
	var total int64
	for _, bucket := range timing.GetDistribution() {
		total += bucket.GetCount()
	}
	if total != int64(len(users)) || timing.GetMedian().AsDuration() != 32*time.Second {
		t.Errorf("summary must cover all converters, got count %d and median %v", total, timing.GetMedian())
	}
}

func TestComputeFunnelTiming(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(1 * time.Hour)
	t2 := t0.Add(3 * time.Hour)

	users := []insights.FunnelUserEvents{
		{
			// User completes all 3 steps: signup(t0), cart(t1), purchase(t2)
			UserKey:     "user-1",
			Times:       []time.Time{t0, t1, t2},
			StepMatches: []int64{0, 1, 2},
		},
		{
			// User completes only step 0 and 1
			UserKey:     "user-2",
			Times:       []time.Time{t0, t1},
			StepMatches: []int64{0, 1},
		},
		{
			// User completes only step 0
			UserKey:     "user-3",
			Times:       []time.Time{t0},
			StepMatches: []int64{0},
		},
	}

	kinds := []string{"signup", "cart", "purchase"}
	rows, err := insights.ComputeFunnelTiming(users, kinds, 0, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(rows) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(rows))
	}

	// Step 0: all 3 users
	if rows[0].Value != 3 {
		t.Errorf("step 0 count: got %v, want 3", rows[0].Value)
	}
	if rows[0].EventKind != "signup" {
		t.Errorf("step 0 kind: got %v, want signup", rows[0].EventKind)
	}
	if rows[0].Timing != nil {
		t.Errorf("step 0 timing should be nil (entry step), got %+v", rows[0].Timing)
	}

	// Step 1: user-1 and user-2 (both 1 hour from step 0)
	if rows[1].Value != 2 {
		t.Errorf("step 1 count: got %v, want 2", rows[1].Value)
	}
	if rows[1].Timing.Avg != 3600*time.Second {
		t.Errorf("step 1 avg time: got %v, want 3600s", rows[1].Timing.Avg)
	}
	if rows[1].Timing.Median != 3600*time.Second {
		t.Errorf("step 1 median: got %v, want 3600s", rows[1].Timing.Median)
	}
	if rows[1].Timing.P95 != 3600*time.Second {
		t.Errorf("step 1 p95: got %v, want 3600s", rows[1].Timing.P95)
	}
	// Both deltas land in bucket 5 (1-6h, since 3600s == lower bound of "1-6h" and exclusive upper of "15-60m").
	wantStep1Dist := []int64{0, 0, 0, 0, 0, 2, 0, 0}
	for i, w := range wantStep1Dist {
		if rows[1].Timing.Distribution[i] != w {
			t.Errorf("step 1 bucket %d: got %d, want %d", i, rows[1].Timing.Distribution[i], w)
		}
	}

	// Step 2: only user-1 (2 hours from step 1)
	if rows[2].Value != 1 {
		t.Errorf("step 2 count: got %v, want 1", rows[2].Value)
	}
	if rows[2].Timing.Avg != 7200*time.Second {
		t.Errorf("step 2 avg time: got %v, want 7200s", rows[2].Timing.Avg)
	}
	if rows[2].Timing.Median != 7200*time.Second {
		t.Errorf("step 2 median: got %v, want 7200s", rows[2].Timing.Median)
	}
	if rows[2].Timing.P95 != 7200*time.Second {
		t.Errorf("step 2 p95: got %v, want 7200s", rows[2].Timing.P95)
	}
}

func TestComputeFunnelTiming_ConversionWindow(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(30 * time.Minute)
	t2 := t0.Add(2 * time.Hour) // exceeds 1-hour window from t0

	users := []insights.FunnelUserEvents{
		{
			UserKey:     "user-1",
			Times:       []time.Time{t0, t1, t2},
			StepMatches: []int64{0, 1, 2},
		},
	}

	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b", "c"}, 3600, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Step 0 and 1 within window, step 2 exceeds it
	if rows[0].Value != 1 {
		t.Errorf("step 0: got %v, want 1", rows[0].Value)
	}
	if rows[1].Value != 1 {
		t.Errorf("step 1: got %v, want 1", rows[1].Value)
	}
	if rows[2].Value != 0 {
		t.Errorf("step 2: got %v, want 0 (outside window)", rows[2].Value)
	}
}

func TestComputeFunnelTiming_WindowExactBoundary(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(1 * time.Hour) // exactly at window boundary

	users := []insights.FunnelUserEvents{
		{
			UserKey:     "user-1",
			Times:       []time.Time{t0, t1},
			StepMatches: []int64{0, 1},
		},
	}

	// Window is 3600s. Step 1 is exactly 3600s after step 0.
	// windowFunnel uses <=, our Go logic uses > (strictly greater), so exact boundary is included.
	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, 3600, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rows[1].Value != 1 {
		t.Errorf("step 1 at exact boundary: got %v, want 1 (should be included)", rows[1].Value)
	}
}

// Somebody who starts several times is timed by the first try that gets as far as any of theirs, since the counts take
// the furthest one.
func TestComputeFunnelTiming_LaterTry(t *testing.T) {
	const minute = time.Minute
	for _, tc := range []struct {
		name  string
		steps []int64
		after []time.Duration
		want  []time.Duration // from each step to the next one
	}{
		{"the first try is late", []int64{0, 0, 1, 2}, []time.Duration{0, 50 * minute, 70 * minute, 80 * minute}, []time.Duration{20 * minute, 10 * minute}},
		{"the first try is enough", []int64{0, 0, 1, 2}, []time.Duration{0, 10 * minute, 20 * minute, 50 * minute}, []time.Duration{20 * minute, 30 * minute}},
		{"two tries get as far", []int64{0, 1, 0, 1}, []time.Duration{0, 10 * minute, 120 * minute, 125 * minute}, []time.Duration{10 * minute}},
		{"the second gets further", []int64{0, 1, 0, 1, 2}, []time.Duration{0, 10 * minute, 120 * minute, 125 * minute, 130 * minute}, []time.Duration{5 * minute, 5 * minute}},
		{"of the tries that get there, the first", []int64{0, 0, 0, 1}, []time.Duration{0, 65 * minute, 90 * minute, 120 * minute}, []time.Duration{55 * minute}},
		{"exactly in time", []int64{0, 0, 1}, []time.Duration{0, 10 * minute, 60 * minute}, []time.Duration{60 * minute}},
		{"no try gets anywhere", []int64{0, 1, 0, 1}, []time.Duration{0, 61 * minute, 100 * minute, 161 * minute}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Date(2026, 3, 4, 10, 0, 0, 0, time.UTC)
			person := insights.FunnelUserEvents{StepMatches: tc.steps}
			for _, after := range tc.after {
				person.Times = append(person.Times, start.Add(after))
			}
			rows, err := insights.ComputeFunnelTiming([]insights.FunnelUserEvents{person}, []string{"a", "b", "c"}, 3600, 0)
			if err != nil {
				t.Fatal(err)
			}
			var got []time.Duration
			for _, row := range rows[1:] {
				if row.Value == 1 {
					got = append(got, row.Timing.Avg)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// Without a limit the first try always gets the furthest, so its times are the ones to show.
func TestComputeFunnelTiming_WithoutALimitItIsTheFirstTry(t *testing.T) {
	random := rand.New(rand.NewPCG(5, 6))
	start := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	kinds := []string{"a", "b", "c", "d"}
	for range 2000 {
		person := insights.FunnelUserEvents{}
		moments := make([]int, random.IntN(12))
		for i := range moments {
			moments[i] = random.IntN(15) // several at the same time now and then
		}
		slices.Sort(moments)
		for _, n := range moments {
			person.Times = append(person.Times, start.Add(time.Duration(n)*time.Hour))
			person.StepMatches = append(person.StepMatches, random.Int64N(int64(len(kinds))))
		}
		var want []time.Duration
		var last time.Time
		next := int64(0)
		for i, step := range person.StepMatches {
			if step == next {
				if step > 0 {
					want = append(want, person.Times[i].Sub(last))
				}
				last = person.Times[i]
				next++
			}
		}
		for _, windowSec := range []int64{0, 24 * 60 * 60} { // none, and the length of the range
			rows, err := insights.ComputeFunnelTiming([]insights.FunnelUserEvents{person}, kinds, windowSec, 0)
			if err != nil {
				t.Fatal(err)
			}
			var got []time.Duration
			for _, row := range rows[1:] {
				if row.Value == 1 {
					got = append(got, row.Timing.Avg)
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("steps %v at %v within %d s: got %v, want %v", person.StepMatches, moments, windowSec, got, want)
			}
		}
	}
}

func TestComputeFunnelTiming_GreedyOutOfOrderSteps(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(1 * time.Hour)
	t2 := t0.Add(2 * time.Hour)

	users := []insights.FunnelUserEvents{
		{
			// Events: [step1_match, step0_match, step1_match]
			// Greedy walk: skip step1@t0, match step0@t1, match step1@t2
			UserKey:     "user-1",
			Times:       []time.Time{t0, t1, t2},
			StepMatches: []int64{1, 0, 1},
		},
	}

	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, 0, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rows[0].Value != 1 {
		t.Errorf("step 0: got %v, want 1", rows[0].Value)
	}
	if rows[1].Value != 1 {
		t.Errorf("step 1: got %v, want 1", rows[1].Value)
	}
	// Time from step 0 (t1) to step 1 (t2) = 1 hour
	if rows[1].Timing.Avg != 3600*time.Second {
		t.Errorf("step 1 avg time: got %v, want 3600", rows[1].Timing.Avg)
	}
}

func TestComputeFunnelTiming_NoUsers(t *testing.T) {
	rows, err := insights.ComputeFunnelTiming(nil, []string{"a", "b"}, 0, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}
	if rows[0].Value != 0 || rows[1].Value != 0 {
		t.Errorf("expected zero counts for no users, got %v, %v", rows[0].Value, rows[1].Value)
	}
}

func TestComputeFunnelTiming_NoUsersWithBreakdowns(t *testing.T) {
	rows, err := insights.ComputeFunnelTiming(nil, []string{"a", "b"}, 0, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}
	if rows[0].Value != 0 || rows[1].Value != 0 {
		t.Errorf("expected zero counts, got %v, %v", rows[0].Value, rows[1].Value)
	}
	// With numBreakdowns=1, the sentinel path produces a single empty breakdown string.
	if len(rows[0].Breakdowns) != 1 || rows[0].Breakdowns[0] != "" {
		t.Errorf("expected single empty breakdown, got %v", rows[0].Breakdowns)
	}
}

func TestComputeFunnelTiming_EmptyKindsReturnsError(t *testing.T) {
	if _, err := insights.ComputeFunnelTiming(nil, nil, 0, 0); err == nil {
		t.Fatal("expected error for empty kinds")
	}
}

func TestComputeFunnelTiming_MismatchedArraysReturnsError(t *testing.T) {
	users := []insights.FunnelUserEvents{
		{
			UserKey:     "user-1",
			Times:       []time.Time{time.Now(), time.Now()},
			StepMatches: []int64{0}, // length 1 vs 2
		},
	}

	if _, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, 0, 0); err == nil {
		t.Fatal("expected error for mismatched array lengths")
	}
}

// TestComputeFunnelTiming_NegativeWindowReturnsError pins the windowSec < 0 guard.
// Protovalidate enforces gte: 1s for RPC callers, but workers/scripts/tests bypass
// the interceptor. Without this guard, a negative windowSec would produce a negative
// windowDur and silently disable the conversion-window check (windowDur > 0).
func TestComputeFunnelTiming_NegativeWindowReturnsError(t *testing.T) {
	if _, err := insights.ComputeFunnelTiming(nil, []string{"a"}, -1, 0); err == nil {
		t.Fatal("expected error for negative windowSec")
	}
}

func TestComputeFunnelTiming_WithBreakdowns(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(1 * time.Hour)
	t2 := t0.Add(2 * time.Hour)

	users := []insights.FunnelUserEvents{
		// US users: both complete both steps
		{UserKey: "user-1", Times: []time.Time{t0, t1}, StepMatches: []int64{0, 1}, Breakdowns: []string{"US"}},
		{UserKey: "user-2", Times: []time.Time{t0, t1}, StepMatches: []int64{0, 1}, Breakdowns: []string{"US"}},
		// DE user: only completes step 0
		{UserKey: "user-3", Times: []time.Time{t0}, StepMatches: []int64{0}, Breakdowns: []string{"DE"}},
		// DE user: completes both steps (2-hour gap)
		{UserKey: "user-4", Times: []time.Time{t0, t2}, StepMatches: []int64{0, 1}, Breakdowns: []string{"DE"}},
	}

	kinds := []string{"signup", "purchase"}
	rows, err := insights.ComputeFunnelTiming(users, kinds, 0, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 2 breakdowns x 2 steps = 4 rows; insertion order: US first, then DE.
	if len(rows) != 4 {
		t.Fatalf("expected 4 rows, got %d", len(rows))
	}

	// US step 0
	if rows[0].Breakdowns[0] != "US" || rows[0].EventKind != "signup" {
		t.Errorf("row 0: got breakdown=%v kind=%v", rows[0].Breakdowns, rows[0].EventKind)
	}
	if rows[0].Value != 2 {
		t.Errorf("US step 0 count: got %v, want 2", rows[0].Value)
	}

	// US step 1: 2 users, avg = 3600s
	if rows[1].Breakdowns[0] != "US" || rows[1].EventKind != "purchase" {
		t.Errorf("row 1: got breakdown=%v kind=%v", rows[1].Breakdowns, rows[1].EventKind)
	}
	if rows[1].Value != 2 {
		t.Errorf("US step 1 count: got %v, want 2", rows[1].Value)
	}
	if rows[1].Timing.Avg != 3600*time.Second {
		t.Errorf("US step 1 avg: got %v, want 3600", rows[1].Timing.Avg)
	}

	// DE step 0: 2 users
	if rows[2].Breakdowns[0] != "DE" || rows[2].EventKind != "signup" {
		t.Errorf("row 2: got breakdown=%v kind=%v", rows[2].Breakdowns, rows[2].EventKind)
	}
	if rows[2].Value != 2 {
		t.Errorf("DE step 0 count: got %v, want 2", rows[2].Value)
	}

	// DE step 1: 1 user (user-4), avg = 7200s
	if rows[3].Breakdowns[0] != "DE" || rows[3].EventKind != "purchase" {
		t.Errorf("row 3: got breakdown=%v kind=%v", rows[3].Breakdowns, rows[3].EventKind)
	}
	if rows[3].Value != 1 {
		t.Errorf("DE step 1 count: got %v, want 1", rows[3].Value)
	}
	if rows[3].Timing.Avg != 7200*time.Second {
		t.Errorf("DE step 1 avg: got %v, want 7200", rows[3].Timing.Avg)
	}
}

// An event that matches several steps can't be two of them: its entries come with the last step first.
func TestComputeFunnelTiming_SameKindSteps(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(1 * time.Hour)

	users := []insights.FunnelUserEvents{
		{UserKey: "once", Times: []time.Time{t0, t0}, StepMatches: []int64{1, 0}},
		{UserKey: "twice", Times: []time.Time{t0, t0, t1, t1}, StepMatches: []int64{1, 0, 1, 0}},
	}

	rows, err := insights.ComputeFunnelTiming(users, []string{"page_view", "page_view"}, 0, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rows[0].Value != 2 || rows[1].Value != 1 || rows[1].Timing.Avg != time.Hour {
		t.Errorf("got %v and %v people, %v apart, want 2 and 1, an hour apart", rows[0].Value, rows[1].Value, rows[1].Timing.Avg)
	}
}

func TestComputeFunnelTiming_WithBreakdownsAndWindow(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)

	users := []insights.FunnelUserEvents{
		// US: completes within 1-hour window
		{UserKey: "u1", Times: []time.Time{t0, t0.Add(30 * time.Minute)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"US"}},
		// DE: step 1 exceeds the 1-hour window, so the user counts at step 0 only
		{UserKey: "u2", Times: []time.Time{t0, t0.Add(2 * time.Hour)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"DE"}},
	}

	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, 3600, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("expected 4 rows (2 breakdowns x 2 steps), got %d", len(rows))
	}
	// US step 1: completed
	if rows[1].Value != 1 {
		t.Errorf("US step 1: got %v, want 1", rows[1].Value)
	}
	// DE step 1: window exceeded
	if rows[3].Value != 0 {
		t.Errorf("DE step 1: got %v, want 0 (window exceeded)", rows[3].Value)
	}
}

func TestComputeFunnelTiming_MultiBreakdowns(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)

	users := []insights.FunnelUserEvents{
		{UserKey: "u1", Times: []time.Time{t0, t0.Add(time.Hour)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"US", "Chrome"}},
		{UserKey: "u2", Times: []time.Time{t0, t0.Add(time.Hour)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"US", "Safari"}},
	}

	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, 0, 2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 2 distinct breakdown combos x 2 steps = 4 rows
	if len(rows) != 4 {
		t.Fatalf("expected 4 rows, got %d", len(rows))
	}
	if rows[0].Breakdowns[0] != "US" || rows[0].Breakdowns[1] != "Chrome" {
		t.Errorf("row 0: expected [US Chrome], got %v", rows[0].Breakdowns)
	}
	if rows[2].Breakdowns[0] != "US" || rows[2].Breakdowns[1] != "Safari" {
		t.Errorf("row 2: expected [US Safari], got %v", rows[2].Breakdowns)
	}
}

// TestComputeFunnelTiming_EmptyStringBreakdownNoCollision verifies that a user with
// an empty-string breakdown value does not collide with the zero-user sentinel path.
func TestComputeFunnelTiming_EmptyStringBreakdownNoCollision(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Second)

	users := []insights.FunnelUserEvents{
		{
			UserKey:     "u1",
			Times:       []time.Time{t0, t1},
			StepMatches: []int64{0, 1},
			Breakdowns:  []string{""},
		},
	}

	rows, err := insights.ComputeFunnelTiming(users, []string{"sign_up", "purchase"}, 0, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}
	// The user converted through both steps.
	if rows[0].Value != 1 {
		t.Errorf("step 0: expected count 1, got %v", rows[0].Value)
	}
	if rows[1].Value != 1 {
		t.Errorf("step 1: expected count 1, got %v", rows[1].Value)
	}
	if rows[0].Breakdowns[0] != "" {
		t.Errorf("step 0: expected empty-string breakdown, got %q", rows[0].Breakdowns[0])
	}
}

func TestComputeFunnelTiming_BreakdownLengthMismatch(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)

	users := []insights.FunnelUserEvents{
		{UserKey: "u1", Times: []time.Time{t0}, StepMatches: []int64{0}, Breakdowns: []string{"US"}},
		{UserKey: "u2", Times: []time.Time{t0}, StepMatches: []int64{0}, Breakdowns: []string{"DE", "Chrome"}},
	}

	if _, err := insights.ComputeFunnelTiming(users, []string{"a"}, 0, 1); err == nil {
		t.Fatal("expected error for mismatched breakdown lengths across users")
	}
}

func TestComputeFunnelTiming_MedianOddCount(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	// 3 users with step-1 conversion times: 60s, 120s, 180s
	users := []insights.FunnelUserEvents{
		{UserKey: "u1", Times: []time.Time{t0, t0.Add(60 * time.Second)}, StepMatches: []int64{0, 1}},
		{UserKey: "u2", Times: []time.Time{t0, t0.Add(120 * time.Second)}, StepMatches: []int64{0, 1}},
		{UserKey: "u3", Times: []time.Time{t0, t0.Add(180 * time.Second)}, StepMatches: []int64{0, 1}},
	}
	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	step1 := rows[1]
	if step1.Timing.Median != 120*time.Second {
		t.Errorf("median: got %v, want 120s", step1.Timing.Median)
	}
	if step1.Timing.P95 != 180*time.Second {
		t.Errorf("p95: got %v, want 180s", step1.Timing.P95)
	}
}

func TestComputeFunnelTiming_AvgSumPastInt64(t *testing.T) {
	t0 := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	users := []insights.FunnelUserEvents{
		{UserKey: "u1", Times: []time.Time{t0, t1}, StepMatches: []int64{0, 1}},
		{UserKey: "u2", Times: []time.Time{t0, t1}, StepMatches: []int64{0, 1}},
		{UserKey: "u3", Times: []time.Time{t0, t1}, StepMatches: []int64{0, 1}},
	}
	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rows[1].Timing.Avg, t1.Sub(t0); got != want {
		t.Errorf("avg: got %v, want %v", got, want)
	}
}

func TestComputeFunnelTiming_MedianEvenCount(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	// 4 users with step-1 conversion times: 60s, 120s, 180s, 240s, so median = (120+180)/2 = 150
	users := []insights.FunnelUserEvents{
		{UserKey: "u1", Times: []time.Time{t0, t0.Add(60 * time.Second)}, StepMatches: []int64{0, 1}},
		{UserKey: "u2", Times: []time.Time{t0, t0.Add(120 * time.Second)}, StepMatches: []int64{0, 1}},
		{UserKey: "u3", Times: []time.Time{t0, t0.Add(180 * time.Second)}, StepMatches: []int64{0, 1}},
		{UserKey: "u4", Times: []time.Time{t0, t0.Add(240 * time.Second)}, StepMatches: []int64{0, 1}},
	}
	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	step1 := rows[1]
	if step1.Timing.Median != 150*time.Second {
		t.Errorf("median: got %v, want 150s", step1.Timing.Median)
	}
	if step1.Timing.P95 != 240*time.Second {
		t.Errorf("p95: got %v, want 240s", step1.Timing.P95)
	}
}

func TestComputeFunnelTiming_DistributionBuckets(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	// One user per bucket: <30s, 30s-2m, 2-5m, 5-15m, 15-60m, 1-6h, 6-24h, 24h+
	deltaSecs := []float64{10, 60, 200, 600, 2000, 10000, 50000, 100000}
	users := make([]insights.FunnelUserEvents, len(deltaSecs))
	for i, d := range deltaSecs {
		users[i] = insights.FunnelUserEvents{
			UserKey:     "u" + string(rune('0'+i)),
			Times:       []time.Time{t0, t0.Add(time.Duration(d) * time.Second)},
			StepMatches: []int64{0, 1},
		}
	}
	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	dist := rows[1].Timing.Distribution
	if len(dist) != 8 {
		t.Fatalf("distribution length: got %d, want 8", len(dist))
	}
	for i, c := range dist {
		if c != 1 {
			t.Errorf("bucket %d: got %d, want 1", i, c)
		}
	}
}

func TestComputeFunnelTiming_StepZeroHasNoStats(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	users := []insights.FunnelUserEvents{
		{UserKey: "u1", Times: []time.Time{t0, t0.Add(60 * time.Second)}, StepMatches: []int64{0, 1}},
	}
	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	step0 := rows[0]
	if step0.Timing != nil {
		t.Errorf("step 0: Timing should be nil (entry step), got %+v", step0.Timing)
	}
}

func TestComputeFunnelTiming_NoConvertersStepHasZeroDistribution(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	// User only completes step 0; step 1 has count=0
	users := []insights.FunnelUserEvents{
		{UserKey: "u1", Times: []time.Time{t0}, StepMatches: []int64{0}},
	}
	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	step1 := rows[1]
	if step1.Timing == nil {
		t.Fatal("step 1: Timing should be non-nil even with zero converters")
	}
	if step1.Timing.Distribution == nil {
		t.Fatal("step 1 distribution: got nil, want zero-filled slice")
	}
	if len(step1.Timing.Distribution) != 8 {
		t.Errorf("step 1 distribution length: got %d, want 8", len(step1.Timing.Distribution))
	}
	for i, c := range step1.Timing.Distribution {
		if c != 0 {
			t.Errorf("bucket %d: got %d, want 0", i, c)
		}
	}
	if step1.Timing.Median != 0 {
		t.Errorf("zero-converter step median: got %v, want 0", step1.Timing.Median)
	}
	if step1.Timing.P95 != 0 {
		t.Errorf("zero-converter step p95: got %v, want 0", step1.Timing.P95)
	}
	if step1.Timing.Avg != 0 {
		t.Errorf("zero-converter step avg: got %v, want 0", step1.Timing.Avg)
	}
}

// TestComputeFunnelTiming_MidFunnelZeroConvertersHasZeroDistribution verifies that an
// intermediate (non-final) step with zero converters produces a non-nil Timing with an
// 8-element zero-filled Distribution, the same contract as the last step. Guards against
// step-position-dependent regressions that might handle the final step specially.
func TestComputeFunnelTiming_MidFunnelZeroConvertersHasZeroDistribution(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	// 3-step funnel; user only completes step 0, so step 1 (mid-funnel) and step 2 (last)
	// both have zero converters by greedy semantics.
	users := []insights.FunnelUserEvents{
		{UserKey: "u1", Times: []time.Time{t0}, StepMatches: []int64{0}},
	}
	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b", "c"}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(rows))
	}
	for _, idx := range []int{1, 2} {
		row := rows[idx]
		if row.Timing == nil {
			t.Fatalf("step %d: Timing should be non-nil with zero-filled Distribution", idx)
		}
		if len(row.Timing.Distribution) != 8 {
			t.Errorf("step %d distribution length: got %d, want 8", idx, len(row.Timing.Distribution))
		}
		for i, c := range row.Timing.Distribution {
			if c != 0 {
				t.Errorf("step %d bucket %d: got %d, want 0", idx, i, c)
			}
		}
	}
}

// TestComputeFunnelTiming_WindowTruncationPerBreakdownIsolatesTiming verifies that when
// the conversion window truncates some users in each breakdown group, the per-series
// timing stats reflect only that group's non-truncated users, without a cross-series leak.
func TestComputeFunnelTiming_WindowTruncationPerBreakdownIsolatesTiming(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	windowSec := int64(60) // 1-minute window

	users := []insights.FunnelUserEvents{
		// US: u1 within window (10s delta), u2 truncated (120s delta)
		{UserKey: "us-1", Times: []time.Time{t0, t0.Add(10 * time.Second)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"US"}},
		{UserKey: "us-2", Times: []time.Time{t0, t0.Add(120 * time.Second)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"US"}},
		// DE: d1 within window (50s delta), d2 truncated (180s delta)
		{UserKey: "de-1", Times: []time.Time{t0, t0.Add(50 * time.Second)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"DE"}},
		{UserKey: "de-2", Times: []time.Time{t0, t0.Add(180 * time.Second)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"DE"}},
	}

	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b"}, windowSec, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("expected 4 rows (2 breakdowns x 2 steps), got %d", len(rows))
	}

	var usStep1, deStep1 insights.FunnelRow
	for _, r := range rows {
		if r.StepIndex != 1 {
			continue
		}
		switch r.Breakdowns[0] {
		case "US":
			usStep1 = r
		case "DE":
			deStep1 = r
		}
	}

	// US: only u1 (10s) contributes to step 1; u2 truncated.
	if usStep1.Value != 1 {
		t.Errorf("US step 1 count: got %v, want 1 (u2 truncated)", usStep1.Value)
	}
	if usStep1.Timing.Avg != 10*time.Second {
		t.Errorf("US step 1 avg: got %v, want 10s (u2 must not contribute)", usStep1.Timing.Avg)
	}
	if usStep1.Timing.Median != 10*time.Second {
		t.Errorf("US step 1 median: got %v, want 10s", usStep1.Timing.Median)
	}

	// DE: only d1 (50s) contributes to step 1; d2 truncated.
	if deStep1.Value != 1 {
		t.Errorf("DE step 1 count: got %v, want 1 (d2 truncated)", deStep1.Value)
	}
	if deStep1.Timing.Avg != 50*time.Second {
		t.Errorf("DE step 1 avg: got %v, want 50s (d2 must not contribute)", deStep1.Timing.Avg)
	}
	if deStep1.Timing.Median != 50*time.Second {
		t.Errorf("DE step 1 median: got %v, want 50s", deStep1.Timing.Median)
	}

	// Sanity: stats must differ, since equality would suggest cross-series pollution.
	if usStep1.Timing.Avg == deStep1.Timing.Avg {
		t.Errorf("US and DE avg must differ; both = %v (cross-series leak?)", usStep1.Timing.Avg)
	}
}

// TestComputeFunnelTiming_PerBreakdownTimingConvergence verifies that median, p95, and
// the distribution histogram are computed independently per breakdown series, i.e. that
// stats do not pool across breakdown keys. Without per-series aggregation, the US median
// (which uses sub-second deltas) would be polluted by the DE deltas (multi-hour deltas)
// or vice versa, and the regression would not show in the count-or-avg-only assertions
// that earlier tests already check.
func TestComputeFunnelTiming_PerBreakdownTimingConvergence(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)

	users := []insights.FunnelUserEvents{
		// US: deltas 10s and 20s, so median 15, p95 20, both in bucket 0 ("0-30s")
		{UserKey: "us-1", Times: []time.Time{t0, t0.Add(10 * time.Second)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"US"}},
		{UserKey: "us-2", Times: []time.Time{t0, t0.Add(20 * time.Second)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"US"}},

		// DE: deltas 600s, 1200s, 7200s, so median 1200, p95 7200, distribution spans buckets 2/4/6
		{UserKey: "de-1", Times: []time.Time{t0, t0.Add(600 * time.Second)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"DE"}},
		{UserKey: "de-2", Times: []time.Time{t0, t0.Add(1200 * time.Second)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"DE"}},
		{UserKey: "de-3", Times: []time.Time{t0, t0.Add(7200 * time.Second)}, StepMatches: []int64{0, 1}, Breakdowns: []string{"DE"}},
	}

	rows, err := insights.ComputeFunnelTiming(users, []string{"signup", "purchase"}, 0, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 2 breakdowns x 2 steps = 4 rows; insertion order: US first (first user seen), then DE.
	if len(rows) != 4 {
		t.Fatalf("expected 4 rows, got %d", len(rows))
	}

	usStep1 := rows[1]
	deStep1 := rows[3]
	if got := usStep1.Timing.SampleSeconds; !slices.Equal(got, []float64{10, 20}) {
		t.Errorf("US sample: got %v, want [10 20]", got)
	}
	if got := deStep1.Timing.SampleSeconds; !slices.Equal(got, []float64{600, 1200, 7200}) {
		t.Errorf("DE sample: got %v, want [600 1200 7200]", got)
	}

	if usStep1.Breakdowns[0] != "US" || deStep1.Breakdowns[0] != "DE" {
		t.Fatalf("breakdown ordering: got rows[1]=%v rows[3]=%v", usStep1.Breakdowns, deStep1.Breakdowns)
	}

	// US: median = (10+20)/2 = 15
	if usStep1.Timing.Median != 15*time.Second {
		t.Errorf("US median: got %v, want 15s", usStep1.Timing.Median)
	}
	// US: ceil(0.95*2)=2, so index 1, 20
	if usStep1.Timing.P95 != 20*time.Second {
		t.Errorf("US p95: got %v, want 20s", usStep1.Timing.P95)
	}
	// US distribution: both in bucket 0, all others zero
	wantUS := []int64{2, 0, 0, 0, 0, 0, 0, 0}
	for i, w := range wantUS {
		if usStep1.Timing.Distribution[i] != w {
			t.Errorf("US bucket %d: got %d, want %d", i, usStep1.Timing.Distribution[i], w)
		}
	}

	// DE: 3 deltas, an odd length, so the median is the middle one, 1200
	if deStep1.Timing.Median != 1200*time.Second {
		t.Errorf("DE median: got %v, want 1200s", deStep1.Timing.Median)
	}
	// DE: ceil(0.95*3)=3, so index 2, 7200
	if deStep1.Timing.P95 != 7200*time.Second {
		t.Errorf("DE p95: got %v, want 7200s", deStep1.Timing.P95)
	}
	// DE distribution: 600s in bucket 3 (<900), 1200s in bucket 4 (<3600), 7200s in bucket 5 (<21600).
	wantDE := []int64{0, 0, 0, 1, 1, 1, 0, 0}
	for i, w := range wantDE {
		if deStep1.Timing.Distribution[i] != w {
			t.Errorf("DE bucket %d: got %d, want %d", i, deStep1.Timing.Distribution[i], w)
		}
	}

	// Sanity: the medians MUST differ. That's the regression a pooled aggregation would hide.
	if usStep1.Timing.Median == deStep1.Timing.Median {
		t.Errorf("series medians should differ; got both = %v (stats pooled across breakdowns?)", usStep1.Timing.Median)
	}
}

// TestComputeFunnelTiming_WindowTruncationExcludesFromTiming verifies that a user truncated
// at step N by the conversion window does not contribute to step N's median, p95, or
// distribution, only to step N-1's. Without this, the timing fields would silently include
// or exclude users inconsistently with the count.
func TestComputeFunnelTiming_WindowTruncationExcludesFromTiming(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	windowSec := int64(3600) // 1 hour

	users := []insights.FunnelUserEvents{
		// All three reach step 1 at t0+30s (delta 30s from step 0).
		// Steps 0, 1, 2:
		//   user-A: step 2 at t0+60s   (delta 30s, within window), contributes
		//   user-B: step 2 at t0+3700s (delta 3670s, EXCEEDS window), truncated, excluded from step 2
		//   user-C: step 2 at t0+90s   (delta 60s, within window), contributes
		{UserKey: "user-A", Times: []time.Time{t0, t0.Add(30 * time.Second), t0.Add(60 * time.Second)}, StepMatches: []int64{0, 1, 2}},
		{UserKey: "user-B", Times: []time.Time{t0, t0.Add(30 * time.Second), t0.Add(3700 * time.Second)}, StepMatches: []int64{0, 1, 2}},
		{UserKey: "user-C", Times: []time.Time{t0, t0.Add(30 * time.Second), t0.Add(90 * time.Second)}, StepMatches: []int64{0, 1, 2}},
	}

	rows, err := insights.ComputeFunnelTiming(users, []string{"a", "b", "c"}, windowSec, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Step 1: all three users contribute (delta = 30s each).
	if rows[1].Value != 3 {
		t.Errorf("step 1 count: got %v, want 3", rows[1].Value)
	}

	// Step 2: only A (30s) and C (60s); B was truncated.
	if rows[2].Value != 2 {
		t.Errorf("step 2 count: got %v, want 2 (B truncated)", rows[2].Value)
	}
	// Median of [30, 60] = 45
	if rows[2].Timing.Median != 45*time.Second {
		t.Errorf("step 2 median: got %v, want 45s (truncated B must not contribute)", rows[2].Timing.Median)
	}
	// p95 of [30, 60]: ceil(0.95*2)=2, so index 1, 60
	if rows[2].Timing.P95 != 60*time.Second {
		t.Errorf("step 2 p95: got %v, want 60s", rows[2].Timing.P95)
	}
	// Distribution: both in bucket 1 (30-120s); B's 3670s would land in bucket 4 (1-6h) if leaked.
	if rows[2].Timing.Distribution[1] != 2 {
		t.Errorf("step 2 bucket 1 (30-120s): got %d, want 2", rows[2].Timing.Distribution[1])
	}
	if rows[2].Timing.Distribution[4] != 0 {
		t.Errorf("step 2 bucket 4 (1-6h): got %d, want 0 (truncated user must not leak into distribution)", rows[2].Timing.Distribution[4])
	}
}
