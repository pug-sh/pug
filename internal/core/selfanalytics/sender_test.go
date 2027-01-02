package selfanalytics

import (
	"bufio"
	"context"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/cookieless"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// The counters are made when the package loads and count for the first provider that is set.
var testMeterReader = sdkmetric.NewManualReader()

func installTestMeterProvider() {
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(testMeterReader)))
}

// dropped is how many events were dropped so far for this reason.
func dropped(t *testing.T, reason string) int64 {
	t.Helper()
	var all metricdata.ResourceMetrics
	if err := testMeterReader.Collect(context.Background(), &all); err != nil {
		t.Fatal(err)
	}
	for _, scope := range all.ScopeMetrics {
		for _, m := range scope.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if m.Name != "self_analytics.events_dropped_total" || !ok {
				continue
			}
			for _, p := range sum.DataPoints {
				if v, _ := p.Attributes.Value(attribute.Key("reason")); v.AsString() == reason {
					return p.Value
				}
			}
		}
	}
	return 0
}

// noRedis is for events that don't ask it for a session. Nothing connects to it.
var noRedis = redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})

func signedIn(method string) proto.Message {
	return commoneventsv1.SigninProperties_builder{Method: &method}.Build()
}

func TestSender(t *testing.T) {
	f := newFixture(t)
	ada, bo := f.newCustomer("ada@example.com", day(1)), f.newCustomer("bo@example.com", day(1))
	org, empty, demo := f.newOrg(day(1)), f.newOrg(day(1)), f.newOrg(day(1))
	f.join(org, f.newCustomer("cy@example.com", day(1)), member, day(1))
	f.join(org, bo, admin, day(3))
	f.join(org, ada, admin, day(2))
	f.join(empty, bo, member, day(1))
	demoUser := f.newCustomer(strings.ToUpper(coreauth.DemoUserEmail), day(1))
	f.join(demo, demoUser, admin, day(1))
	f.join(demo, ada, admin, day(2)) // a colleague, who doesn't stand for the demo
	dee, dees := f.newCustomer("dee@example.com", day(1)), f.newOrg(day(1))
	f.join(dees, dee, admin, day(1))
	f.join(dees, ada, admin, day(2))
	f.optOut(dee)
	eve := f.newCustomer("eve@example.com", day(1))
	f.exec("update customers set analytics_opt_in_time = $1 where id = $2", day(2), eve)

	start, invalid := time.Now(), dropped(t, "invalid")
	server, stop := context.WithCancel(t.Context())
	s := NewSender(server, Config{ProjectID: f.project}, f.js, f.pg, noRedis)
	s.Send(t.Context(), bo, signedIn("bo"))
	s.SendForOrg(t.Context(), org, signedIn("the first admin"))
	s.Send(t.Context(), demoUser, signedIn("the demo"))
	s.SendForOrg(t.Context(), demo, signedIn("the demo's organization"))
	s.SendForOrg(t.Context(), empty, signedIn("an organization without an admin"))
	s.Send(t.Context(), dee, signedIn("somebody who opted out"))
	s.SendForOrg(t.Context(), dees, signedIn("the organization of somebody who opted out"))
	s.waiting <- call{about: subject{customerID: eve}, kind: "signin", at: day(1)} // which waited since before she opted in again
	s.Send(t.Context(), eve, signedIn("somebody who is in again"))
	stop()
	s.Close(server) // a server that stops has a canceled context, and what waits still goes out

	if n := dropped(t, "invalid") - invalid; n != 0 {
		t.Errorf("%d events were counted as invalid, though there is only nobody to tell of", n)
	}
	got := f.queued()
	want := []struct{ customer, method string }{{bo, "bo"}, {ada, "the first admin"}, {eve, "somebody who is in again"}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i, e := range got {
		id, err := uuid.Parse(e.GetEventId())
		if err != nil || id.Version() != 7 {
			t.Errorf("the id %s is no new one", e.GetEventId())
		}
		if e.GetKind() != "signin" || e.GetDistinctId() != want[i].customer || e.GetCustomProperties()["method"].GetStringValue() != want[i].method {
			t.Errorf("event %d is %v, want %v", i, e, want[i])
		}
		if at := e.GetOccurTime().AsTime(); at.Before(start) || at.After(time.Now()) {
			t.Errorf("event %d is from %s, want the time of the call", i, at)
		}
	}
}

// What an assistant does for somebody is a session of its own, over once the assistant has been quiet for half an hour. It also
// lists its tools without being asked: that starts no session and makes none longer.
func TestAssistantSessions(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Redis")
	}
	s := &Sender{projectID: "p", sessions: cookieless.New(testutil.SetupRedis(t).Client)}
	const called, listed = "mcp_tool_called", "mcp_tools_listed"
	var seen []string
	for _, e := range []struct {
		who, kind, client string
		minute            int
		want              string // "1" for the first session that an assistant had, "2" for the next one
	}{
		{"ada", listed, "ChatGPT", 0, "its own"},
		{"ada", called, "ChatGPT", 1, "1"},
		{"ada", listed, "ChatGPT", 10, "1"},
		{"ada", called, "Cursor", 11, "2"},
		{"ada", "signin", "", 12, "the day's"},
		{"bo", called, "ChatGPT", 13, "3"},
		{"ada", called, "", 14, "4"},
		{"ada", called, "ChatGPT", 25, "1"},
		{"ada", listed, "ChatGPT", 54, "1"},
		{"ada", called, "ChatGPT", 56, "5"},
		{"ada", listed, "ChatGPT", 87, "its own"},
	} {
		id, at, properties := uuid.New(), day(5).Add(time.Duration(e.minute)*time.Minute), props{}
		if e.client != "" {
			properties["clientName"] = text(e.client)
		}
		session, got := s.session(t.Context(), id, e.who, call{kind: e.kind, properties: properties, at: at}), ""
		switch session {
		case id.String():
			got = "its own"
		case sessionID(e.who, at):
			got = "the day's"
		default:
			if !slices.Contains(seen, session) {
				seen = append(seen, session)
			}
			got = strconv.Itoa(slices.Index(seen, session) + 1)
		}
		if got != e.want {
			t.Errorf("minute %d, %s by %q for %s: session %s, want %s", e.minute, e.kind, e.client, e.who, got, e.want)
		}
	}
}

// slowRedis is a Redis that says to every command that it failed. That takes it so long, once somebody is connected.
func slowRedis(t *testing.T, late time.Duration) *redis.Client {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var connected atomic.Bool
	serve := func(conn net.Conn) {
		defer conn.Close()
		for lines := bufio.NewScanner(conn); lines.Scan(); {
			if !strings.HasPrefix(lines.Text(), "*") { // as each command begins
				continue
			}
			if connected.Load() {
				select {
				case <-time.After(late):
				case <-t.Context().Done():
					return
				}
			}
			if _, err := conn.Write([]byte("-ERR it failed\r\n")); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	client := redis.NewClient(&redis.Options{Addr: listener.Addr().String(), ReadTimeout: 2 * timeout})
	t.Cleanup(func() { _, _ = client.Close(), listener.Close() })
	if err := client.Ping(t.Context()).Err(); err == nil || !strings.Contains(err.Error(), "it failed") {
		t.Fatalf("connecting: %v", err)
	}
	connected.Store(true)
	return client
}

// A Redis that doesn't answer, or only after a while, takes no event along, and it holds up a batch for a second at most. Nobody
// knows then which session goes on, so an assistant has one a day for each person.
func TestSenderWithoutRedis(t *testing.T) {
	for name, late := range map[string]time.Duration{"it never answers": time.Hour, "each answer comes just in time": redisTimeout * 9 / 10} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			ada := f.newCustomer("ada@example.com", day(1))
			s := NewSender(t.Context(), Config{ProjectID: f.project}, f.js, f.pg, slowRedis(t, late))
			const calls = 20 // that would be dropped if one waited as long as the client does, or each of them for redisTimeout
			for i := range calls {
				s.waiting <- call{
					about: subject{customerID: ada}, kind: "mcp_tool_called", at: day(5).Add(time.Duration(i) * time.Hour),
					properties: props{"clientName": text([]string{"ChatGPT", "Cursor"}[i%2])},
				}
			}
			s.waiting <- call{
				about: subject{customerID: ada}, kind: "mcp_tools_listed", at: day(5).Add(calls * time.Hour), // after all of them
				properties: props{"clientName": text("ChatGPT")},
			}
			start := time.Now()
			s.Close(t.Context())
			if took := time.Since(start); took > 1750*time.Millisecond { // which leaves some time for Postgres and the queue
				t.Errorf("the batch took %s, want about a second at most", took)
			}

			events := f.queued()
			if len(events) != calls+1 {
				t.Fatalf("%d events were sent, want all %d", len(events), calls+1)
			}
			if last := events[calls]; last.GetSessionId() != last.GetEventId() {
				t.Errorf("a list of the tools is in the session %s, want its own", last.GetSessionId())
			}
			first, second := events[0].GetSessionId(), events[1].GetSessionId()
			if first == second || first == sessionID(ada, day(5)) || second == sessionID(ada, day(5)) {
				t.Errorf("the assistants are in the sessions %s and %s, want one for each", first, second)
			}
			for i, e := range events[:calls] {
				if want := []string{first, second}[i%2]; e.GetSessionId() != want {
					t.Errorf("call %d is in the session %s, want %s", i, e.GetSessionId(), want)
				}
			}
		})
	}
}

// What the sender can't send is gone and counted, and the next event has its chance.
func TestSenderFails(t *testing.T) {
	f := newFixture(t)
	ada := f.newCustomer("ada@example.com", day(1))
	stream, err := f.js.Stream(t.Context(), "events")
	if err != nil {
		t.Fatal(err)
	}
	config := stream.CachedInfo().Config
	if err := f.js.DeleteStream(t.Context(), "events"); err != nil {
		t.Fatal(err)
	}
	before := dropped(t, "queue")
	s := NewSender(t.Context(), Config{ProjectID: f.project}, f.js, f.pg, noRedis)
	s.Send(t.Context(), ada, signedIn("lost"))
	for deadline := time.Now().Add(20 * time.Second); dropped(t, "queue") == before; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("an event that the queue didn't take wasn't counted")
		}
	}
	if _, err := f.js.CreateStream(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	s.Send(t.Context(), ada, signedIn("sent"))
	s.Close(t.Context())
	if got := f.queued(); len(got) != 1 || got[0].GetCustomProperties()["method"].GetStringValue() != "sent" {
		t.Errorf("got %v, want the second event alone", got)
	}
}

func TestSenderOff(t *testing.T) {
	s := NewSender(t.Context(), Config{}, nil, nil, nil)
	if s != nil {
		t.Error("there is a sender without a project to send to")
	}
	s.Send(t.Context(), "c", signedIn("email"))
	s.SendForOrg(t.Context(), "o", signedIn("email"))
	s.Close(t.Context())
}

// Whoever calls the sender goes on at once, also while nobody takes events out of its memory.
func TestSenderNeverWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		full, invalid, stopped := dropped(t, "full"), dropped(t, "invalid"), dropped(t, "stopped")
		s := &Sender{waiting: make(chan call, 2), giveUp: func() {}, done: make(chan struct{})}
		start := time.Now()
		for range 5 {
			s.Send(t.Context(), "c", signedIn("email"))
		}
		s.Send(t.Context(), "c", &commoneventsv1.SubscriptionStartedProperties{}) // lacks what the contract requires
		if len(s.waiting) != 2 || time.Since(start) != 0 {
			t.Errorf("%d events wait after %s, want the first 2 at once", len(s.waiting), time.Since(start))
		}
		if got := dropped(t, "full") - full; got != 3 {
			t.Errorf("%d events were counted as one too many, want 3", got)
		}
		if got := dropped(t, "invalid") - invalid; got != 1 {
			t.Errorf("%d events were counted as invalid, want 1", got)
		}
		s.Close(t.Context()) // a server has to stop, whatever happens
		if waited := time.Since(start); waited != timeout {
			t.Errorf("closing took %s, want %s", waited, timeout)
		}
		if got := dropped(t, "stopped") - stopped; got != 2 {
			t.Errorf("%d events were counted as left over, want the 2 that waited", got)
		}
	})
}

// stuckDB never answers. A query returns when its context has ended for as long as late.
type stuckDB struct {
	dbread.DBTX
	late  time.Duration
	asked atomic.Int64
}

func (db *stuckDB) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	db.asked.Add(1)
	<-ctx.Done()
	time.Sleep(db.late)
	return nil, ctx.Err()
}

// A server closes Postgres and the queue right after its sender, which then must have ended, whatever still waits.
func TestSenderGivesUp(t *testing.T) {
	for name, tc := range map[string]struct {
		batches int
		late    time.Duration
		asked   int64
	}{
		"in the middle of a batch":     {batches: 3, asked: 2},
		"no room for Close's own mark": {batches: 11, late: time.Minute, asked: 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stopped, db := dropped(t, "stopped"), &stuckDB{late: tc.late}
				s := NewSender(t.Context(), Config{ProjectID: "p"}, nil, db, noRedis)
				for range tc.batches {
					for range batchSize {
						s.Send(t.Context(), "c", signedIn("email"))
					}
					synctest.Wait() // it has taken the first batch, and the others fit
				}
				time.Sleep(time.Second)
				s.Close(t.Context())

				time.Sleep(tc.late)
				synctest.Wait()
				select {
				case <-s.done:
				default:
					t.Error("it goes on after Close")
				}
				if got := db.asked.Load(); got != tc.asked {
					t.Errorf("it tried %d batches, want %d", got, tc.asked)
				}
				if got, want := dropped(t, "stopped")-stopped, (int64(tc.batches)-tc.asked)*batchSize; got != want {
					t.Errorf("%d events were counted as left over, want %d", got, want)
				}
			})
		})
	}
}
