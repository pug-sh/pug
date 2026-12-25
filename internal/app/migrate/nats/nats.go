package nats

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/nats-io/nats.go/jetstream"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
)

// TODO: For self-hosting, consider creating streams and consumers at app startup instead of
// in a separate migrate step.

type initializer struct {
	client *natsdeps.NATSClient
}

func Run(ctx context.Context) error {
	client, err := natsdeps.New(ctx)
	if err != nil {
		return err
	}
	defer client.Close()

	init := &initializer{client: client}
	if err := init.run(ctx); err != nil {
		return err
	}

	slog.InfoContext(ctx, "NATS initialization completed successfully")
	return nil
}

func (n *initializer) run(ctx context.Context) error {
	slog.InfoContext(ctx, "Starting NATS initialization",
		slog.String("nats_url", n.client.GetConfig().NATSUrl),
		slog.String("cluster", n.client.ClusterName()),
		slog.Int("stream_replicas", n.client.GetConfig().StreamReplicas))

	streamConfig, removedStreams, err := n.client.ReadStreamConfig()
	if err != nil {
		return fmt.Errorf("failed to read stream configuration: %w", err)
	}

	consumerConfig, err := n.client.ReadConsumerConfig()
	if err != nil {
		return fmt.Errorf("failed to read consumer configuration: %w", err)
	}

	if err := checkReplicaSupport(n.client.GetConfig().StreamReplicas, n.client.ClusterName()); err != nil {
		return err
	}

	// First: JetStream refuses a stream whose subjects an existing one still holds.
	if err := n.deleteRemovedStreams(ctx, removedStreams); err != nil {
		return fmt.Errorf("failed to delete removed streams: %w", err)
	}

	if err := n.createStreams(ctx, streamConfig); err != nil {
		return fmt.Errorf("failed to create streams: %w", err)
	}

	if err := n.createConsumers(ctx, consumerConfig); err != nil {
		return fmt.Errorf("failed to create consumers: %w", err)
	}

	return nil
}

// checkReplicaSupport runs before any stream is touched. A standalone server
// rejects a replicated stream *create* but silently accepts an update of an
// existing single-replica stream, then fails to recreate it on its next restart —
// so a misconfigured single-node install would deploy green and lose every stream
// hours later.
func checkReplicaSupport(replicas int, clusterName string) error {
	// A blank NATS_STREAM_REPLICAS parses to 0, which the server coerces to 1.
	if replicas < 1 {
		return fmt.Errorf("NATS_STREAM_REPLICAS=%d: a replica count below 1 is not a scale-down, it reaches the server as an unset field and every stream falls back to 1", replicas)
	}
	if replicas > 1 && clusterName == "" {
		return fmt.Errorf("NATS_STREAM_REPLICAS=%d, but the server reports no cluster name: replicas above 1 need a clustered JetStream, and a standalone server must stay at 1", replicas)
	}
	return nil
}

func (n *initializer) deleteRemovedStreams(ctx context.Context, names []string) error {
	js := n.client.GetJetStream()

	for _, name := range names {
		stream, err := js.Stream(ctx, name)
		if errors.Is(err, jetstream.ErrStreamNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to look up stream %s: %w", name, err)
		}

		if msgs := stream.CachedInfo().State.Msgs; msgs > 0 {
			slog.WarnContext(ctx, "Removed stream still holds messages, keeping it until a run finds it empty",
				slog.String("name", name),
				slog.Uint64("messages", msgs))
			continue
		}

		if err := js.DeleteStream(ctx, name); err != nil {
			return fmt.Errorf("failed to delete stream %s: %w", name, err)
		}
		slog.InfoContext(ctx, "Deleted removed stream", slog.String("name", name))
	}

	return nil
}

func (n *initializer) createStreams(ctx context.Context, streams []natsdeps.StreamConfig) error {
	replicas := n.client.GetConfig().StreamReplicas

	for _, streamConfig := range streams {
		if size := n.client.GetConfig().RecordingsMaxBytes; size > 0 && streamConfig.Name == natsdeps.RecordingsStream {
			streamConfig.MaxBytes = size
		}
		slog.InfoContext(ctx, "Creating stream",
			slog.String("name", streamConfig.Name),
			slog.Any("subjects", streamConfig.Subjects),
			slog.Int("replicas", replicas))

		// Convert retention policy string to jetstream.RetentionPolicy
		var retention jetstream.RetentionPolicy
		switch strings.ToLower(streamConfig.RetentionPolicy) {
		case "limits":
			retention = jetstream.LimitsPolicy
		case "interest":
			retention = jetstream.InterestPolicy
		case "workqueue":
			retention = jetstream.WorkQueuePolicy
		default:
			retention = jetstream.LimitsPolicy // default
		}

		// Convert storage type string to jetstream.StorageType
		var storage jetstream.StorageType
		switch strings.ToLower(streamConfig.Storage) {
		case "file":
			storage = jetstream.FileStorage
		case "memory":
			storage = jetstream.MemoryStorage
		default:
			storage = jetstream.FileStorage // default
		}

		// Convert discard policy string to jetstream.DiscardPolicy. An
		// unrecognized value falls back to DiscardOld but is warned about: a
		// typo'd discard on a DLQ stream would silently revert it to dropping
		// the oldest evidence, defeating the "fail loud when full" intent.
		var discard jetstream.DiscardPolicy
		switch strings.ToLower(streamConfig.Discard) {
		case "new":
			discard = jetstream.DiscardNew
		case "", "old":
			discard = jetstream.DiscardOld
		default:
			slog.WarnContext(ctx, "unrecognized discard policy, defaulting to old",
				slog.String("stream", streamConfig.Name),
				slog.String("discard", streamConfig.Discard))
			discard = jetstream.DiscardOld
		}

		cfg := jetstream.StreamConfig{
			Name:         streamConfig.Name,
			Description:  streamConfig.Description,
			Subjects:     streamConfig.Subjects,
			Retention:    retention,
			MaxConsumers: streamConfig.MaxConsumers,
			MaxMsgs:      streamConfig.MaxMsgs,
			MaxBytes:     streamConfig.MaxBytes,
			MaxAge:       streamConfig.MaxAge,
			Storage:      storage,
			Discard:      discard,
			Replicas:     replicas,
		}

		js := n.client.GetJetStream()
		if _, err := js.CreateOrUpdateStream(ctx, cfg); err != nil {
			return fmt.Errorf("failed to create or update stream %s: %w", streamConfig.Name, err)
		}
		slog.InfoContext(ctx, "Stream ready", slog.String("name", streamConfig.Name))
	}

	return nil
}

func (n *initializer) createConsumers(ctx context.Context, consumers []natsdeps.ConsumerConfig) error {
	for _, consumerConfig := range consumers {
		slog.InfoContext(ctx, "Creating consumer",
			slog.String("name", consumerConfig.Name),
			slog.String("stream", consumerConfig.StreamName))

		ackPolicy := jetstream.AckNonePolicy
		if *consumerConfig.AckExplicit {
			ackPolicy = jetstream.AckExplicitPolicy
		}

		cfg := jetstream.ConsumerConfig{
			Name:       consumerConfig.DurableName,
			Durable:    consumerConfig.DurableName,
			AckPolicy:  ackPolicy,
			MaxDeliver: consumerConfig.MaxDeliver,
		}

		// Set deliver policy based on configuration
		switch strings.ToLower(consumerConfig.DeliverPolicy) {
		case "all":
			cfg.DeliverPolicy = jetstream.DeliverAllPolicy
		case "last":
			cfg.DeliverPolicy = jetstream.DeliverLastPolicy
		case "new":
			cfg.DeliverPolicy = jetstream.DeliverNewPolicy
		case "by_start_time":
			cfg.DeliverPolicy = jetstream.DeliverByStartTimePolicy
			// Note: Need to set OptStartTime for this policy
		case "by_start_sequence":
			cfg.DeliverPolicy = jetstream.DeliverByStartSequencePolicy
			// Note: Need to set OptStartSeq for this policy
		default:
			cfg.DeliverPolicy = jetstream.DeliverAllPolicy // default
		}

		// Set replay policy based on configuration
		switch strings.ToLower(consumerConfig.ReplayPolicy) {
		case "instant":
			cfg.ReplayPolicy = jetstream.ReplayInstantPolicy
		case "original":
			cfg.ReplayPolicy = jetstream.ReplayOriginalPolicy
		default:
			cfg.ReplayPolicy = jetstream.ReplayInstantPolicy // default
		}

		// Set filter subject if configured
		if consumerConfig.FilterSubject != "" {
			cfg.FilterSubject = consumerConfig.FilterSubject
		}

		js := n.client.GetJetStream()
		if _, err := js.CreateOrUpdateConsumer(ctx, consumerConfig.StreamName, cfg); err != nil {
			return fmt.Errorf("failed to create consumer %s for stream %s: %w", consumerConfig.Name, consumerConfig.StreamName, err)
		}

		slog.InfoContext(ctx, "Created consumer successfully",
			slog.String("name", consumerConfig.Name),
			slog.String("stream", consumerConfig.StreamName))
	}

	return nil
}
