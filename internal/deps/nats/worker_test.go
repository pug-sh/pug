package nats

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// fakeMsg implements jetstream.Msg for disposition tests. Only the methods
// handleMessage/publishToDLQ touch are overridden; the embedded nil interface
// satisfies the rest (never called). Ack/Nak/NakWithDelay/Term record calls so
// tests can assert which disposition handleMessage chose.
type fakeMsg struct {
	jetstream.Msg
	data    []byte
	subject string
	headers nats.Header
	meta    *jetstream.MsgMetadata
	metaErr error

	ackCalls  int
	nakCalls  int
	nakDelays []time.Duration
	termCalls int
	holds     atomic.Int32 // counted from the goroutine that holds the message
}

func (m *fakeMsg) Data() []byte                              { return m.data }
func (m *fakeMsg) Subject() string                           { return m.subject }
func (m *fakeMsg) Headers() nats.Header                      { return m.headers }
func (m *fakeMsg) Metadata() (*jetstream.MsgMetadata, error) { return m.meta, m.metaErr }
func (m *fakeMsg) Ack() error                                { m.ackCalls++; return nil }
func (m *fakeMsg) Nak() error                                { m.nakCalls++; return nil }
func (m *fakeMsg) NakWithDelay(d time.Duration) error {
	m.nakCalls++
	m.nakDelays = append(m.nakDelays, d)
	return nil
}
func (m *fakeMsg) Term() error       { m.termCalls++; return nil }
func (m *fakeMsg) InProgress() error { m.holds.Add(1); return nil }

// fakeJetStream implements jetstream.JetStream for DLQ tests. publishToDLQ only
// calls PublishMsg, so the embedded nil interface covers everything else.
type fakeJetStream struct {
	jetstream.JetStream
	mu            sync.Mutex // separate processor calls settle concurrently
	publishErr    error
	published     []*nats.Msg
	publishCtxErr error // set if PublishMsg was ever called with a dead context
	onPublish     func()
}

func (f *fakeJetStream) PublishMsg(ctx context.Context, msg *nats.Msg, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onPublish != nil {
		f.onPublish()
	}
	// Context-aware so tests can observe whether the DLQ publish ran on a LIVE
	// context. A publish attempted on an already-cancelled context records nothing
	// in published and fails: exactly the failure that occurs if dlqContext stops
	// shedding a shutdown's cancellation (the headline DLQ-loss bug). Existing
	// callers pass a live context, so their behavior is unchanged.
	if err := ctx.Err(); err != nil {
		f.publishCtxErr = err
		return nil, err
	}
	f.published = append(f.published, msg)
	if f.publishErr != nil {
		return nil, f.publishErr
	}
	return &jetstream.PubAck{}, nil
}

func newTestWorker(proc MessageProcessor, js jetstream.JetStream) *natsWorker {
	return &natsWorker{
		config: WorkerConfig{
			StreamName:        "s",
			ConsumerName:      "c",
			MaxDeliver:        3,
			ProcessingTimeout: 5 * time.Second,
			BackOff:           []time.Duration{1 * time.Second, 5 * time.Second, 15 * time.Second},
			DLQSubject:        "dlq.s",
		},
		processor: proc,
		js:        js,
	}
}

func failProc(context.Context, jetstream.Msg) error { return errors.New("boom") }

func TestNakBackoff(t *testing.T) {
	schedule := []time.Duration{1 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second}
	w := &natsWorker{config: WorkerConfig{BackOff: schedule}}

	tests := []struct {
		name         string
		numDelivered uint64
		want         time.Duration
	}{
		{"metadata unavailable clamps to first", 0, 1 * time.Second},
		{"first attempt", 1, 1 * time.Second},
		{"second attempt", 2, 5 * time.Second},
		{"third attempt", 3, 15 * time.Second},
		{"fourth attempt", 4, 30 * time.Second},
		{"beyond schedule reuses last", 9, 30 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := w.nakBackoff(tt.numDelivered); got != tt.want {
				t.Errorf("nakBackoff(%d) = %v, want %v", tt.numDelivered, got, tt.want)
			}
		})
	}
}

// An empty schedule means immediate redelivery (delay 0), matching the prior
// bare-Nak behavior so a worker that explicitly clears BackOff opts back out.
func TestNakBackoffEmptySchedule(t *testing.T) {
	w := &natsWorker{config: WorkerConfig{BackOff: nil}}
	for _, n := range []uint64{0, 1, 3, 100} {
		if got := w.nakBackoff(n); got != 0 {
			t.Errorf("nakBackoff(%d) with empty schedule = %v, want 0", n, got)
		}
	}
}

// NewWorker applies defaultBackOff() when the caller leaves it unset, so every
// worker gets spaced retries without per-worker wiring.
func TestNewWorkerDefaultsBackOff(t *testing.T) {
	w, err := NewWorker(WorkerConfig{
		StreamName:   "s",
		ConsumerName: "c",
		DurableName:  "d",
		DLQSubject:   "dlq.s",
	}, func(_ context.Context, _ jetstream.Msg) error { return nil }, &NATSClient{})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	nw := w.(*natsWorker)
	if len(nw.config.BackOff) != len(defaultBackOff()) {
		t.Fatalf("BackOff = %v, want default %v", nw.config.BackOff, defaultBackOff())
	}
}

// NewWorker validates a custom BackOff: a non-positive entry would hand
// NakWithDelay a zero/negative delay, silently defeating the backoff for that
// attempt, so it is rejected at construction (the same boundary that validates
// every other WorkerConfig field).
func TestNewWorkerRejectsNonPositiveBackOff(t *testing.T) {
	_, err := NewWorker(WorkerConfig{
		StreamName:   "s",
		ConsumerName: "c",
		DurableName:  "d",
		DLQSubject:   "dlq.s",
		BackOff:      []time.Duration{1 * time.Second, 0, 5 * time.Second},
	}, func(_ context.Context, _ jetstream.Msg) error { return nil }, &NATSClient{})
	if err == nil {
		t.Fatal("NewWorker accepted a BackOff with a non-positive entry, want error")
	}
}

func TestWorkerHealthCheck(t *testing.T) {
	w := &natsWorker{config: WorkerConfig{StreamName: "s", ConsumerName: "c"}}

	if ok, err := w.HealthCheck(); ok || err == nil {
		t.Fatalf("fresh worker: got (ok=%v, err=%v), want unhealthy with error", ok, err)
	}

	w.healthy.Store(true)
	if ok, err := w.HealthCheck(); !ok || err != nil {
		t.Fatalf("healthy worker: got (ok=%v, err=%v), want healthy with no error", ok, err)
	}

	w.healthy.Store(false)
	if ok, _ := w.HealthCheck(); ok {
		t.Fatal("unhealthy worker reported healthy")
	}
}

// Ready (readiness) requires BOTH that the worker has started consuming AND that
// its NATS connection is currently live — distinct from HealthCheck (liveness),
// which only tracks whether the consume loop is wedged. A disconnected worker is
// not ready (pull it from rotation) but not necessarily dead (don't restart it).
func TestWorkerReady(t *testing.T) {
	w := &natsWorker{
		config:    WorkerConfig{StreamName: "s", ConsumerName: "c"},
		connected: func() bool { return true },
	}

	if ok, err := w.Ready(); ok || err == nil {
		t.Fatalf("not started: got (ok=%v, err=%v), want not ready with error", ok, err)
	}

	w.started.Store(true)
	if ok, err := w.Ready(); !ok || err != nil {
		t.Fatalf("started + connected: got (ok=%v, err=%v), want ready with no error", ok, err)
	}

	w.connected = func() bool { return false }
	if ok, err := w.Ready(); ok || err == nil {
		t.Fatalf("started but NATS down: got (ok=%v, err=%v), want not ready with error", ok, err)
	}
}

// Ready must fail closed — not panic — when the connectivity probe is unwired
// (nil connected func). NewWorker always sets it, but the defensive nil guard in
// Ready has no other test pinning it, so a regression that drops the guard would
// otherwise surface only as a nil-func panic in production.
func TestWorkerReadyNilConnectedFailsClosed(t *testing.T) {
	w := &natsWorker{config: WorkerConfig{StreamName: "s", ConsumerName: "c"}} // connected left nil
	w.started.Store(true)

	if ok, err := w.Ready(); ok || err == nil {
		t.Fatalf("nil connected: got (ok=%v, err=%v), want not ready with error", ok, err)
	}
}

// The registry snapshots report the first failing worker — liveness via
// HealthCheck, readiness via Ready. A fresh healthRegistry per case needs no
// process-global save/restore, which is exactly the test-pollution hazard that
// boxing the registry into a value type removes.
func TestHealthSnapshot(t *testing.T) {
	okWorker := &natsWorker{config: WorkerConfig{StreamName: "a", ConsumerName: "a"}, connected: func() bool { return true }}
	okWorker.healthy.Store(true)
	okWorker.started.Store(true)

	// Liveness: all healthy → nil; one unhealthy → error.
	unhealthy := &natsWorker{config: WorkerConfig{StreamName: "b", ConsumerName: "b"}}
	if err := (&healthRegistry{workers: []Worker{okWorker}}).livenessSnapshot(); err != nil {
		t.Fatalf("liveness all healthy: got %v, want nil", err)
	}
	if err := (&healthRegistry{workers: []Worker{okWorker, unhealthy}}).livenessSnapshot(); err == nil {
		t.Fatal("liveness with one unhealthy worker: got nil, want error")
	}

	// Readiness: all ready → nil; one not-ready (NATS down) → error.
	notReady := &natsWorker{config: WorkerConfig{StreamName: "c", ConsumerName: "c"}, connected: func() bool { return false }}
	notReady.started.Store(true)
	if err := (&healthRegistry{workers: []Worker{okWorker}}).readinessSnapshot(); err != nil {
		t.Fatalf("readiness all ready: got %v, want nil", err)
	}
	if err := (&healthRegistry{workers: []Worker{okWorker, notReady}}).readinessSnapshot(); err == nil {
		t.Fatal("readiness with one not-ready worker: got nil, want error")
	}
}

// dlqContext must shed a context that is already done, as during a shutdown, so the
// DLQ publish is not dead on arrival.
func TestDLQContextShedsDeadline(t *testing.T) {
	procCtx, cancel := context.WithTimeout(context.Background(), -time.Second) // already expired
	defer cancel()
	if procCtx.Err() == nil {
		t.Fatal("precondition: expected procCtx to be expired")
	}

	dlqCtx, dlqCancel := dlqContext(procCtx)
	defer dlqCancel()

	if err := dlqCtx.Err(); err != nil {
		t.Fatalf("dlqContext is already done (err=%v); the expired deadline was not shed", err)
	}
	deadline, ok := dlqCtx.Deadline()
	if !ok {
		t.Fatal("dlqContext has no deadline; want a fresh bounded timeout")
	}
	if got := time.Until(deadline); got <= 0 {
		t.Fatalf("dlqContext deadline already passed (%v); want ~%v in the future", got, dlqPublishTimeout)
	}
}

// A retryable failure before the last delivery naks with the backoff delay for
// that attempt — this is the core Nak()→NakWithDelay wiring, asserting the delay
// is actually threaded through (not dropped to 0 or a bare Nak).
func TestHandleMessageNaksWithBackoffOnNonLastFailure(t *testing.T) {
	m := &fakeMsg{subject: "s.sub", meta: &jetstream.MsgMetadata{NumDelivered: 2}} // MaxDeliver 3 → not last
	w := newTestWorker(failProc, nil)

	w.handleMessage(context.Background(), m)

	if m.nakCalls != 1 {
		t.Fatalf("nakCalls = %d, want 1", m.nakCalls)
	}
	if len(m.nakDelays) != 1 || m.nakDelays[0] != 5*time.Second {
		t.Fatalf("nakDelays = %v, want [5s] (nakBackoff(2) = BackOff[1])", m.nakDelays)
	}
	if m.termCalls != 0 || m.ackCalls != 0 {
		t.Fatalf("unexpected disposition: term=%d ack=%d", m.termCalls, m.ackCalls)
	}
}

// On the final delivery a retryable failure is dead-lettered and terminated,
// not naked for another (impossible) retry.
func TestHandleMessageRoutesToDLQOnLastFailure(t *testing.T) {
	m := &fakeMsg{subject: "s.sub", meta: &jetstream.MsgMetadata{NumDelivered: 3}} // == MaxDeliver → last
	js := &fakeJetStream{}
	w := newTestWorker(failProc, js)

	w.handleMessage(context.Background(), m)

	if len(js.published) != 1 {
		t.Fatalf("DLQ published = %d, want 1", len(js.published))
	}
	if js.published[0].Subject != "dlq.s" {
		t.Fatalf("DLQ subject = %q, want dlq.s", js.published[0].Subject)
	}
	if m.termCalls != 1 {
		t.Fatalf("termCalls = %d, want 1", m.termCalls)
	}
	if m.nakCalls != 0 {
		t.Fatalf("nakCalls = %d, want 0 (retries exhausted, must not re-nak)", m.nakCalls)
	}
}

// A PermanentError is dead-lettered immediately on the first delivery — it must
// not consume retries — and its With() metadata is copied onto the DLQ message.
func TestHandleMessageRoutesPermanentErrorToDLQWithoutRetry(t *testing.T) {
	m := &fakeMsg{subject: "s.sub", meta: &jetstream.MsgMetadata{NumDelivered: 1}} // first delivery
	js := &fakeJetStream{}
	permErr := NewPermanentError(errors.New("poison")).With("reason_code", "bad_proto")
	w := newTestWorker(func(context.Context, jetstream.Msg) error { return permErr }, js)

	w.handleMessage(context.Background(), m)

	if len(js.published) != 1 {
		t.Fatalf("DLQ published = %d, want 1", len(js.published))
	}
	if got := js.published[0].Header.Get("reason_code"); got != "bad_proto" {
		t.Fatalf("DLQ header reason_code = %q, want bad_proto", got)
	}
	if m.termCalls != 1 {
		t.Fatalf("termCalls = %d, want 1", m.termCalls)
	}
	if m.nakCalls != 0 {
		t.Fatalf("nakCalls = %d, want 0 (permanent errors are never retried)", m.nakCalls)
	}
}

// When the DLQ publish itself fails the message is still terminated (and counted as
// outcome=dropped), so that it can't loop forever. Only its own stream has it then, so
// the log must say under which number.
func TestHandleMessageTermsWhenDLQPublishFails(t *testing.T) {
	for name, err := range map[string]error{"last try": errors.New("boom"), "permanent": NewPermanentError(errors.New("poison"))} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(before) })

			m := &fakeMsg{subject: "s.sub", meta: &jetstream.MsgMetadata{NumDelivered: 3, Sequence: jetstream.SequencePair{Stream: 42}}}
			js := &fakeJetStream{publishErr: errors.New("dlq stream down")}
			w := newTestWorker(func(context.Context, jetstream.Msg) error { return err }, js)

			w.handleMessage(context.Background(), m)

			if len(js.published) != 1 {
				t.Fatalf("DLQ publish attempts = %d, want 1", len(js.published))
			}
			if m.termCalls != 1 {
				t.Fatalf("termCalls = %d, want 1 (must still Term on DLQ-publish failure)", m.termCalls)
			}
			if n := strings.Count(logs.String(), "stream_sequence=42"); n != 3 {
				t.Errorf("%d log lines name the message's number, want 3:\n%s", n, logs.String())
			}
		})
	}
}

// Missing metadata is treated as the last delivery so the message routes to the
// DLQ rather than risking an endless redelivery loop (single-snapshot routing).
func TestHandleMessageTreatsMissingMetadataAsLastDelivery(t *testing.T) {
	m := &fakeMsg{subject: "s.sub", metaErr: errors.New("no metadata")}
	js := &fakeJetStream{}
	w := newTestWorker(failProc, js)

	w.handleMessage(context.Background(), m)

	if len(js.published) != 1 {
		t.Fatalf("DLQ published = %d, want 1 (missing metadata must route to DLQ)", len(js.published))
	}
	if m.nakCalls != 0 {
		t.Fatalf("nakCalls = %d, want 0", m.nakCalls)
	}
	if m.termCalls != 1 {
		t.Fatalf("termCalls = %d, want 1", m.termCalls)
	}
}

// A successful processor result acks the message.
func TestHandleMessageAcksOnSuccess(t *testing.T) {
	m := &fakeMsg{subject: "s.sub", meta: &jetstream.MsgMetadata{NumDelivered: 1}}
	w := newTestWorker(func(context.Context, jetstream.Msg) error { return nil }, nil)

	w.handleMessage(context.Background(), m)

	if m.ackCalls != 1 {
		t.Fatalf("ackCalls = %d, want 1", m.ackCalls)
	}
	if m.nakCalls != 0 || m.termCalls != 0 {
		t.Fatalf("unexpected disposition: nak=%d term=%d", m.nakCalls, m.termCalls)
	}
}

func TestHandleMessageWaitsForItsStore(t *testing.T) {
	refused := errors.New("connection refused")
	for name, tc := range map[string]struct {
		tries      []error // what each try returns
		downChecks int     // how many checks find the store down before one finds it up
		delivery   uint64
		wantChecks int
		wantAck    int
		wantNak    int
		wantDLQ    int
	}{
		"down, on the last delivery":  {tries: []error{refused, nil}, downChecks: 3, delivery: 3, wantChecks: 4, wantAck: 1},
		"up":                          {tries: []error{refused}, delivery: 1, wantChecks: 1, wantNak: 1},
		"fails again once it is back": {tries: []error{refused, refused}, downChecks: 1, delivery: 1, wantChecks: 2, wantNak: 1},
		"can never be stored":         {tries: []error{NewPermanentError(refused)}, downChecks: 1, delivery: 1, wantDLQ: 1},
	} {
		t.Run(name, func(t *testing.T) {
			m := &fakeMsg{subject: "s.sub", meta: delivered(tc.delivery)}
			js := &fakeJetStream{}
			tries, checks := 0, 0
			w := newTestWorker(func(context.Context, jetstream.Msg) error {
				tries++
				return tc.tries[min(tries, len(tc.tries))-1]
			}, js)
			w.storePoll = time.Millisecond
			w.config.AckWait = time.Minute
			w.config.CheckStore = func(_ context.Context, err error) error {
				if checks++; !errors.Is(err, refused) {
					t.Errorf("asked about %v, want the try's error", err)
				}
				if checks <= tc.downChecks {
					return errors.New("no answer")
				}
				return nil
			}

			w.handleMessage(t.Context(), m)

			if tries != len(tc.tries) || checks != tc.wantChecks {
				t.Errorf("tries = %d, checks = %d; want %d and %d", tries, checks, len(tc.tries), tc.wantChecks)
			}
			if m.ackCalls != tc.wantAck || m.nakCalls != tc.wantNak || m.termCalls != tc.wantDLQ || len(js.published) != tc.wantDLQ {
				t.Errorf("ack=%d nak=%d term=%d dlq=%d; want %d, %d, %d, %d", m.ackCalls, m.nakCalls, m.termCalls,
					len(js.published), tc.wantAck, tc.wantNak, tc.wantDLQ, tc.wantDLQ)
			}
		})
	}
}

// Shutdown ends a wait at once, even during a check that ignores its context, and a last
// delivery still reaches the DLQ.
func TestHandleMessageStopsWaitingOnShutdown(t *testing.T) {
	m := &fakeMsg{subject: "s.sub", meta: delivered(3)}
	js := &fakeJetStream{}
	w := newTestWorker(failProc, js)
	w.config.AckWait = time.Minute
	asked, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	w.config.CheckStore = func(context.Context, error) error {
		close(asked)
		<-release
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		w.handleMessage(ctx, m)
		close(done)
	}()

	<-asked
	cancel()
	select {
	case <-done:
	case <-time.After(storeCheckTimeout / 2):
		t.Fatal("still waiting after shutdown")
	}
	if len(js.published) != 1 || js.published[0].Header.Get("error_reason") != "boom" || m.termCalls != 1 {
		t.Errorf("dlq = %v, term = %d; want the message with its try's error, terminated", js.published, m.termCalls)
	}
}

// NATS keeps hearing that a waiting message is in progress.
func TestHandleMessageHoldsAWaitingMessage(t *testing.T) {
	m := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	w := newTestWorker(failProc, nil)
	w.storePoll = time.Millisecond
	w.config.AckWait = 30 * time.Millisecond
	giveUp := time.Now().Add(5 * time.Second)
	w.config.CheckStore = func(context.Context, error) error {
		if m.holds.Load() < 3 && time.Now().Before(giveUp) {
			return errors.New("no answer")
		}
		return nil
	}

	w.handleMessage(t.Context(), m)

	if n := m.holds.Load(); n < 3 {
		t.Errorf("told NATS %d times that the message is in progress, want 3", n)
	}
}

// The first question gets no answer, as from a host that is off, and the next ones are refused
// for two minutes.
func TestWorkersWaitForASilentStore(t *testing.T) {
	for name, batches := range map[string]bool{"one at a time": false, "in batches": true} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(before) })

			synctest.Test(t, func(t *testing.T) {
				start, tries := time.Now(), 0
				try := func(ctx context.Context) error {
					if tries++; tries > 1 {
						return ctx.Err()
					}
					select {
					case <-ctx.Done():
					case <-time.After(time.Hour):
					}
					return errors.New("timed out")
				}
				var asks atomic.Int32
				config := WorkerConfig{
					StreamName: "s", ConsumerName: "c", DurableName: "c", DLQSubject: "dlq.s",
					ProcessingTimeout: 20 * time.Second, AckWait: 30 * time.Second,
					BatchSize: 1, BatchBytes: 1, BatchWait: time.Second,
					CheckStore: func(context.Context, error) error {
						n := asks.Add(1)
						if n == 1 {
							time.Sleep(30 * time.Second)
							return nil
						}
						// n is bounded for a wait that never pauses.
						if n < 100 && time.Since(start) < 141*time.Second {
							return errors.New("connection refused")
						}
						return nil
					},
				}
				msg := &fakeMsg{subject: "s.sub", meta: delivered(1)}
				if batches {
					w, err := NewBatchWorker(config, func(ctx context.Context, _ []jetstream.Msg) []error {
						return []error{try(ctx)}
					}, &NATSClient{})
					if err != nil {
						t.Fatalf("NewBatchWorker: %v", err)
					}
					w.(*natsWorker).handleBatch(t.Context(), []jetstream.Msg{msg})
				} else {
					w, err := NewWorker(config, func(ctx context.Context, _ jetstream.Msg) error { return try(ctx) }, &NATSClient{})
					if err != nil {
						t.Fatalf("NewWorker: %v", err)
					}
					w.(*natsWorker).handleMessage(t.Context(), msg)
				}

				// Asked at 0:20, then every 5s from 0:30 to 2:25. NATS is told every 10s.
				if tries != 2 || msg.ackCalls != 1 || asks.Load() != 25 || msg.holds.Load() != 14 {
					t.Errorf("tries = %d, acks = %d, asks = %d, holds = %d; want 2, 1, 25, 14",
						tries, msg.ackCalls, asks.Load(), msg.holds.Load())
				}
				time.Sleep(time.Minute) // the first question may still be open
			})

			for line, want := range map[string]int{"store is down": 2, "store is back": 1, "no answer in 5s": 1} {
				if got := strings.Count(logs.String(), line); got != want {
					t.Errorf("logged %q %d times, want %d", line, got, want)
				}
			}
		})
	}
}

// The headline DLQ-loss fix, tested end to end: a message that fails on its LAST
// delivery while its context is ALREADY cancelled, as during a shutdown, must still
// reach the DLQ. dlqContext sheds the cancellation before publishing. If that
// regresses, the context-aware fake records no publish and this test fails, which
// neither the isolated dlqContext unit test nor the live-context disposition tests
// would catch.
func TestHandleMessageReachesDLQOnAlreadyCancelledContext(t *testing.T) {
	m := &fakeMsg{subject: "s.sub", meta: &jetstream.MsgMetadata{NumDelivered: 3}} // == MaxDeliver → last
	js := &fakeJetStream{}
	w := newTestWorker(failProc, js)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled, as during a shutdown

	w.handleMessage(ctx, m)

	if len(js.published) != 1 {
		t.Fatalf("DLQ published = %d, want 1 (dlqContext must shed the cancellation); publishCtxErr=%v",
			len(js.published), js.publishCtxErr)
	}
	if m.termCalls != 1 {
		t.Fatalf("termCalls = %d, want 1", m.termCalls)
	}
}

// The DLQ copy must carry the diagnostic headers an operator inspects without
// deserializing the payload, the original headers must survive (e.g. trace
// context), and the payload itself must be byte-identical. These headers are the
// debugging surface for a dead-letter, so each is pinned.
func TestPublishToDLQEnrichesHeaders(t *testing.T) {
	m := &fakeMsg{
		subject: "s.sub",
		data:    []byte("payload"),
		headers: nats.Header{"traceparent": []string{"00-abc-def-01"}},
		meta: &jetstream.MsgMetadata{
			NumDelivered: 3, // == MaxDeliver → last delivery → DLQ
			Sequence:     jetstream.SequencePair{Stream: 42, Consumer: 7},
		},
	}
	js := &fakeJetStream{}
	w := newTestWorker(failProc, js)

	w.handleMessage(context.Background(), m)

	if len(js.published) != 1 {
		t.Fatalf("DLQ published = %d, want 1", len(js.published))
	}
	pub := js.published[0]
	want := map[string]string{
		"original_subject":  "s.sub",
		"original_stream":   "s",
		"original_consumer": "c",
		"error_reason":      "boom",
		"delivery_count":    "3",
		"stream_sequence":   "42",
		"traceparent":       "00-abc-def-01", // original header preserved onto the DLQ copy
	}
	for k, v := range want {
		if got := pub.Header.Get(k); got != v {
			t.Errorf("DLQ header %q = %q, want %q", k, got, v)
		}
	}
	if pub.Header.Get("dlq_timestamp") == "" {
		t.Error("DLQ header dlq_timestamp is empty, want an RFC3339 timestamp")
	}
	if string(pub.Data) != "payload" {
		t.Errorf("DLQ data = %q, want %q (payload must be carried verbatim)", pub.Data, "payload")
	}
}

func newTestBatchWorker(proc BatchProcessor, js jetstream.JetStream) *natsWorker {
	w := newTestWorker(nil, js)
	w.batchProcessor = proc
	w.shutdownGrace = batchShutdownGrace
	w.config.Concurrency = 4
	w.config.BatchSize = 10
	w.config.BatchBytes = 1 << 20
	w.config.BatchWait = time.Second
	w.maxPayload = func() int64 { return 1 << 20 }
	return w
}

func delivered(n uint64) *jetstream.MsgMetadata { return &jetstream.MsgMetadata{NumDelivered: n} }

func TestNewBatchWorkerValidatesBatchConfig(t *testing.T) {
	valid := WorkerConfig{
		StreamName:        "s",
		ConsumerName:      "c",
		DurableName:       "d",
		DLQSubject:        "dlq.s",
		ProcessingTimeout: 20 * time.Second,
		AckWait:           30 * time.Second,
		BatchSize:         10,
		BatchBytes:        1,
		BatchWait:         time.Second,
	}
	proc := func(_ context.Context, msgs []jetstream.Msg) []error { return make([]error, len(msgs)) }

	if _, err := NewBatchWorker(valid, proc, &NATSClient{}); err != nil {
		t.Fatalf("NewBatchWorker: %v", err)
	}

	for name, mutate := range map[string]func(*WorkerConfig){
		"no batch size":               func(c *WorkerConfig) { c.BatchSize = 0 },
		"no batch bytes":              func(c *WorkerConfig) { c.BatchBytes = 0 },
		"no batch wait":               func(c *WorkerConfig) { c.BatchWait = 0 },
		"fetch and process past ack":  func(c *WorkerConfig) { c.BatchWait = 10 * time.Second },
		"fetch and hold past ack":     func(c *WorkerConfig) { c.BatchWait, c.ProcessingTimeout = 20*time.Second, time.Second },
		"default timeouts past ack":   func(c *WorkerConfig) { c.ProcessingTimeout, c.AckWait = 0, 0 },
		"missing required base field": func(c *WorkerConfig) { c.DLQSubject = "" },
	} {
		t.Run(name, func(t *testing.T) {
			c := valid
			mutate(&c)
			if _, err := NewBatchWorker(c, proc, &NATSClient{}); err == nil {
				t.Fatal("NewBatchWorker accepted the config, want an error")
			}
		})
	}
}

// One processor call covers the batch, and each result settles its own message.
func TestHandleBatchSettlesEachMessageByItsError(t *testing.T) {
	ok := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	poison := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	retry := &fakeMsg{subject: "s.sub", meta: delivered(2)}
	js := &fakeJetStream{}
	calls := 0
	w := newTestBatchWorker(func(_ context.Context, msgs []jetstream.Msg) []error {
		calls++
		return []error{nil, NewPermanentError(errors.New("bad")), errors.New("down")}
	}, js)

	w.handleBatch(context.Background(), []jetstream.Msg{ok, poison, retry})

	if calls != 1 {
		t.Fatalf("processor calls = %d, want 1", calls)
	}
	if ok.ackCalls != 1 || ok.nakCalls+ok.termCalls != 0 {
		t.Errorf("ok: ack=%d nak=%d term=%d, want one ack", ok.ackCalls, ok.nakCalls, ok.termCalls)
	}
	if poison.termCalls != 1 || len(js.published) != 1 {
		t.Errorf("poison: term=%d dlq=%d, want terminated and dead-lettered", poison.termCalls, len(js.published))
	}
	if len(retry.nakDelays) != 1 || retry.nakDelays[0] != 5*time.Second {
		t.Errorf("retry: nakDelays = %v, want [5s]", retry.nakDelays)
	}
}

// A dead-letter's publish can take seconds, so the messages that only need an ack or a
// nak are settled before it.
func TestHandleBatchSettlesDeadLettersLast(t *testing.T) {
	poison := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	ok := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	retry := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	settledFirst := false
	js := &fakeJetStream{}
	js.onPublish = func() { settledFirst = ok.ackCalls == 1 && retry.nakCalls == 1 }
	w := newTestBatchWorker(func(context.Context, []jetstream.Msg) []error {
		return []error{NewPermanentError(errors.New("bad")), nil, errors.New("down")}
	}, js)

	w.handleBatch(context.Background(), []jetstream.Msg{poison, ok, retry})

	if len(js.published) != 1 || !settledFirst {
		t.Errorf("dlq=%d, acked and naked before it: %t; want one dead-letter, after both", len(js.published), settledFirst)
	}
}

// A span keeps 128 links by default, so each message's span links to the batch's too.
func TestHandleBatchLinksEveryMessageToTheBatchSpan(t *testing.T) {
	exporter, _ := setupOTel(t)
	msgs := make([]jetstream.Msg, 130)
	for i := range msgs {
		msgs[i] = &fakeMsg{subject: "s.sub", meta: delivered(1)}
	}
	w := newTestBatchWorker(func(_ context.Context, msgs []jetstream.Msg) []error {
		return make([]error, len(msgs))
	}, nil)

	w.handleBatch(context.Background(), msgs)

	spans := exporter.GetSpans()
	i := slices.IndexFunc(spans, func(s tracetest.SpanStub) bool { return s.Name == "process s" })
	if i < 0 {
		t.Fatal("no batch span")
	}
	linked := 0
	for _, s := range spans {
		if s.Name == "process s.sub" && len(s.Links) == 1 && s.Links[0].SpanContext.Equal(spans[i].SpanContext) {
			linked++
		}
	}
	if linked != len(msgs) {
		t.Errorf("%d of %d message spans link to the batch span", linked, len(msgs))
	}
}

// Each message on its last delivery gets a processor call of its own.
func TestHandleBatchProcessesLastDeliveriesAlone(t *testing.T) {
	fresh := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	retried := &fakeMsg{subject: "s.sub", meta: delivered(2)}
	last := &fakeMsg{subject: "s.sub", meta: delivered(3)}
	unknown := &fakeMsg{subject: "s.sub", metaErr: errors.New("no metadata")}
	var mu sync.Mutex
	var groups [][]jetstream.Msg
	w := newTestBatchWorker(func(_ context.Context, msgs []jetstream.Msg) []error {
		mu.Lock()
		defer mu.Unlock()
		groups = append(groups, msgs)
		return make([]error, len(msgs))
	}, nil)

	w.handleBatch(context.Background(), []jetstream.Msg{fresh, last, retried, unknown})

	want := [][]jetstream.Msg{{fresh, retried}, {last}, {unknown}}
	slices.SortFunc(groups, func(a, b []jetstream.Msg) int { return len(b) - len(a) })
	if len(groups) != 3 || !slices.Equal(groups[0], want[0]) ||
		!slices.ContainsFunc(groups[1:], func(g []jetstream.Msg) bool { return slices.Equal(g, want[1]) }) ||
		!slices.ContainsFunc(groups[1:], func(g []jetstream.Msg) bool { return slices.Equal(g, want[2]) }) {
		t.Fatalf("processor groups = %v, want %v in any order", groups, want)
	}
	for _, m := range []*fakeMsg{fresh, retried, last, unknown} {
		if m.ackCalls != 1 {
			t.Errorf("ackCalls = %d, want 1", m.ackCalls)
		}
	}
}

// Messages on their last delivery run alone, so only the one whose data fails is
// dead-lettered.
func TestHandleBatchDeadLettersOnlyTheMessageThatFailsAlone(t *testing.T) {
	innocent := &fakeMsg{subject: "s.sub", meta: delivered(3)}
	poison := &fakeMsg{subject: "s.sub", meta: delivered(3)}
	js := &fakeJetStream{}
	w := newTestBatchWorker(func(_ context.Context, msgs []jetstream.Msg) []error {
		errs := make([]error, len(msgs))
		if slices.Contains(msgs, jetstream.Msg(poison)) {
			for i := range errs {
				errs[i] = errors.New("insert rejected")
			}
		}
		return errs
	}, js)

	w.handleBatch(context.Background(), []jetstream.Msg{innocent, poison})

	if innocent.ackCalls != 1 || innocent.termCalls != 0 {
		t.Errorf("innocent: ack=%d term=%d, want acked", innocent.ackCalls, innocent.termCalls)
	}
	if poison.termCalls != 1 || len(js.published) != 1 {
		t.Errorf("poison: term=%d dlq=%d, want dead-lettered", poison.termCalls, len(js.published))
	}
}

// A processor that answers for the wrong number of messages acks none of them.
func TestHandleBatchRetriesWhenProcessorMiscounts(t *testing.T) {
	a := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	b := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	w := newTestBatchWorker(func(context.Context, []jetstream.Msg) []error { return []error{nil} }, nil)

	w.handleBatch(context.Background(), []jetstream.Msg{a, b})

	for _, m := range []*fakeMsg{a, b} {
		if m.ackCalls != 0 || m.nakCalls != 1 {
			t.Errorf("ack=%d nak=%d, want naked", m.ackCalls, m.nakCalls)
		}
	}
}

type fakeFetch struct {
	msgs []jetstream.Msg
	err  error
}

type fakeMessageBatch struct {
	msgs chan jetstream.Msg
	err  error
}

func (b *fakeMessageBatch) Messages() <-chan jetstream.Msg { return b.msgs }
func (b *fakeMessageBatch) Error() error                   { return b.err }

// fakeConsumer answers each Fetch with the next of fetches, then with nothing.
type fakeConsumer struct {
	jetstream.Consumer
	mu      sync.Mutex
	fetches []fakeFetch
	sizes   []int
	onFetch func()
}

func (c *fakeConsumer) Fetch(n int, _ ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
	if c.onFetch != nil {
		c.onFetch()
	}
	c.mu.Lock()
	c.sizes = append(c.sizes, n)
	var f fakeFetch
	if len(c.fetches) > 0 {
		f, c.fetches = c.fetches[0], c.fetches[1:]
	}
	c.mu.Unlock()
	if f.msgs == nil && f.err == nil {
		time.Sleep(5 * time.Millisecond)
	}
	ch := make(chan jetstream.Msg, len(f.msgs))
	for _, m := range f.msgs {
		ch <- m
	}
	close(ch)
	return &fakeMessageBatch{msgs: ch, err: f.err}, nil
}

// The pull ending just before the fetch's own deadline is the window closing, not a
// fault; any other error comes back with the messages that arrived before it.
func TestFetch(t *testing.T) {
	m := &fakeMsg{subject: "s.sub"}
	blip := errors.New("leadership change")
	for name, tc := range map[string]struct {
		fetch   fakeFetch
		wantErr error
	}{
		"window closed": {fakeFetch{msgs: []jetstream.Msg{m}, err: context.DeadlineExceeded}, nil},
		"failed":        {fakeFetch{msgs: []jetstream.Msg{m}, err: blip}, blip},
	} {
		t.Run(name, func(t *testing.T) {
			w := newTestBatchWorker(nil, nil)
			c := &fakeConsumer{fetches: []fakeFetch{tc.fetch}}
			w.consumer = c

			msgs, err := w.fetch(context.Background())
			if !errors.Is(err, tc.wantErr) || len(msgs) != 1 {
				t.Fatalf("fetch = %d msgs, %v; want 1 msg, %v", len(msgs), err, tc.wantErr)
			}
			if !slices.Equal(c.sizes, []int{w.config.BatchSize}) {
				t.Fatalf("fetch sizes = %v, want [%d]", c.sizes, w.config.BatchSize)
			}
		})
	}
}

// The byte limit follows max_payload up across reconnects and never back down, as
// messages stored under a higher one stay in the stream.
func TestFetchByteLimitOnlyRises(t *testing.T) {
	w := newTestBatchWorker(nil, nil)
	w.consumer = &fakeConsumer{}
	for _, payload := range []int64{8 << 20, 1 << 20} {
		w.maxPayload = func() int64 { return payload }
		if _, err := w.fetch(context.Background()); err != nil {
			t.Fatalf("fetch: %v", err)
		}
	}
	if want := 8<<20 + fetchFraming; w.config.BatchBytes != want {
		t.Errorf("BatchBytes = %d, want %d", w.config.BatchBytes, want)
	}
}

// While the store is down, what was stored is acked and what never can be is dead-lettered;
// only the rest waits, and is tried again together.
func TestHandleBatchOnlyFailedMessagesWait(t *testing.T) {
	stored := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	poison := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	a := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	b := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	refused := errors.New("connection refused")
	var calls [][]jetstream.Msg
	w := newTestBatchWorker(func(_ context.Context, msgs []jetstream.Msg) []error {
		if calls = append(calls, msgs); len(calls) == 1 {
			return []error{nil, refused, NewPermanentError(errors.New("bad")), refused}
		}
		return make([]error, len(msgs))
	}, &fakeJetStream{})
	w.storePoll = time.Millisecond
	w.config.AckWait = time.Minute
	down := true
	w.config.CheckStore = func(context.Context, error) error {
		if !down {
			return nil
		}
		down = false
		if stored.ackCalls != 1 || poison.termCalls != 1 {
			t.Errorf("before the wait: stored acked %d times, poison terminated %d; want 1 and 1", stored.ackCalls, poison.termCalls)
		}
		return errors.New("no answer")
	}

	w.handleBatch(t.Context(), []jetstream.Msg{stored, a, poison, b})

	if len(calls) != 2 || !slices.Equal(calls[1], []jetstream.Msg{a, b}) {
		t.Fatalf("processor calls = %v, want a second one with a and b", calls)
	}
	for _, m := range []*fakeMsg{stored, a, b} {
		if m.ackCalls != 1 || m.nakCalls != 0 {
			t.Errorf("ack=%d nak=%d, want acked once", m.ackCalls, m.nakCalls)
		}
	}
}

// A batch that takes its store down each time still uses up its tries.
func TestHandleBatchWaitsOncePerDelivery(t *testing.T) {
	m := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	tries, checks := 0, 0
	w := newTestBatchWorker(func(context.Context, []jetstream.Msg) []error {
		if tries++; tries > 2 {
			return []error{nil}
		}
		return []error{errors.New("connection reset")}
	}, nil)
	w.storePoll = time.Millisecond
	w.config.AckWait = time.Minute
	w.config.CheckStore = func(context.Context, error) error {
		if checks++; checks%2 == 1 {
			return errors.New("no answer")
		}
		return nil
	}

	w.handleBatch(t.Context(), []jetstream.Msg{m})

	if tries != 2 || m.nakCalls != 1 || m.ackCalls != 0 {
		t.Errorf("tries = %d, nak = %d, ack = %d; want 2, 1, 0", tries, m.nakCalls, m.ackCalls)
	}
}

// The loop hands each fetch to handleBatch, rides out a failed fetch, and stops once
// its context is canceled.
func TestRunBatchLoop(t *testing.T) {
	m1 := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	m2 := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	m3 := &fakeMsg{subject: "s.sub", meta: delivered(1)}
	var mu sync.Mutex
	var calls [][]jetstream.Msg
	w := newTestBatchWorker(func(_ context.Context, msgs []jetstream.Msg) []error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, msgs)
		return make([]error, len(msgs))
	}, nil)
	w.consumer = &fakeConsumer{fetches: []fakeFetch{
		{msgs: []jetstream.Msg{m1, m2}},
		{msgs: []jetstream.Msg{m3}, err: errors.New("leadership change")},
	}}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		w.runBatchLoop(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(calls)
		mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("processor calls = %d after 5s, want 2", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	if !slices.Equal(calls[0], []jetstream.Msg{m1, m2}) || !slices.Equal(calls[1], []jetstream.Msg{m3}) {
		t.Fatalf("calls = %v, want [[m1 m2] [m3]]", calls)
	}
	for _, m := range []*fakeMsg{m1, m2, m3} {
		if m.ackCalls != 1 {
			t.Errorf("ackCalls = %d, want 1", m.ackCalls)
		}
	}
	if ok, _ := w.HealthCheck(); !ok {
		t.Error("one failed fetch marked the worker unhealthy")
	}
}

// A fetch in hand when shutdown cancels the loop is processed on a live context, so its
// last delivery is stored, not dead-lettered; a loop that starts after shutdown pulls
// nothing.
func TestRunBatchLoopFinishesTheFetchInHandOnShutdown(t *testing.T) {
	m := &fakeMsg{subject: "s.sub", meta: delivered(3)}
	js := &fakeJetStream{}
	w := newTestBatchWorker(func(ctx context.Context, msgs []jetstream.Msg) []error {
		return slices.Repeat([]error{ctx.Err()}, len(msgs))
	}, js)
	ctx, cancel := context.WithCancel(context.Background())
	c := &fakeConsumer{fetches: []fakeFetch{{msgs: []jetstream.Msg{m}, err: context.Canceled}}, onFetch: cancel}
	w.consumer = c

	w.runBatchLoop(ctx)
	w.runBatchLoop(ctx)

	if m.ackCalls != 1 || m.termCalls != 0 || len(js.published) != 0 {
		t.Errorf("ack=%d term=%d dlq=%d, want acked", m.ackCalls, m.termCalls, len(js.published))
	}
	if len(c.sizes) != 1 {
		t.Errorf("fetches = %d, want 1", len(c.sizes))
	}
}

// Processing still running when the shutdown grace ends is canceled, so its last
// delivery is dead-lettered before Start stops waiting.
func TestRunBatchLoopCancelsProcessingAfterTheShutdownGrace(t *testing.T) {
	m := &fakeMsg{subject: "s.sub", meta: delivered(3)}
	js := &fakeJetStream{}
	started := make(chan struct{})
	w := newTestBatchWorker(func(ctx context.Context, msgs []jetstream.Msg) []error {
		close(started)
		<-ctx.Done()
		return slices.Repeat([]error{ctx.Err()}, len(msgs))
	}, js)
	w.shutdownGrace = 50 * time.Millisecond
	w.config.ProcessingTimeout = time.Minute
	w.consumer = &fakeConsumer{fetches: []fakeFetch{{msgs: []jetstream.Msg{m}}}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		w.runBatchLoop(ctx)
		close(done)
	}()

	<-started
	start := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("processing still running 5s after shutdown")
	}

	if elapsed := time.Since(start); elapsed < w.shutdownGrace {
		t.Errorf("processing canceled %s after shutdown, inside the %s grace", elapsed, w.shutdownGrace)
	}
	if m.termCalls != 1 || len(js.published) != 1 {
		t.Errorf("term=%d dlq=%d, want dead-lettered", m.termCalls, len(js.published))
	}
}
