package campaigns

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/pug-sh/pug/internal/core/campaigns"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
)

// A retry that meets a claim is spent on nothing, and the last one would lose the
// campaign. So whatever a delivery came to, its claim is over before the next retry.
const (
	margin            = 5 * time.Second
	processingTimeout = campaigns.ClaimLength - margin
	retryDelay        = campaigns.ClaimLength + margin
	// When the broker brings back the message of a worker that died, which may have
	// claimed the campaign at the very end of its time.
	ackWait = processingTimeout + retryDelay
)

func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	var cfg postgres.Config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return err
	}

	pgRO, err := postgres.NewReaderPool(ctx, &cfg)
	if err != nil {
		return err
	}
	defer pgRO.Close()

	pgW, err := postgres.NewWriterPool(ctx, &cfg)
	if err != nil {
		return err
	}
	defer pgW.Close()

	natsClient, err := natsworker.New(ctx)
	if err != nil {
		return err
	}
	defer natsClient.Close()

	slog.InfoContext(ctx, "Starting campaign worker...")
	return StartWorker(ctx, pgRO, pgW, natsClient)
}

func StartWorker(ctx context.Context, pgRO *pgxpool.Pool, pgW *pgxpool.Pool, natsClient *natsworker.NATSClient) error {
	// Get consumer configuration from YAML file
	consumerConfig, err := natsClient.GetConsumerConfigByName("campaign-processor-durable")
	if err != nil {
		return fmt.Errorf("failed to get campaign consumer config: %w", err)
	}

	worker, err := natsworker.NewWorker(workerConfig(consumerConfig), handler(NewWorker(pgRO, pgW)), natsClient)
	if err != nil {
		return err
	}

	return worker.Start(ctx)
}

func workerConfig(consumer *natsworker.ConsumerConfig) natsworker.WorkerConfig {
	return natsworker.WorkerConfig{
		StreamName:        consumer.StreamName,
		ConsumerName:      consumer.DurableName,
		DurableName:       consumer.DurableName,
		Concurrency:       100,
		ProcessingTimeout: processingTimeout,
		MaxDeliver:        consumer.MaxDeliver,
		AckWait:           ackWait,
		BackOff:           []time.Duration{retryDelay},
		DLQSubject:        natsworker.DLQCampaignsSubject,
	}
}

func handler(worker *Worker) natsworker.MessageProcessor {
	return func(ctx context.Context, msg jetstream.Msg) error {
		// The broker has counted since it sent the message, which may have stood in this
		// worker's queue for longer than a claim lasts. This starts its wait again. If that
		// fails, the message may come back during the delivery, whose claim turns it away.
		if err := msg.InProgress(); err != nil {
			slog.ErrorContext(ctx, "failed to start the broker's wait again", slogx.Error(err))
			telemetry.RecordError(ctx, err)
		}
		return worker.ProcessMessage(ctx, msg.Data())
	}
}
