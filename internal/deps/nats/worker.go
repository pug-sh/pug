package nats

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

// PermanentError wraps errors that should not be retried. When a worker
// receives a PermanentError, the message is published to the configured DLQ
// subject and then terminated (not nacked for redelivery). Use for unrecoverable
// failures such as corrupt protobuf data. Use NewPermanentError to construct.
//
// Attach structured context via With() — these key-value pairs are written as
// individual DLQ message headers for filtering and inspection without
// deserializing the payload.
type PermanentError struct {
	err      error
	metadata map[string]string
}

// NewPermanentError wraps err as a PermanentError. Panics if err is nil.
func NewPermanentError(err error) *PermanentError {
	if err == nil {
		panic("nats: NewPermanentError called with nil error")
	}
	return &PermanentError{err: err}
}

// With attaches structured key-value metadata to the error. These are written
// as headers on the DLQ message. Use lowercase snake_case keys.
func (e *PermanentError) With(key, value string) *PermanentError {
	if e.metadata == nil {
		e.metadata = make(map[string]string)
	}
	e.metadata[key] = value
	return e
}

// Metadata returns the structured context attached via With().
func (e *PermanentError) Metadata() map[string]string { return e.metadata }

func (e *PermanentError) Error() string { return e.err.Error() }
func (e *PermanentError) Unwrap() error { return e.err }

func IsPermanentError(err error) bool {
	_, ok := errors.AsType[*PermanentError](err)
	return ok
}

type MessageProcessor func(context.Context, jetstream.Msg) error

// BatchProcessor handles msgs together and returns one error per message, in order.
// Each error settles its message as a MessageProcessor's error does, so return a
// PermanentError only for the message at fault.
type BatchProcessor func(context.Context, []jetstream.Msg) []error

// WorkerConfig configures a NATS JetStream worker: the stream/consumer it binds,
// its concurrency and timeouts, the retryable-failure backoff schedule, and the
// DLQ subject dead-lettered messages are published to. NewWorker and NewBatchWorker
// validate the required fields and fill defaults for the rest.
type WorkerConfig struct {
	StreamName        string
	ConsumerName      string
	DurableName       string
	FilterSubject     string
	Concurrency       int
	ProcessingTimeout time.Duration
	MaxDeliver        int
	AckWait           time.Duration
	// NewBatchWorker only. A fetch ends at BatchSize messages, at BatchBytes, or after
	// BatchWait. Unacked messages hold the consumer's MaxAckPending (1000) slots, so keep
	// BatchSize times the replicas under it, or fetches come back partial after BatchWait.
	BatchSize  int
	BatchBytes int
	BatchWait  time.Duration
	// BackOff is the redelivery-delay schedule applied to retryable failures via
	// NakWithDelay: the delay before the i-th redelivery is BackOff[i-1], with the
	// last entry reused for any further attempts. It is applied worker-side rather
	// than via the consumer's BackOff field because that field overrides AckWait
	// (letting the server redeliver mid-processing) and is bypassed for nack'ed
	// messages — and this worker always Naks explicitly. Leave it unset and
	// the constructors fill in defaultBackOff(); a custom schedule must be non-empty
	// with positive entries, which they validate.
	BackOff    []time.Duration
	DLQSubject string
	// CheckStore returns an error while the store takes no writes, given what a try failed
	// with. The worker then holds its messages, fetches no more, and tries them again once
	// the store is back, in the same delivery. Unset, every failed try counts.
	CheckStore func(ctx context.Context, err error) error
}

type Worker interface {
	Start(ctx context.Context) error
	// HealthCheck reports liveness: false means the consume loop is wedged and the
	// process should be restarted. Backs the /healthz endpoint.
	HealthCheck() (bool, error)
	// Ready reports readiness: true once the worker has started consuming and its
	// NATS connection is live. A not-ready worker should be pulled from rotation /
	// gate a rollout, but not necessarily restarted. Backs the /readyz endpoint.
	Ready() (bool, error)
}

// A loop that fails this many times in a row marks the worker unhealthy and restarts.
const (
	maxConsecutiveErrors = 10
	errorBackoff         = 500 * time.Millisecond
)

const (
	DefaultConcurrency       = 1
	DefaultProcessingTimeout = 30 * time.Second
	DefaultMaxDeliver        = 3
	DefaultAckWait           = 30 * time.Second
)

// defaultBackOff returns the redelivery-delay schedule used when
// WorkerConfig.BackOff is unset. It spaces retries out so a transient downstream
// outage that no CheckStore waits out is ridden out across attempts
// instead of burning every delivery in a tight loop and dead-lettering recoverable
// messages. It returns a fresh slice on each call, so each worker owns its copy
// and there is no shared mutable package state to guard. The four intervals are
// sized to the production consumer config (every consumer in consumers.yaml sets
// max_deliver: 5, so deliveries 1–4 are nak'd with these delays and the 5th
// dead-letters); DefaultMaxDeliver=3 above is only the fallback for a consumer
// that omits max_deliver entirely.
func defaultBackOff() []time.Duration {
	return []time.Duration{
		1 * time.Second,
		5 * time.Second,
		15 * time.Second,
		30 * time.Second,
	}
}

// How often a waiting worker asks whether its store is back, how long one answer may take,
// and how often it says that it still waits.
const (
	storePoll         = 5 * time.Second
	storeCheckTimeout = 5 * time.Second
	storeDownLogEvery = time.Minute
)

type natsWorker struct {
	config         WorkerConfig
	processor      MessageProcessor
	batchProcessor BatchProcessor
	shutdownGrace  time.Duration
	storePoll      time.Duration
	storeDownLog   atomic.Int64 // Unix time of the last "store is down" line, 0 while it is up
	consumer       jetstream.Consumer
	js             jetstream.JetStream
	// connected reports whether the underlying NATS connection is live; it backs
	// the readiness check. Injected (rather than holding the *NATSClient) so Ready
	// is unit-testable without a real connection.
	connected  func() bool
	maxPayload func() int64
	wg         sync.WaitGroup
	healthy    atomic.Bool
	started    atomic.Bool
}

func NewWorker(config WorkerConfig, processor MessageProcessor, client *NATSClient) (Worker, error) {
	if processor == nil {
		return nil, errors.New("nats: processor must not be nil")
	}
	config, err := withDefaults(config)
	if err != nil {
		return nil, err
	}
	return &natsWorker{
		config:    config,
		processor: processor,
		storePoll: storePoll,
		js:        client.GetJetStream(),
		connected: client.IsConnected,
	}, nil
}

// fetchFraming is room for the subject, reply subject and headers the server counts
// against a fetch's max bytes, beyond a message's max_payload.
const fetchFraming = 64 << 10

// NewBatchWorker returns a worker that fetches messages in batches and hands each batch
// to processor, except that a message on its last delivery is processed alone, so the
// attempt that exhausts its retries is its own.
func NewBatchWorker(config WorkerConfig, processor BatchProcessor, client *NATSClient) (Worker, error) {
	if processor == nil {
		return nil, errors.New("nats: processor must not be nil")
	}
	config, err := withDefaults(config)
	if err != nil {
		return nil, err
	}
	if config.BatchSize <= 0 || config.BatchBytes <= 0 || config.BatchWait <= 0 {
		return nil, errors.New("nats: a batch worker needs a positive BatchSize, BatchBytes and BatchWait")
	}
	// A batch's first message waits out the fetch before its processing starts, and before
	// hold's first tick.
	if config.BatchWait+max(config.ProcessingTimeout, config.AckWait/3) >= config.AckWait {
		return nil, fmt.Errorf("nats: BatchWait %s plus the longer of ProcessingTimeout %s and a third of AckWait must stay under AckWait %s",
			config.BatchWait, config.ProcessingTimeout, config.AckWait)
	}
	return &natsWorker{
		config:         config,
		batchProcessor: processor,
		shutdownGrace:  batchShutdownGrace,
		storePoll:      storePoll,
		js:             client.GetJetStream(),
		connected:      client.IsConnected,
		maxPayload:     client.MaxPayload,
	}, nil
}

func withDefaults(config WorkerConfig) (WorkerConfig, error) {
	if config.StreamName == "" {
		return config, errors.New("nats: WorkerConfig.StreamName is required")
	}
	if config.ConsumerName == "" {
		return config, errors.New("nats: WorkerConfig.ConsumerName is required")
	}
	if config.DurableName == "" {
		return config, errors.New("nats: WorkerConfig.DurableName is required")
	}
	if config.DLQSubject == "" {
		return config, errors.New("nats: WorkerConfig.DLQSubject is required")
	}
	if config.Concurrency <= 0 {
		config.Concurrency = DefaultConcurrency
	}
	if config.ProcessingTimeout <= 0 {
		config.ProcessingTimeout = DefaultProcessingTimeout
	}
	// Safety net: ensure a finite retry limit even if YAML config omits max_deliver
	if config.MaxDeliver <= 0 {
		config.MaxDeliver = DefaultMaxDeliver
	}
	if config.AckWait <= 0 {
		config.AckWait = DefaultAckWait
	}
	for i, d := range config.BackOff {
		if d <= 0 {
			return config, fmt.Errorf("nats: WorkerConfig.BackOff[%d] must be positive, got %s", i, d)
		}
	}
	if len(config.BackOff) == 0 {
		config.BackOff = defaultBackOff()
	}
	return config, nil
}

var errWorkerAlreadyStarted = errors.New("nats: worker already started")

func (w *natsWorker) Start(ctx context.Context) error {
	if !w.started.CompareAndSwap(false, true) {
		return errWorkerAlreadyStarted
	}

	consumerConfig := jetstream.ConsumerConfig{
		Name:          w.config.ConsumerName,
		Durable:       w.config.DurableName,
		AckPolicy:     jetstream.AckExplicitPolicy,
		MaxDeliver:    w.config.MaxDeliver,
		AckWait:       w.config.AckWait,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		ReplayPolicy:  jetstream.ReplayInstantPolicy,
	}

	if w.config.FilterSubject != "" {
		consumerConfig.FilterSubject = w.config.FilterSubject
	}

	consumer, err := w.js.CreateOrUpdateConsumer(ctx, w.config.StreamName, consumerConfig)
	if err != nil {
		return fmt.Errorf("failed to create NATS consumer: %w", err)
	}
	w.consumer = consumer
	w.healthy.Store(true)

	// Expose this worker on the process-wide /healthz (liveness) and /readyz
	// (readiness) endpoints. Registering here — after the consumer is created —
	// means a worker only appears on the endpoints once it is genuinely consuming.
	registerHealth(ctx, w)

	// A batch worker runs one fetch loop, so each fetch holds as much as can be batched;
	// Concurrency caps how many of a fetch's processor calls run at once.
	loops := w.config.Concurrency
	if w.batchProcessor != nil {
		loops = 1
	}
	for range loops {
		w.wg.Add(1)
		go w.processMessages(ctx)
	}

	<-ctx.Done()

	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-time.After(5*time.Second + w.shutdownGrace):
		return errors.New("timeout waiting for workers to finish")
	}
}

func (w *natsWorker) processMessages(ctx context.Context) {
	defer w.wg.Done()

	const restartBackoff = 5 * time.Second

	for {
		if w.batchProcessor != nil {
			w.runBatchLoop(ctx)
		} else {
			w.runMessageLoop(ctx)
		}

		// Check if we should restart or exit permanently.
		select {
		case <-ctx.Done():
			return
		default:
		}

		slog.WarnContext(ctx, "restarting message processor after failure",
			slog.String("stream", w.config.StreamName),
			slog.String("consumer", w.config.ConsumerName))

		select {
		case <-ctx.Done():
			return
		case <-time.After(restartBackoff):
		}
	}
}

func (w *natsWorker) runMessageLoop(ctx context.Context) {
	var opts []jetstream.PullMessagesOpt
	if w.config.CheckStore != nil {
		// Messages buffered behind one that waits would run out of deliveries.
		opts = append(opts, jetstream.PullMaxMessages(1))
	}
	msgs, err := w.consumer.Messages(opts...)
	if err != nil {
		slog.ErrorContext(ctx, "failed to start message iterator",
			slog.String("stream", w.config.StreamName),
			slog.String("consumer", w.config.ConsumerName),
			slogx.Error(err)) // puglint:exempt — the message loop runs outside any span
		w.healthy.Store(false)
		return
	}
	defer msgs.Stop()

	// Unblock msgs.Next() when the context is cancelled. The goroutine is
	// scoped to runMessageLoop via loopCancel so it does not leak on restart.
	loopCtx, loopCancel := context.WithCancel(ctx)
	defer loopCancel()

	go func() {
		<-loopCtx.Done()
		msgs.Stop()
	}()

	w.healthy.Store(true)

	consecutiveErrors := 0
	for {
		msg, err := msgs.Next()
		if err != nil {
			if errors.Is(err, jetstream.ErrMsgIteratorClosed) {
				return
			}
			consecutiveErrors++
			slog.WarnContext(ctx, "failed to get next message",
				slog.String("stream", w.config.StreamName),
				slog.String("consumer", w.config.ConsumerName),
				slog.Int("consecutive_errors", consecutiveErrors),
				slogx.Error(err))
			if consecutiveErrors >= maxConsecutiveErrors {
				slog.ErrorContext(ctx, "too many consecutive message errors, restarting worker goroutine",
					slog.String("stream", w.config.StreamName),
					slog.String("consumer", w.config.ConsumerName),
					slogx.Error(err)) // puglint:exempt — the message loop runs outside any span
				w.healthy.Store(false)
				return
			}
			time.Sleep(errorBackoff)
			continue
		}
		consecutiveErrors = 0

		w.handleMessage(ctx, msg)
	}
}

// delivery is a message being handled, with its consumer span.
type delivery struct {
	span         trace.Span
	msg          jetstream.Msg
	meta         *jetstream.MsgMetadata
	metaOK       bool
	numDelivered uint64
	err          error // of the last try
}

// handleMessage processes a single message with OTel span tracking. Extracted
// from the message loop so that defer correctly scopes span.End() to each
// message, preventing resource leaks on panics.
func (w *natsWorker) handleMessage(ctx context.Context, msg jetstream.Msg) {
	defer w.hold(ctx, msg)()

	ctx, d := w.begin(ctx, msg)
	defer d.span.End()
	d.err = w.process(ctx, msg)
	if w.waitForStore(ctx, d.err) {
		d.err = w.process(ctx, msg)
	}
	w.settle(ctx, d)
}

func (w *natsWorker) process(ctx context.Context, msg jetstream.Msg) error {
	ctx, cancel := context.WithTimeout(ctx, w.config.ProcessingTimeout)
	defer cancel()
	return w.processor(ctx, msg)
}

// hold keeps NATS from delivering msgs again until release is called, since tries and a wait
// between them can outlast AckWait.
func (w *natsWorker) hold(ctx context.Context, msgs ...jetstream.Msg) (release context.CancelFunc) {
	ctx, release = context.WithCancel(ctx)
	if w.config.CheckStore == nil {
		return release
	}
	go func() {
		tick := time.NewTicker(w.config.AckWait / 3)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				for _, msg := range msgs {
					_ = msg.InProgress() // fails once msg is settled
				}
			}
		}
	}()
	return release
}

// waitForStore reports whether to make a try that failed with err again: the store was down,
// and is back. Ask once per delivery, or a message that takes the store down each time it is
// tried never runs out of tries.
func (w *natsWorker) waitForStore(ctx context.Context, err error) bool {
	if w.config.CheckStore == nil || err == nil || IsPermanentError(err) {
		return false
	}
	for waited := false; ; waited = true {
		down := w.checkStore(ctx, err)
		if ctx.Err() != nil {
			return false
		}
		if down == nil {
			if waited && w.storeDownLog.Swap(0) != 0 {
				slog.InfoContext(ctx, "store is back",
					slog.String("stream", w.config.StreamName),
					slog.String("consumer", w.config.ConsumerName))
			}
			return waited
		}
		last := w.storeDownLog.Load()
		if time.Since(time.Unix(last, 0)) >= storeDownLogEvery && w.storeDownLog.CompareAndSwap(last, time.Now().Unix()) {
			slog.ErrorContext(ctx, "store is down, holding messages until it is back",
				slog.String("stream", w.config.StreamName),
				slog.String("consumer", w.config.ConsumerName),
				slogx.Error(down))
			telemetry.RecordError(ctx, down)
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(w.storePoll):
		}
	}
}

// checkStore gives up at its timeout even when the driver doesn't: clickhouse-go dials without
// looking at its context, so a ping of a host that is off takes 30s.
func (w *natsWorker) checkStore(ctx context.Context, err error) error {
	ctx, cancel := context.WithTimeout(ctx, storeCheckTimeout)
	defer cancel()
	answer := make(chan error, 1)
	go func() { answer <- w.config.CheckStore(ctx, err) }()
	select {
	case down := <-answer:
		return down
	case <-ctx.Done():
		return fmt.Errorf("no answer in %s: %w", storeCheckTimeout, ctx.Err())
	}
}

// begin starts a message's consumer span under the trace its publisher sent.
func (w *natsWorker) begin(ctx context.Context, msg jetstream.Msg) (context.Context, *delivery) {
	ctx = extractTraceContext(ctx, msg)

	// Read metadata once: this single snapshot feeds the consumer-span attributes,
	// the last-delivery routing decision, the backoff delay, and the DLQ diagnostic
	// headers (passed into publishToDLQ), so every decision stays consistent and we
	// never re-read. On failure we record once here and fall back to treating the
	// delivery as last (see isLastDelivery).
	meta, metaErr := msg.Metadata()
	d := &delivery{msg: msg, meta: meta, metaOK: metaErr == nil}
	if !d.metaOK {
		slog.WarnContext(ctx, "failed to read message metadata",
			slog.String("stream", w.config.StreamName),
			slog.String("consumer", w.config.ConsumerName),
			slogx.Error(metaErr))
		telemetry.RecordError(ctx, metaErr)
	}
	var streamSeq, consumerSeq uint64
	if meta != nil {
		d.numDelivered = meta.NumDelivered
		streamSeq = meta.Sequence.Stream
		consumerSeq = meta.Sequence.Consumer
	}
	ctx, d.span = startConsumerSpan(ctx, msg.Subject(), w.config.StreamName, w.config.ConsumerName, d.numDelivered, streamSeq, consumerSeq)
	return ctx, d
}

// settle acks, naks or dead-letters a message by its last try's error; ctx carries the
// message's span.
func (w *natsWorker) settle(ctx context.Context, d *delivery) {
	msg, err := d.msg, d.err

	// processor logs+records its own errors per the log-at-source convention.
	// The wrapper logs the disposition (term/nak/ack/DLQ) it decided on plus
	// any wrapper-detected secondary failures. The disposition log includes
	// slogx.Error(err) as annotation — it is a different log line than the
	// processor's source log (different message, different fact), so attaching
	// the cause is not "re-logging the same error" per the convention.
	switch {
	case IsPermanentError(err):
		slog.ErrorContext(ctx, "terminating poison message",
			slog.String("stream", w.config.StreamName),
			slog.String("consumer", w.config.ConsumerName),
			streamSequence(d.meta),
			slogx.Error(err)) // puglint:exempt — disposition log; the processor recorded the cause
		dlqCtx, dlqCancel := dlqContext(ctx)
		published := w.publishToDLQ(dlqCtx, msg, d.meta, err)
		dlqCancel()
		recordDLQOutcome(ctx, w.config.StreamName, w.config.ConsumerName, dispositionPermanent, published)
		if !published {
			slog.ErrorContext(ctx, "DLQ publish failed for permanent error, terminating to avoid wasting retries",
				slog.String("stream", w.config.StreamName),
				slog.String("consumer", w.config.ConsumerName),
				slog.String("subject", msg.Subject()),
				streamSequence(d.meta))
		}
		if termErr := msg.Term(); termErr != nil {
			slog.ErrorContext(ctx, "failed to terminate message",
				slog.String("stream", w.config.StreamName),
				slogx.Error(termErr))
			telemetry.RecordError(ctx, termErr)
		}
	case err != nil:
		slog.ErrorContext(ctx, "message processing failed",
			slog.String("stream", w.config.StreamName),
			slog.String("consumer", w.config.ConsumerName),
			streamSequence(d.meta),
			slogx.Error(err)) // puglint:exempt — disposition log; the processor recorded the cause

		if w.isLastDelivery(d.numDelivered, d.metaOK) {
			// Distinguish "burned all retries" from "couldn't read metadata, so
			// routed to DLQ to avoid an endless redelivery loop": both dead-letter
			// here, but they are different operational facts on the dropped-message
			// alert, so they carry different disposition labels.
			disposition := dispositionExhausted
			if !d.metaOK {
				disposition = dispositionMetadataUnavailable
			}
			dlqCtx, dlqCancel := dlqContext(ctx)
			published := w.publishToDLQ(dlqCtx, msg, d.meta, err)
			dlqCancel()
			recordDLQOutcome(ctx, w.config.StreamName, w.config.ConsumerName, disposition, published)
			if !published {
				slog.ErrorContext(ctx, "DLQ publish failed on last delivery, terminating to avoid silent message loss",
					slog.String("stream", w.config.StreamName),
					slog.String("consumer", w.config.ConsumerName),
					slog.String("subject", msg.Subject()),
					streamSequence(d.meta))
			}
			if termErr := msg.Term(); termErr != nil {
				slog.ErrorContext(ctx, "failed to terminate message",
					slog.String("stream", w.config.StreamName),
					slogx.Error(termErr))
				telemetry.RecordError(ctx, termErr)
			}
		} else {
			delay := w.nakBackoff(d.numDelivered)
			if nakErr := msg.NakWithDelay(delay); nakErr != nil {
				slog.ErrorContext(ctx, "failed to nak message",
					slog.String("stream", w.config.StreamName),
					slog.Duration("redelivery_delay", delay),
					slogx.Error(nakErr))
				telemetry.RecordError(ctx, nakErr)
			}
		}
	default:
		if ackErr := msg.Ack(); ackErr != nil {
			slog.ErrorContext(ctx, "failed to ack message",
				slog.String("stream", w.config.StreamName),
				slogx.Error(ackErr))
			telemetry.RecordError(ctx, ackErr)
		}
	}
}

// batchShutdownGrace lets a fetch's processing run on after shutdown, as an insert
// canceled at once can land anyway and be redelivered. Start waits it out on top of its
// 5s, so a dead-letter after it still gets the 5s its publish may take: a message on its
// last delivery left unsettled is never delivered again.
const batchShutdownGrace = 3 * time.Second

func (w *natsWorker) runBatchLoop(ctx context.Context) {
	w.healthy.Store(true)

	batchCtx, cancelBatches := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelBatches()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(w.shutdownGrace, cancelBatches) })
	defer stop()

	consecutiveErrors := 0
	// Fetch sends its pull before it watches the context, so a canceled one still pulls.
	for ctx.Err() == nil {
		msgs, err := w.fetch(ctx)
		if len(msgs) > 0 {
			w.handleBatch(batchCtx, msgs)
		}
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			consecutiveErrors = 0
			continue
		}
		consecutiveErrors++
		slog.WarnContext(ctx, "failed to fetch messages",
			slog.String("stream", w.config.StreamName),
			slog.String("consumer", w.config.ConsumerName),
			slog.Int("consecutive_errors", consecutiveErrors),
			slogx.Error(err))
		if consecutiveErrors >= maxConsecutiveErrors {
			slog.ErrorContext(ctx, "too many consecutive fetch errors, restarting worker goroutine",
				slog.String("stream", w.config.StreamName),
				slog.String("consumer", w.config.ConsumerName),
				slogx.Error(err)) // puglint:exempt (the fetch loop runs outside any span)
			w.healthy.Store(false)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(errorBackoff):
		}
	}
}

// fetch returns the messages that arrived even when it also returns an error.
func (w *natsWorker) fetch(ctx context.Context) ([]jetstream.Msg, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, w.config.BatchWait)
	defer cancel()
	// The server never delivers a message bigger than the fetch's byte limit, so the
	// consumer would stall on one. Raised per fetch, as a reconnect can raise max_payload,
	// and never lowered, as messages stored under a higher one stay in the stream.
	w.config.BatchBytes = max(w.config.BatchBytes, int(w.maxPayload())+fetchFraming)
	batch, err := w.consumer.Fetch(w.config.BatchSize,
		jetstream.FetchContext(fetchCtx), jetstream.FetchMaxBytes(w.config.BatchBytes))
	if err != nil {
		return nil, err
	}
	var msgs []jetstream.Msg
	for msg := range batch.Messages() {
		msgs = append(msgs, msg)
	}
	// The server ends the pull just before fetchCtx expires; losing that race is no fault.
	if err := batch.Error(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return msgs, err
	}
	return msgs, nil
}

// handleBatch processes a fetch's messages in one processor call, except each message on
// its last delivery, which gets a call of its own. A message whose data fails the whole
// call then costs the others only retries, never a dead-letter.
func (w *natsWorker) handleBatch(ctx context.Context, msgs []jetstream.Msg) {
	defer w.hold(ctx, msgs...)()

	var together []*delivery
	var groups [][]*delivery
	for _, msg := range msgs {
		_, d := w.begin(ctx, msg)
		if w.isLastDelivery(d.numDelivered, d.metaOK) {
			groups = append(groups, []*delivery{d})
		} else {
			together = append(together, d)
		}
	}
	if len(together) > 0 {
		groups = append([][]*delivery{together}, groups...)
	}

	var g errgroup.Group
	g.SetLimit(w.config.Concurrency)
	for _, group := range groups {
		g.Go(func() error {
			w.processGroup(ctx, group)
			return nil
		})
	}
	_ = g.Wait()
}

// processGroup runs the batch processor over group and settles each message. Only those
// whose try failed wait for a store that is down.
func (w *natsWorker) processGroup(ctx context.Context, group []*delivery) {
	w.tryGroup(ctx, group)
	if w.config.CheckStore != nil {
		var done, failed []*delivery
		for _, d := range group {
			if d.err == nil || IsPermanentError(d.err) {
				done = append(done, d)
			} else {
				failed = append(failed, d)
			}
		}
		w.settleGroup(ctx, done)
		if len(failed) > 0 && w.waitForStore(trace.ContextWithSpan(ctx, failed[0].span), failed[0].err) {
			w.tryGroup(ctx, failed)
		}
		group = failed
	}
	w.settleGroup(ctx, group)
}

// tryGroup runs the batch processor over group once and notes each message's error. A group
// of one runs under its message's span, as handleMessage does; a larger one under a span of
// its own, linked both ways with each message's.
func (w *natsWorker) tryGroup(ctx context.Context, group []*delivery) {
	procCtx := trace.ContextWithSpan(ctx, group[0].span)
	if len(group) > 1 {
		links := make([]trace.Link, len(group))
		for i, d := range group {
			links[i] = trace.Link{SpanContext: d.span.SpanContext()}
		}
		var span trace.Span
		procCtx, span = startBatchSpan(ctx, w.config.StreamName, w.config.ConsumerName, links)
		defer span.End()
		// A span keeps 128 links by default, fewer than a fetch can hold.
		for _, d := range group {
			d.span.AddLink(trace.Link{SpanContext: span.SpanContext()})
		}
	}
	procCtx, cancel := context.WithTimeout(procCtx, w.config.ProcessingTimeout)
	defer cancel()

	msgs := make([]jetstream.Msg, len(group))
	for i, d := range group {
		msgs[i] = d.msg
	}
	errs := w.batchProcessor(procCtx, msgs)
	if len(errs) != len(group) {
		err := fmt.Errorf("nats: batch processor returned %d results for %d messages", len(errs), len(group))
		slog.ErrorContext(procCtx, "batch processor broke its contract",
			slog.String("stream", w.config.StreamName),
			slog.String("consumer", w.config.ConsumerName),
			slogx.Error(err))
		telemetry.RecordError(procCtx, err)
		errs = slices.Repeat([]error{err}, len(group))
	}
	for i, d := range group {
		d.err = errs[i]
	}
}

func (w *natsWorker) settleGroup(ctx context.Context, group []*delivery) {
	// Dead-letters go last: each publish can take seconds, which would eat into the ack
	// wait of a stored message settled after it.
	for _, permanent := range []bool{false, true} {
		for _, d := range group {
			if IsPermanentError(d.err) != permanent {
				continue
			}
			// The processor may have recorded the error on a batch span; mark the message's too.
			if d.err != nil {
				d.span.SetStatus(codes.Error, d.err.Error())
			}
			w.settle(trace.ContextWithSpan(ctx, d.span), d)
			d.span.End()
		}
	}
}

// nakBackoff returns the redelivery delay for a message whose processing failed
// on its numDelivered-th attempt, following the configured BackOff schedule. The
// last interval is reused for any attempts beyond the schedule's length. Returns
// 0 (immediate redelivery) when no schedule is configured. A zero numDelivered
// (metadata unavailable) is clamped to the first interval.
func (w *natsWorker) nakBackoff(numDelivered uint64) time.Duration {
	if len(w.config.BackOff) == 0 {
		return 0
	}
	idx := max(int(numDelivered)-1, 0)
	idx = min(idx, len(w.config.BackOff)-1)
	return w.config.BackOff[idx]
}

// isLastDelivery reports whether this is the final delivery attempt before the
// message must be dead-lettered. numDelivered and metaOK come from the single
// Metadata() read in begin, so the routing decision shares one snapshot
// with the backoff decision. When metadata was unavailable (metaOK false) we
// treat the delivery as last to preserve DLQ routing rather than risk an endless
// redelivery loop.
func (w *natsWorker) isLastDelivery(numDelivered uint64, metaOK bool) bool {
	if !metaOK {
		return true
	}
	return int(numDelivered) >= w.config.MaxDeliver
}

// dlqPublishTimeout bounds the DLQ publish on the deadline-free context below.
const dlqPublishTimeout = 5 * time.Second

// DLQ disposition labels for the nats.dlq_messages_total metric.
const (
	dispositionPermanent           = "permanent"            // poison message, never retried
	dispositionExhausted           = "max_deliver"          // retries exhausted
	dispositionMetadataUnavailable = "metadata_unavailable" // metadata unreadable, routed to DLQ to avoid an endless redelivery loop
)

// DLQ outcome labels for the nats.dlq_messages_total metric.
const (
	outcomePublished = "published" // dead-letter landed safely
	outcomeDropped   = "dropped"   // DLQ publish failed; the message is Term'd and only in its own stream
)

// dlqMessageCounter counts every attempt to route a message to a DLQ.
// outcome="published" is a dead-letter that safely landed; outcome="dropped" is
// one whose DLQ publish itself failed (it is Term'd afterward). Operators should
// alert on any outcome="dropped": the message is only in its own stream then, and
// lost once that drops it.
var dlqMessageCounter metric.Int64Counter

func init() {
	meter := otel.Meter("github.com/pug-sh/pug/internal/deps/nats")
	// Defensive: instrument creation on the global meter does not error in
	// practice, but should it ever, panic rather than run on with a nil counter —
	// this counter is the only machine signal for dropped dead-letters.
	c, err := meter.Int64Counter(
		"nats.dlq_messages_total",
		metric.WithDescription("Messages routed to a DLQ; outcome=dropped means the DLQ publish failed, so the message is only in its own stream, for as long as that keeps it."),
	)
	if err != nil {
		panic("nats: failed to register nats.dlq_messages_total counter: " + err.Error())
	}
	dlqMessageCounter = c
}

// outcomeLabel maps a DLQ publish result to its nats.dlq_messages_total outcome
// label. A published dead-letter landed safely; a failed publish means the DLQ has
// no copy of the message (which is Term'd afterward), the value operators alert on.
// Inverting this mapping would make that alert fire on every success.
func outcomeLabel(published bool) string {
	if published {
		return outcomePublished
	}
	return outcomeDropped
}

// recordDLQOutcome emits the nats.dlq_messages_total metric for one dead-letter
// attempt, tagged by stream, consumer, disposition, and whether it landed.
func recordDLQOutcome(ctx context.Context, stream, consumer, disposition string, published bool) {
	dlqMessageCounter.Add(ctx, 1, metric.WithAttributes(
		attribute.String("stream", stream),
		attribute.String("consumer", consumer),
		attribute.String("disposition", disposition),
		attribute.String("outcome", outcomeLabel(published)),
	))
}

// dlqContext returns a context for the DLQ publish that a shutdown doesn't cancel:
// on a dead one the publish would fail and force a Term() that silently drops the
// very message we most want to capture. WithoutCancel keeps the trace context (so
// the DLQ producer span links to the consumer span); a fresh short timeout bounds
// the publish.
func dlqContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), dlqPublishTimeout)
}

func (w *natsWorker) publishToDLQ(ctx context.Context, msg jetstream.Msg, meta *jetstream.MsgMetadata, processingErr error) bool {
	if w.config.DLQSubject == "" {
		slog.ErrorContext(ctx, "no DLQ subject configured, message will be redelivered",
			slog.String("stream", w.config.StreamName),
			slog.String("consumer", w.config.ConsumerName))
		return false
	}

	dlqMsg := &nats.Msg{
		Subject: w.config.DLQSubject,
		Data:    msg.Data(),
		Header:  nats.Header{},
	}
	// Copy original message headers for tracing and debugging.
	maps.Copy(dlqMsg.Header, msg.Headers())
	dlqMsg.Header.Set("original_subject", msg.Subject())
	dlqMsg.Header.Set("original_stream", w.config.StreamName)
	dlqMsg.Header.Set("original_consumer", w.config.ConsumerName)
	if processingErr != nil {
		dlqMsg.Header.Set("error_reason", processingErr.Error())
		if pe, ok := errors.AsType[*PermanentError](processingErr); ok {
			for k, v := range pe.Metadata() {
				dlqMsg.Header.Set(k, v)
			}
		}
	}
	dlqMsg.Header.Set("dlq_timestamp", time.Now().UTC().Format(time.RFC3339))
	// Stamp delivery diagnostics from the snapshot begin already captured.
	// A nil meta means that single read failed (and was logged + recorded there),
	// so skip these headers rather than re-read and double-log — the message still
	// gets DLQ'd either way.
	if meta != nil {
		dlqMsg.Header.Set("delivery_count", strconv.FormatUint(meta.NumDelivered, 10))
		dlqMsg.Header.Set("stream_sequence", strconv.FormatUint(meta.Sequence.Stream, 10))
	}

	if _, err := w.js.PublishMsg(ctx, dlqMsg); err != nil {
		slog.ErrorContext(ctx, "failed to publish message to DLQ",
			slog.String("stream", w.config.StreamName),
			slog.String("dlq_subject", w.config.DLQSubject),
			streamSequence(meta),
			slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return false
	}

	slog.WarnContext(ctx, "message sent to DLQ",
		slog.String("stream", w.config.StreamName),
		slog.String("subject", msg.Subject()),
		slog.String("dlq_subject", w.config.DLQSubject),
		streamSequence(meta))
	return true
}

// streamSequence is the message's number in its own stream, which finds it there. It is 0
// when the metadata could not be read.
func streamSequence(meta *jetstream.MsgMetadata) slog.Attr {
	var seq uint64
	if meta != nil {
		seq = meta.Sequence.Stream
	}
	return slog.Uint64("stream_sequence", seq)
}

func (w *natsWorker) HealthCheck() (bool, error) {
	if !w.healthy.Load() {
		return false, fmt.Errorf("worker %s/%s is unhealthy", w.config.StreamName, w.config.ConsumerName)
	}
	return true, nil
}

// Ready reports readiness: the worker has started AND its NATS connection is live.
// `started` is set at the top of Start(), before the consumer exists — but a
// worker is only added to the registry (and so only reachable via /readyz) after
// CreateOrUpdateConsumer succeeds, so any Ready() served by the endpoint is for a
// worker that is genuinely consuming. A nil connected check fails closed.
func (w *natsWorker) Ready() (bool, error) {
	if !w.started.Load() {
		return false, fmt.Errorf("worker %s/%s not started", w.config.StreamName, w.config.ConsumerName)
	}
	if w.connected == nil || !w.connected() {
		return false, fmt.Errorf("worker %s/%s: NATS connection is down", w.config.StreamName, w.config.ConsumerName)
	}
	return true, nil
}
