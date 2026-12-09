package recordings

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/sethvargo/go-envconfig"

	"github.com/pug-sh/pug/internal/deps/clickhouse"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
)

func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	var chCfg clickhouse.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return err
	}

	chDB, err := clickhouse.NewFromConfig(ctx, &chCfg)
	if err != nil {
		return err
	}
	defer func() {
		if err := chDB.Close(ctx); err != nil {
			slog.WarnContext(ctx, "failed to close ClickHouse connection", slogx.Error(err))
		}
	}()

	natsClient, err := natsworker.New(ctx)
	if err != nil {
		return err
	}
	defer natsClient.Close()

	// Erasure requests, read from the writer's database so a request just made or
	// completed is never missed to replica lag.
	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return err
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return err
	}
	defer pgW.Close()

	// The server's storage settings, to delete a session an erasure covers.
	var storeCfg s3store.Config
	if err := envconfig.Process(ctx, &storeCfg); err != nil {
		return err
	}
	store, err := s3store.New(ctx, storeCfg)
	if err != nil {
		return err
	}

	slog.InfoContext(ctx, "Starting recordings index worker...")
	return StartWorker(ctx, chDB.Conn, natsClient, pgW, store)
}

// StartWorker runs the index consumer. store is session replay's file storage, nil
// when none is configured.
func StartWorker(ctx context.Context, ch driver.Conn, natsClient *natsworker.NATSClient, pgW *pgxpool.Pool, store *s3store.Store) error {
	consumerConfig, err := natsClient.GetConsumerConfigByName("recordings-index-writer-durable")
	if err != nil {
		return fmt.Errorf("failed to get recordings consumer config: %w", err)
	}

	processor := newProcessor(ctx, ch, dbread.New(pgW), store)

	messageProcessor := func(ctx context.Context, msg jetstream.Msg) error {
		return processor.ProcessMessage(ctx, msg.Data())
	}

	config := natsworker.WorkerConfig{
		StreamName:        consumerConfig.StreamName,
		ConsumerName:      consumerConfig.DurableName,
		DurableName:       consumerConfig.DurableName,
		FilterSubject:     consumerConfig.FilterSubject,
		Concurrency:       10,
		ProcessingTimeout: 25 * time.Second,
		MaxDeliver:        consumerConfig.MaxDeliver,
		AckWait:           30 * time.Second,
		DLQSubject:        natsworker.DLQRecordingsIndexSubject,
	}

	worker, err := natsworker.NewWorker(config, messageProcessor, natsClient)
	if err != nil {
		return err
	}

	return worker.Start(ctx)
}

// newProcessor hands the processor the store, or no store at all: a nil
// *s3store.Store would make a non-nil Store that fails on use.
func newProcessor(ctx context.Context, ch driver.Conn, erasures *dbread.Queries, store *s3store.Store) *Processor {
	if store == nil {
		slog.WarnContext(ctx, "recording file storage is not configured: a session an erasure covers keeps its objects until retention")
		return NewProcessor(ch, nil, erasures)
	}
	return NewProcessor(ch, store, erasures)
}
