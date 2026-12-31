package nats_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/testutil"
)

// Against a real server: an outage longer than all tries together takes none of them. Each
// message is delivered once, whether it waits in the worker's hands or in the stream, and is
// stored once the store is back.
func TestWorkersOutlastAStoreOutage(t *testing.T) {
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
	var published []string
	for i := range 12 {
		published = append(published, strconv.Itoa(10+i))
		if _, err := js.Publish(ctx, natsdeps.EventsIngestSubject, []byte(published[i])); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}

	var down atomic.Bool
	down.Store(true)
	var mu sync.Mutex
	stored := map[string][]string{}
	store := func(worker string, msg jetstream.Msg) error {
		if down.Load() {
			return errors.New("connection refused")
		}
		mu.Lock()
		defer mu.Unlock()
		stored[worker] = append(stored[worker], string(msg.Data()))
		return nil
	}
	asked := make(chan struct{}, 2)
	config := func(name string) natsdeps.WorkerConfig {
		ask := sync.OnceFunc(func() { asked <- struct{}{} })
		return natsdeps.WorkerConfig{
			StreamName:        "events",
			ConsumerName:      name,
			DurableName:       name,
			Concurrency:       1, // so one question says that the whole worker waits
			ProcessingTimeout: 500 * time.Millisecond,
			MaxDeliver:        2,
			AckWait:           1500 * time.Millisecond,
			BackOff:           []time.Duration{50 * time.Millisecond},
			BatchBytes:        1 << 20,
			BatchSize:         5,
			BatchWait:         100 * time.Millisecond,
			DLQSubject:        natsdeps.DLQEventsSubject,
			CheckStore: func(context.Context, error) error {
				if down.Load() {
					ask()
					return errors.New("no answer")
				}
				return nil
			},
		}
	}
	runCtx, stop := context.WithCancel(ctx)
	var running sync.WaitGroup
	t.Cleanup(func() {
		stop()
		running.Wait()
	})
	// start returns once a new worker of each kind waits for the store.
	start := func() {
		t.Helper()
		batches, err := natsdeps.NewBatchWorker(config("batches"), func(_ context.Context, msgs []jetstream.Msg) []error {
			errs := make([]error, len(msgs))
			for i, msg := range msgs {
				errs[i] = store("batches", msg)
			}
			return errs
		}, client)
		if err != nil {
			t.Fatalf("NewBatchWorker: %v", err)
		}
		singles, err := natsdeps.NewWorker(config("singles"), func(_ context.Context, msg jetstream.Msg) error {
			return store("singles", msg)
		}, client)
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		for _, w := range []natsdeps.Worker{batches, singles} {
			natsdeps.SetStorePoll(w, 50*time.Millisecond)
			running.Go(func() {
				if err := w.Start(runCtx); err != nil {
					t.Errorf("Start: %v", err)
				}
			})
		}
		for range cap(asked) {
			select {
			case <-asked:
			case <-time.After(20 * time.Second):
				t.Fatal("a worker never asked for the store")
			}
		}
	}

	start()
	time.Sleep(2 * time.Second) // past the ack wait
	start()                     // NATS would hand these whatever the first ones don't hold
	down.Store(false)

	for _, worker := range []string{"batches", "singles"} {
		var info *jetstream.ConsumerInfo
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			cons, err := js.Consumer(ctx, "events", worker)
			if err != nil {
				t.Fatalf("consumer %s: %v", worker, err)
			}
			if info, err = cons.Info(ctx); err != nil {
				t.Fatalf("consumer info: %v", err)
			}
			if info.NumAckPending == 0 && info.NumPending == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: 5s after the outage %d unacked, %d undelivered", worker, info.NumAckPending, info.NumPending)
			}
		}
		if info.Delivered.Consumer != uint64(len(published)) {
			t.Errorf("%s: %d deliveries of %d messages, want one each", worker, info.Delivered.Consumer, len(published))
		}
		mu.Lock()
		got := slices.Sorted(slices.Values(stored[worker]))
		mu.Unlock()
		if !slices.Equal(got, published) {
			t.Errorf("%s stored %v, want each of %v once", worker, got, published)
		}
	}
	dlq, err := js.Stream(ctx, "dlq-events")
	if err != nil {
		t.Fatalf("DLQ stream: %v", err)
	}
	info, err := dlq.Info(ctx)
	if err != nil {
		t.Fatalf("DLQ info: %v", err)
	}
	if info.State.Msgs != 0 {
		t.Errorf("%d dead-letters, want none", info.State.Msgs)
	}
}
