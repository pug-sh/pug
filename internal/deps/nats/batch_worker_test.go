package nats_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// Against a real server: the fetch batches what is waiting, and a message that fails
// every insert it shares is dead-lettered alone while the others it failed are stored.
func TestBatchWorkerIsolatesAPoisonMessage(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	tn := testutil.SetupNATS(t)
	t.Setenv("NATS_URL", tn.URL)
	t.Setenv(natsdeps.HealthAddrEnv, "off")
	ctx := t.Context()

	client, err := natsdeps.New(ctx)
	if err != nil {
		t.Fatalf("natsdeps.New: %v", err)
	}
	t.Cleanup(client.Close)
	js := client.GetJetStream()
	for _, body := range []string{"a", "poison", "b"} {
		if _, err := js.Publish(ctx, natsdeps.EventsIngestSubject, []byte(body)); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}

	var mu sync.Mutex
	var sizes []int
	var stored []string
	process := func(_ context.Context, msgs []jetstream.Msg) []error {
		mu.Lock()
		defer mu.Unlock()
		sizes = append(sizes, len(msgs))
		errs := make([]error, len(msgs))
		if slices.ContainsFunc(msgs, func(m jetstream.Msg) bool { return string(m.Data()) == "poison" }) {
			for i := range errs {
				errs[i] = errors.New("insert rejected")
			}
			return errs
		}
		for _, m := range msgs {
			stored = append(stored, string(m.Data()))
		}
		return errs
	}
	w, err := natsdeps.NewBatchWorker(natsdeps.WorkerConfig{
		StreamName:        "events",
		ConsumerName:      "batch-test",
		DurableName:       "batch-test",
		Concurrency:       4,
		ProcessingTimeout: 2 * time.Second,
		MaxDeliver:        3,
		AckWait:           5 * time.Second,
		BackOff:           []time.Duration{50 * time.Millisecond},
		// Under one message: the worker must raise it to the server's max_payload.
		BatchBytes: 1,
		BatchSize:  10,
		BatchWait:  200 * time.Millisecond,
		DLQSubject: natsdeps.DLQEventsSubject,
		// The store answers, so the poison's failures are its own.
		CheckStore: func(context.Context, error) error { return nil },
	}, process, client)
	if err != nil {
		t.Fatalf("NewBatchWorker: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- w.Start(runCtx) }()
	stop := sync.OnceValue(func() error {
		cancel()
		return <-done
	})
	t.Cleanup(func() { _ = stop() })

	dlq, err := js.CreateConsumer(ctx, "dlq-events", jetstream.ConsumerConfig{FilterSubject: natsdeps.DLQEventsSubject})
	if err != nil {
		t.Fatalf("create DLQ consumer: %v", err)
	}
	msg, err := dlq.Next(jetstream.FetchMaxWait(10 * time.Second))
	if err != nil {
		t.Fatalf("no dead-letter within 10s: %v", err)
	}
	if string(msg.Data()) != "poison" || msg.Headers().Get("delivery_count") != "3" {
		t.Fatalf("dead-lettered %q on delivery %s, want poison on 3", msg.Data(), msg.Headers().Get("delivery_count"))
	}

	cons, err := js.Consumer(ctx, "events", "batch-test")
	if err != nil {
		t.Fatalf("consumer: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err := cons.Info(ctx)
		if err != nil {
			t.Fatalf("consumer info: %v", err)
		}
		if info.NumAckPending == 0 && info.NumPending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after 5s: %d unacked, %d undelivered", info.NumAckPending, info.NumPending)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := stop(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	slices.Sort(stored)
	if !slices.Equal(stored, []string{"a", "b"}) {
		t.Errorf("stored %v, want [a b]", stored)
	}
	if len(sizes) == 0 || sizes[0] != 3 {
		t.Errorf("processor batch sizes %v, want the first to hold all 3 waiting messages", sizes)
	}
	if extra, err := dlq.Next(jetstream.FetchMaxWait(200 * time.Millisecond)); err == nil {
		t.Errorf("also dead-lettered %q", extra.Data())
	}
}
