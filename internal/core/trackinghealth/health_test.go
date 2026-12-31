package trackinghealth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

const (
	// checkCount is how many checks there are, and emptyReads how often they read
	// a project with no events.
	checkCount = 7
	emptyReads = 8
)

const (
	ok      = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK
	info    = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_INFO
	warn    = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_WARN
	unknown = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_UNKNOWN
)

// on is 2026-03-d at hh:00 UTC.
func on(d, hh int) time.Time { return time.Date(2026, 3, d, hh, 0, 0, 0, time.UTC) }

// states is the state of each check.
func states(checks []*healthv1.TrackingCheck) []healthv1.TrackingCheckState {
	out := make([]healthv1.TrackingCheckState, len(checks))
	for i, c := range checks {
		out[i] = c.GetState()
	}
	return out
}

func TestRunChecksKeepsTheAnswersOfTheOthers(t *testing.T) {
	first := healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_OLD_BROWSER_SDK
	second := healthv1.TrackingCheckKind_TRACKING_CHECK_KIND_EMAIL_ADDRESSES
	passes := func(ctx context.Context) (*healthv1.TrackingCheck, error) {
		deadline, set := ctx.Deadline()
		if left := time.Until(deadline); !set || left > 8*time.Second || left < 6*time.Second {
			t.Errorf("a check has %v left, set %t, want 8 seconds", left, set)
		}
		return healthv1.TrackingCheck_builder{State: ok.Enum()}.Build(), nil
	}
	fails := func(context.Context) (*healthv1.TrackingCheck, error) { return nil, errors.New("too slow") }

	got, err := runChecks(t.Context(), []check{{first, fails}, {second, passes}})
	if err != nil {
		t.Fatalf("runChecks: %v", err)
	}
	if want := []healthv1.TrackingCheckState{unknown, ok}; !slices.Equal(states(got), want) {
		t.Errorf("states = %v, want %v", states(got), want)
	}
	if got[0].GetKind() != first || got[1].GetKind() != second {
		t.Errorf("kinds = %v, %v, want each check's own", got[0].GetKind(), got[1].GetKind())
	}
	if c := got[0]; c.HasEventCount() || c.HasOldestEventTime() || c.HasNewestEventTime() || c.HasDetails() {
		t.Errorf("failed check = %v, want its kind and state alone", c)
	}

	if got, err := runChecks(t.Context(), []check{{first, fails}, {second, fails}}); err == nil {
		t.Errorf("every check failed: runChecks = %v, want an error", got)
	}
}

// captureLogs collects what the test logs from here on.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

// What was recorded where it happened isn't recorded again, and fails the check all the same.
func TestRunChecksRecordsAFailureOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"its own", errRead, 1},
		{"one that was recorded", fmt.Errorf("%w: %w", errRecorded, errRead), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs, spans := captureLogs(t), tracetest.NewSpanRecorder()
			ctx, span := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test").Start(t.Context(), "request")
			fails := func(context.Context) (*healthv1.TrackingCheck, error) { return nil, tc.err }
			passes := func(context.Context) (*healthv1.TrackingCheck, error) {
				return healthv1.TrackingCheck_builder{State: ok.Enum()}.Build(), nil
			}
			got, err := runChecks(ctx, []check{{run: fails}, {run: passes}})
			if want := []healthv1.TrackingCheckState{unknown, ok}; err != nil || !slices.Equal(states(got), want) {
				t.Errorf("runChecks = %v, %v, want %v", states(got), err, want)
			}
			if got, err := runChecks(ctx, []check{{run: fails}}); !errors.Is(err, errRead) {
				t.Errorf("every check failed: runChecks = %v, %v, want the failure", got, err)
			}
			span.End()
			if got := len(spans.Ended()[0].Events()); got != 2*tc.want {
				t.Errorf("the request's span has %d errors of 2 failures, want %d", got, 2*tc.want)
			}
			if got := strings.Count(logs.String(), "run a tracking health check"); got != 2*tc.want {
				t.Errorf("the log has %d lines of 2 failures, want %d:\n%s", got, 2*tc.want, logs)
			}
		})
	}
}

func TestRunChecksStopsWhenTheRequestEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var ran int
	passes := func(context.Context) (*healthv1.TrackingCheck, error) {
		ran++
		return healthv1.TrackingCheck_builder{State: ok.Enum()}.Build(), nil
	}
	canceled := func(ctx context.Context) (*healthv1.TrackingCheck, error) {
		ran++
		cancel()
		return nil, ctx.Err()
	}
	got, err := runChecks(ctx, []check{{run: passes}, {run: canceled}, {run: passes}})
	if !errors.Is(err, context.Canceled) || got != nil {
		t.Errorf("runChecks = %v, %v, want no answer and the cancellation", got, err)
	}
	if ran != 2 {
		t.Errorf("ran %d checks, want none after the request ended", ran)
	}
}

// fakeClickHouse answers each read with no events, but read number fails, which
// errs: at once, or partway through its rows.
type fakeClickHouse struct {
	chdriver.Conn
	fails   int
	partway bool
	queries []string
}

var errRead = errors.New("the read failed")

func (f *fakeClickHouse) err(partway bool) error {
	if len(f.queries)-1 == f.fails && f.partway == partway {
		return errRead
	}
	return nil
}

func (f *fakeClickHouse) Query(_ context.Context, query string, _ ...any) (chdriver.Rows, error) {
	f.queries = append(f.queries, query)
	return fakeRows{err: f.err(true)}, f.err(false)
}

func (f *fakeClickHouse) QueryRow(_ context.Context, query string, _ ...any) chdriver.Row {
	f.queries = append(f.queries, query)
	return fakeRow{err: errors.Join(f.err(true), f.err(false))}
}

type fakeRows struct {
	chdriver.Rows
	err error
}

func (fakeRows) Next() bool   { return false }
func (r fakeRows) Err() error { return r.err }
func (fakeRows) Close() error { return nil }

type fakeRow struct {
	chdriver.Row
	err error
}

func (r fakeRow) Scan(...any) error { return r.err }
func (r fakeRow) Err() error        { return r.err }

// slowClickHouse answers each read with no events, a second later, and counts each project's reads. With panics set, its
// first read panics instead.
type slowClickHouse struct {
	chdriver.Conn
	mu     sync.Mutex
	reads  map[string]int
	panics bool
}

func (f *slowClickHouse) read(ctx context.Context, args []any) error {
	f.mu.Lock()
	for _, arg := range args {
		if id, ok := arg.(string); ok && strings.HasPrefix(id, "p_") {
			f.reads[id]++
			break
		}
	}
	panics := f.panics
	f.panics = false
	f.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Second):
	}
	if panics {
		panic("a bug in a check")
	}
	return nil
}

func (f *slowClickHouse) Query(ctx context.Context, _ string, args ...any) (chdriver.Rows, error) {
	return fakeRows{}, f.read(ctx, args)
}

func (f *slowClickHouse) QueryRow(ctx context.Context, _ string, args ...any) chdriver.Row {
	return fakeRow{err: f.read(ctx, args)}
}

func TestCheckReadsAProjectOnceAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := &slowClickHouse{reads: map[string]int{}}
		s := NewService(&chdb.Conn{Conn: ch}, nil)
		var asking sync.WaitGroup
		for _, id := range []string{"p_shop", "p_shop", "p_shop", "p_blog"} {
			asking.Go(func() {
				resp, err := s.Check(t.Context(), Project{ID: id, Timezone: "UTC"}, on(10, 0))
				if err != nil || len(resp.GetChecks()) != checkCount {
					t.Errorf("Check(%s) = %v, %v, want %d checks", id, resp, err, checkCount)
				}
			})
		}
		asking.Wait()
		if want := map[string]int{"p_shop": emptyReads, "p_blog": emptyReads}; !maps.Equal(ch.reads, want) {
			t.Errorf("reads = %v, want one run for each project: %v", ch.reads, want)
		}

		if _, err := s.Check(t.Context(), Project{ID: "p_shop", Timezone: "UTC"}, on(10, 0)); err != nil || ch.reads["p_shop"] != 2*emptyReads {
			t.Errorf("asked again: %v after %d reads, want a new run", err, ch.reads["p_shop"])
		}
	})
}

// A run ends with the request that started it, so another request that waits for its answer starts its own.
func TestCheckOutlivesTheRequestItWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := &slowClickHouse{reads: map[string]int{}}
		s := NewService(&chdb.Conn{Conn: ch}, nil)
		shop := Project{ID: "p_shop", Timezone: "UTC"}
		first, leave := context.WithCancel(t.Context())
		var asking sync.WaitGroup
		asking.Go(func() {
			if resp, err := s.Check(first, shop, on(10, 0)); !errors.Is(err, context.Canceled) {
				t.Errorf("the request that left = %v, %v, want its cancellation", resp, err)
			}
		})
		synctest.Wait()
		asking.Go(func() {
			resp, err := s.Check(t.Context(), shop, on(10, 0))
			if err != nil || len(resp.GetChecks()) != checkCount {
				t.Errorf("the request that stayed = %v, %v, want %d checks", resp, err, checkCount)
			}
		})
		synctest.Wait()
		leave()
		asking.Wait()
		if ch.reads["p_shop"] != 1+emptyReads {
			t.Errorf("%d reads, want the first request's one and a run of %d", ch.reads["p_shop"], emptyReads)
		}
	})
}

// Whoever waits for another request's run can still leave.
func TestCheckStopsWaitingWithItsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewService(&chdb.Conn{Conn: &slowClickHouse{reads: map[string]int{}}}, nil)
		shop := Project{ID: "p_shop", Timezone: "UTC"}
		var asking sync.WaitGroup
		asking.Go(func() {
			resp, err := s.Check(t.Context(), shop, on(10, 0))
			if err != nil || len(resp.GetChecks()) != checkCount {
				t.Errorf("the request that stayed = %v, %v, want %d checks", resp, err, checkCount)
			}
		})
		synctest.Wait()
		asked := time.Now()
		brief, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		resp, err := s.Check(brief, shop, on(10, 0))
		if waited := time.Since(asked); !errors.Is(err, context.DeadlineExceeded) || waited != 1500*time.Millisecond {
			t.Errorf("the request that left = %v, %v after %v, want its own deadline after 1.5s", resp, err, waited)
		}
		asking.Wait()
	})
}

// The checks count days in the project's zone, so an answer in the zone it had before is of no use.
func TestCheckRunsAgainInANewZone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := &slowClickHouse{reads: map[string]int{}}
		s := NewService(&chdb.Conn{Conn: ch}, nil)
		start := time.Now()
		var asking sync.WaitGroup
		for _, asks := range []struct {
			zone string
			now  time.Time
		}{{"UTC", on(10, 0)}, {"Asia/Kolkata", on(11, 0)}, {"Asia/Kolkata", on(11, 0)}} {
			asking.Go(func() {
				resp, err := s.Check(t.Context(), Project{ID: "p_shop", Timezone: asks.zone}, asks.now)
				if err != nil || !resp.GetEndTime().AsTime().Equal(asks.now) {
					t.Errorf("Check in %s = %v, %v, want an answer as of %v", asks.zone, resp, err, asks.now)
				}
			})
			synctest.Wait()
		}
		asking.Wait()
		if took := time.Since(start); ch.reads["p_shop"] != 2*emptyReads || took != 2*emptyReads*time.Second {
			t.Errorf("%d reads in %v, want a run of %d for each zone, one after the other", ch.reads["p_shop"], took, emptyReads)
		}
	})
}

// A panic is its own request's alone, which can recover from it. Whoever waits for that run starts another.
func TestCheckGoesOnAfterAPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewService(&chdb.Conn{Conn: &slowClickHouse{reads: map[string]int{}, panics: true}}, nil)
		shop := Project{ID: "p_shop", Timezone: "UTC"}
		var asking sync.WaitGroup
		asking.Go(func() {
			defer func() {
				if recover() == nil {
					t.Error("the request whose check panicked went on, want the panic")
				}
			}()
			_, _ = s.Check(t.Context(), shop, on(10, 0))
		})
		synctest.Wait()
		resp, err := s.Check(t.Context(), shop, on(10, 0))
		if err != nil || len(resp.GetChecks()) != checkCount {
			t.Errorf("the request that waited = %v, %v, want %d checks", resp, err, checkCount)
		}
		asking.Wait()
	})
}

func TestAFailedReadCostsOnlyItsOwnCheck(t *testing.T) {
	// The sixth check, of names, reads twice.
	checkOf := [emptyReads]int{0, 1, 2, 3, 4, 5, 5, 6}
	for fails := range emptyReads {
		for _, partway := range []bool{false, true} {
			fake := &fakeClickHouse{fails: fails, partway: partway}
			resp, err := NewService(&chdb.Conn{Conn: fake}, nil).Check(t.Context(), Project{ID: "p", CreateTime: on(1, 0)}, on(10, 0))
			if err != nil {
				t.Fatalf("read %d fails, partway %t: Check: %v", fails, partway, err)
			}
			want := slices.Repeat([]healthv1.TrackingCheckState{ok}, checkCount)
			want[checkOf[fails]] = unknown
			if got := states(resp.GetChecks()); !slices.Equal(got, want) {
				t.Errorf("read %d fails, partway %t: states = %v, want %v", fails, partway, got, want)
			}
		}
	}
}

// Every read is held to 2 GiB, so a huge project can't take the memory the
// others' queries need.
func TestEveryReadHasAMemoryLimit(t *testing.T) {
	fake := &fakeClickHouse{fails: -1}
	if _, err := NewService(&chdb.Conn{Conn: fake}, nil).Check(t.Context(), Project{ID: "p", CreateTime: on(1, 0)}, on(10, 0)); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(fake.queries) != emptyReads {
		t.Errorf("%d reads, want %d", len(fake.queries), emptyReads)
	}
	for _, q := range fake.queries {
		if !strings.Contains(q, "max_memory_usage = 2147483648") {
			t.Errorf("no 2 GiB limit on %s", q)
		}
	}
}

func TestOldBrowserSDKCheck(t *testing.T) {
	c := oldBrowserSDKCheck(nil)
	if c.GetState() != ok || !c.HasEventCount() || c.GetEventCount() != 0 || c.HasOldestEventTime() {
		t.Errorf("no events: check = %v, want OK with a count of 0 and no times", c)
	}
	if got := c.GetOldBrowserSdk().GetFirstFixedVersion(); got != "0.0.4" {
		t.Errorf("first fixed version = %q, want 0.0.4 even on OK", got)
	}

	c = oldBrowserSDKCheck([]versionCount{
		{"0.0.3", found{events: 30, first: on(2, 0), last: on(3, 0)}},
		{"0.0.2", found{events: 10, first: on(1, 0), last: on(4, 0)}},
		{"0.0.1", found{events: 1, first: on(2, 0), last: on(2, 0)}},
	})
	if c.GetState() != warn || c.GetEventCount() != 41 {
		t.Errorf("state = %v, count = %d, want WARN over every version's 41", c.GetState(), c.GetEventCount())
	}
	seen(t, c, on(1, 0), on(4, 0))
	if got := c.GetOldBrowserSdk().GetVersions(); len(got) != 3 || got[0].GetVersion() != "0.0.3" || got[0].GetEventCount() != 30 {
		t.Errorf("versions = %v, want the 3 as read", got)
	}

	if got := oldBrowserSDKCheck([]versionCount{{"0.0.2", found{events: 1}}}).GetState(); got != warn {
		t.Errorf("one event: state = %v, want WARN", got)
	}
}

func TestEmailAddressCheck(t *testing.T) {
	one := addressPlace{kind: property, propertyName: "contact", events: 9, addresses: 1, external: 1}
	for _, tc := range []struct {
		name   string
		places []addressPlace
		want   healthv1.TrackingCheckState
	}{
		{"none", nil, ok},
		{"one address a place", []addressPlace{one, one, one}, info},
		{"the site's own addresses", []addressPlace{{kind: clickText, events: 40, addresses: 12}}, info},
		{"one address beside the site's own", []addressPlace{{kind: clickText, events: 40, addresses: 12, external: 1}}, info},
		{"people's addresses", []addressPlace{one, {kind: pageURL, events: 2, addresses: 2, external: 2}}, warn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := emailAddressCheck(tc.places, found{}).GetState(); got != tc.want {
				t.Errorf("state = %v, want %v", got, tc.want)
			}
		})
	}

	c := emailAddressCheck([]addressPlace{
		{kind: property, propertyName: "email\x00" + strings.Repeat("n", 200), events: 9, addresses: 4, external: 1, lastExternal: on(2, 0)},
		{kind: clickText, propertyName: "text", events: 5, addresses: 1, lastExternal: time.Unix(0, 0)},
	}, found{events: 11, first: on(1, 0), last: on(3, 0)})
	if c.GetEventCount() != 11 {
		t.Errorf("count = %d, want every event's 11", c.GetEventCount())
	}
	seen(t, c, on(1, 0), on(3, 0))
	// A name is cleaned and cut, and a click's text has none.
	want := []place{{property, "email" + strings.Repeat("n", 123), 9, 4, 1}, {clickText, "", 5, 1, 0}}
	if got := places(c); !slices.Equal(got, want) {
		t.Errorf("places = %v, want %v", got, want)
	}
	// The site's own addresses have no external time.
	if got := c.GetEmailAddresses().GetPlaces(); !got[0].GetNewestExternalAddressTime().AsTime().Equal(on(2, 0)) || got[1].HasNewestExternalAddressTime() {
		t.Errorf("newest external addresses = %v, %v, want %v and none", got[0].GetNewestExternalAddressTime(), got[1].GetNewestExternalAddressTime(), on(2, 0))
	}
}

// A property's name can hold an address itself, which is never returned.
func TestEmailAddressCheckNamesAProperty(t *testing.T) {
	for _, tc := range []struct{ name, sent, want string }{
		{"an ordinary name", "customer_email", "customer_email"},
		{"an at sign that is no address", "@type", "@type"},
		{"an at sign between words", "price@checkout", "price@checkout"},
		{"an address", "ana@example.org", "[email]"},
		{"an address among words", "plan of Ana.Roe+x@mail.example.org now", "plan of [email] now"},
		{"two addresses", "ana@example.org bo@example.org", "[email] [email]"},
		{"an encoded address", "email=ana%40example.org", "[email]"},
		{"an address with letters beyond ASCII", "j\u00f6rg@example.org", "[email]"},
		// Dropping the tab makes an address of it.
		{"an address split by a tab", "ana@exam\tple.org", "[email]"},
		// Cut first, its end would be gone and the rest of it left.
		{"an address at the cut", strings.Repeat("n", 120) + " ana@example.org", strings.Repeat("n", 120) + " [email]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := emailAddressCheck([]addressPlace{{kind: property, propertyName: tc.sent, events: 1, addresses: 1}}, found{events: 1})
			if got := places(c); len(got) != 1 || got[0].name != tc.want {
				t.Errorf("places = %v, want one named %q", got, tc.want)
			}
		})
	}
}

func TestClocksAheadCheck(t *testing.T) {
	from := on(1, 12)
	quiet := day{start: on(2, 0), events: 1000, ahead: 10, visitorsAhead: 6}
	busy := day{start: on(3, 0), events: 2000, ahead: 120, visitorsAhead: 40}
	bad := day{start: on(4, 0), events: 200, ahead: 20, visitorsAhead: 3}
	seenAhead := found{events: 150, first: on(1, 13), last: on(4, 2)}
	for _, tc := range []struct {
		name    string
		days    []day
		ahead   found
		want    healthv1.TrackingCheckState
		worst   time.Time
		share   float64
		checked int64
	}{
		{"none ahead", []day{{start: on(2, 0), events: 500}}, found{}, ok, time.Time{}, 0, 500},
		{"a small share", []day{quiet}, seenAhead, info, on(2, 0), 0.01, 1000},
		{"the largest share, not the most events", []day{quiet, busy, bad}, seenAhead, warn, on(4, 0), 0.1, 3200},
		{"a day too small to judge", []day{{start: on(2, 0), events: 99, ahead: 99, visitorsAhead: 9}}, seenAhead, info, time.Time{}, 0, 99},
		{"too few visitors to judge", []day{{start: on(2, 0), events: 100, ahead: 100, visitorsAhead: 2}}, seenAhead, info, time.Time{}, 0, 100},
		{"the day the window starts in", []day{{start: on(1, 0), events: 300, ahead: 300, visitorsAhead: 9}, quiet}, seenAhead, info, on(2, 0), 0.01, 1300},
		{"a day the window starts with", []day{{start: from, events: 300, ahead: 300, visitorsAhead: 9}, quiet}, seenAhead, warn, from, 1, 1300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := clocksAheadCheck(aheadReads{days: tc.days, ahead: tc.ahead, future: 7}, from)
			d := c.GetClocksAhead()
			if c.GetState() != tc.want || c.GetEventCount() != tc.ahead.events {
				t.Errorf("state = %v, ahead = %d, want %v, %d", c.GetState(), c.GetEventCount(), tc.want, tc.ahead.events)
			}
			if d.GetCheckedEventCount() != tc.checked || d.GetFutureEventCount() != 7 {
				t.Errorf("checked = %d, future = %d, want %d, 7", d.GetCheckedEventCount(), d.GetFutureEventCount(), tc.checked)
			}
			if d.HasWorstDayStartTime() != !tc.worst.IsZero() || d.HasWorstDayShare() != !tc.worst.IsZero() {
				t.Fatalf("worst day = %v at %v, want both set only for a judged day", d.GetWorstDayStartTime(), d.GetWorstDayShare())
			}
			if !tc.worst.IsZero() && (!d.GetWorstDayStartTime().AsTime().Equal(tc.worst) || d.GetWorstDayShare() != tc.share) {
				t.Errorf("worst day = %v at %v, want %v at %v", d.GetWorstDayStartTime().AsTime(), d.GetWorstDayShare(), tc.worst, tc.share)
			}
		})
	}
}

func TestBeforeProjectCheck(t *testing.T) {
	created := on(10, 0)
	if c := beforeProjectCheck(found{}, created); c.GetState() != ok || c.HasOldestEventTime() {
		t.Errorf("none before: check = %v, want OK with no times", c)
	}
	c := beforeProjectCheck(found{events: 1, first: on(1, 0), last: on(1, 0)}, created)
	if c.GetState() != info || c.GetEventCount() != 1 {
		t.Errorf("state = %v, count = %d, want INFO, never WARN, with 1", c.GetState(), c.GetEventCount())
	}
	if got := c.GetBeforeProject().GetProjectCreateTime().AsTime(); !got.Equal(created) {
		t.Errorf("create time = %v, want %v", got, created)
	}
}
