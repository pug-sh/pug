package events

import (
	"context"
	"io"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/testutil"
)

// link passes connections on to a server until it is cut.
type link struct {
	server string
	ln     net.Listener
	mu     sync.Mutex
	open   []net.Conn
}

func (l *link) connect(t *testing.T, addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	l.ln = ln
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", l.server)
			if err != nil {
				_ = in.Close()
				continue
			}
			l.mu.Lock()
			l.open = append(l.open, in, out)
			l.mu.Unlock()
			for from, to := range map[net.Conn]net.Conn{in: out, out: in} {
				go func() {
					_, _ = io.Copy(to, from)
					_ = to.Close()
				}()
			}
		}
	}()
}

func (l *link) cut() {
	_ = l.ln.Close()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, conn := range l.open {
		_ = conn.Close()
	}
}

// askedConn says when the worker first asks whether ClickHouse is there.
type askedConn struct {
	driver.Conn
	asked func()
}

func (c askedConn) Ping(ctx context.Context) error {
	defer c.asked()
	return c.Conn.Ping(ctx)
}

// Events that arrive while ClickHouse is away wait for it: no message is delivered twice, and
// the events and the charts' rollup have each of them once.
func TestStartWorker_WaitsForClickHouse(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	tc := testutil.SetupClickHouse(t)
	tn := testutil.SetupNATS(t)
	t.Setenv("NATS_URL", tn.URL)
	t.Setenv("NATS_CONSUMERS_CONFIG", "../../../../schema/nats/consumers.yaml")
	t.Setenv(natsworker.HealthAddrEnv, "off")
	ctx := t.Context()

	u, err := url.Parse(tc.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	l := &link{server: u.Host}
	l.connect(t, "127.0.0.1:0")
	u.Host = l.ln.Addr().String()
	conn, err := chdep.NewWriterPool(ctx, &chdep.Config{URL: u.String()})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	client, err := natsworker.New(ctx)
	if err != nil {
		t.Fatalf("nats: %v", err)
	}
	t.Cleanup(client.Close)

	l.cut()
	const messages = 250 // a full fetch, which waits for no more
	js := client.GetJetStream()
	for i := range messages {
		if _, err := js.Publish(ctx, natsworker.EventsIngestSubject, message(t, "proj-outage", eventID(i))); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	asked := make(chan struct{})
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- StartWorker(runCtx, askedConn{conn, sync.OnceFunc(func() { close(asked) })}, client) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("StartWorker: %v", err)
		}
		_ = conn.Close()
		l.cut()
	})
	select {
	case <-asked:
	case <-time.After(20 * time.Second):
		t.Fatal("the worker never asked for ClickHouse")
	}
	l.connect(t, u.Host)

	cons, err := js.Consumer(ctx, "events", "events-writer-durable")
	if err != nil {
		t.Fatalf("consumer: %v", err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		info, err := cons.Info(ctx)
		if err != nil {
			t.Fatalf("consumer info: %v", err)
		}
		if info.AckFloor.Stream == messages {
			if info.Delivered.Consumer != messages {
				t.Errorf("%d deliveries of %d messages, want one each", info.Delivered.Consumer, messages)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("20s after the outage: %d of %d messages stored", info.AckFloor.Stream, messages)
		}
	}
	var stored, counted uint64
	inProject := chq.Eq("project_id", "proj-outage")
	for n, q := range map[*uint64]*chq.Query{
		&stored: chq.NewQuery().Select("count()").From("events").Where(inProject),
		&counted: chq.NewQuery().Select("sum(cnt)").From("dashboard_event_rollup_daily").
			Where(inProject, chq.Eq("dim_name", "$__total__")),
	} {
		query, args, err := q.Build()
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if err := tc.Conn.QueryRow(ctx, query, args...).Scan(n); err != nil {
			t.Fatalf("count: %v", err)
		}
	}
	if stored != messages || counted != messages {
		t.Errorf("%d events stored, %d counted by the rollup; want %d each", stored, counted, messages)
	}
}
