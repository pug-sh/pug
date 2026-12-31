package events

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/nats-io/nats.go/jetstream"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/clickhouse"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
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

	slog.InfoContext(ctx, "Starting events worker...")
	return StartWorker(ctx, chDB.Conn, natsClient)
}

func StartWorker(ctx context.Context, ch driver.Conn, natsClient *natsworker.NATSClient) error {
	consumerConfig, err := natsClient.GetConsumerConfigByName("events-writer-durable")
	if err != nil {
		return fmt.Errorf("failed to get events consumer config: %w", err)
	}

	processor := NewProcessor(ch)

	batchProcessor := func(ctx context.Context, msgs []jetstream.Msg) []error {
		data := make([][]byte, len(msgs))
		for i, msg := range msgs {
			data[i] = msg.Data()
		}
		return processor.ProcessBatch(ctx, data)
	}

	config := natsworker.WorkerConfig{
		StreamName:        consumerConfig.StreamName,
		ConsumerName:      consumerConfig.DurableName,
		DurableName:       consumerConfig.DurableName,
		Concurrency:       10,
		ProcessingTimeout: 20 * time.Second,
		MaxDeliver:        consumerConfig.MaxDeliver,
		AckWait:           30 * time.Second,
		// Every insert writes a part to events and to each table its views feed, so a
		// replica inserts at most once per BatchWait while events trickle in.
		BatchSize:  250,
		BatchBytes: 4 << 20,
		BatchWait:  3 * time.Second,
		DLQSubject: natsworker.DLQEventsSubject,
		CheckStore: func(ctx context.Context, err error) error {
			return chq.CheckWritable(ctx, ch, err)
		},
	}

	worker, err := natsworker.NewBatchWorker(config, batchProcessor, natsClient)
	if err != nil {
		return err
	}

	return worker.Start(ctx)
}
