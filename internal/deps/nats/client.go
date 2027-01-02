package nats

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
	"gopkg.in/yaml.v3"
)

// Config holds the NATS configuration
type Config struct {
	NATSUrl         string `env:"NATS_URL,default=nats://localhost:4222"`
	JWT             string `env:"NATS_JWT"`
	Seed            string `env:"NATS_SEED"`
	CredsFile       string `env:"NATS_CREDS_FILE"`
	StreamsConfig   string `env:"NATS_STREAMS_CONFIG,default=schema/nats/streams.yaml"`
	ConsumersConfig string `env:"NATS_CONSUMERS_CONFIG,default=schema/nats/consumers.yaml"`
	// StreamReplicas is the replica count the migrate job applies to every stream.
	// It lives in the environment rather than streams.yaml because the correct
	// value differs per deployment: a standalone server must stay at 1 (enforced
	// by checkReplicaSupport, not by the server), and streams.yaml is baked into
	// the image, so it cannot vary.
	StreamReplicas int `env:"NATS_STREAM_REPLICAS,default=1"`
	// RecordingsMaxBytes, when set, replaces streams.yaml's size limit of the recordings
	// stream: how much disk a deployment can spare for it differs, as replicas do.
	RecordingsMaxBytes int64 `env:"NATS_RECORDINGS_MAX_BYTES"`
}

type StreamConfig struct {
	Name            string        `yaml:"name"`
	Subjects        []string      `yaml:"subjects"`
	Description     string        `yaml:"description"`
	RetentionPolicy string        `yaml:"retention_policy"`
	MaxConsumers    int           `yaml:"max_consumers"`
	MaxMsgs         int64         `yaml:"max_msgs"`
	MaxBytes        int64         `yaml:"max_bytes"`
	MaxAge          time.Duration `yaml:"max_age"`
	Storage         string        `yaml:"storage"`
	// Discard is the policy when a limit (max_bytes/max_msgs) is hit: "old"
	// (default) drops the oldest messages to admit new ones, "new" rejects new
	// publishes. DLQ streams use "new" so a full DLQ fails the publish loudly
	// (surfaced via the nats.dlq_messages_total outcome=dropped metric) instead of
	// silently overwriting the oldest dead-letter evidence.
	Discard string `yaml:"discard"`
}

type ConsumerConfig struct {
	Name          string `yaml:"name"`
	StreamName    string `yaml:"stream_name"`
	DurableName   string `yaml:"durable_name"`
	FilterSubject string `yaml:"filter_subject"`
	DeliverPolicy string `yaml:"deliver_policy"`
	AckExplicit   *bool  `yaml:"ack_explicit"`
	MaxDeliver    int    `yaml:"max_deliver"`
	ReplayPolicy  string `yaml:"replay_policy"`
}

// NATSClient wraps the NATS connection and JetStream context
type NATSClient struct {
	conn      *nats.Conn
	jetStream jetstream.JetStream
	config    *Config
	closed    atomic.Bool
}

// New creates a new NATS client
func New(ctx context.Context) (*NATSClient, error) {
	var cfg Config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return nil, fmt.Errorf("failed to process NATS configuration: %w", err)
	}

	client := &NATSClient{config: &cfg}
	opts := []nats.Option{
		nats.Name("pug-nats-client"),
		// nats.go's default closes the connection for good after 60 failed reconnects per
		// server (two minutes or more), and nothing redials it.
		nats.MaxReconnects(-1),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil {
				slog.WarnContext(ctx, "nats disconnected", slogx.Error(err))
			}
		}),
		nats.ReconnectHandler(func(*nats.Conn) {
			slog.InfoContext(ctx, "nats reconnected")
		}),
		nats.ClosedHandler(func(c *nats.Conn) {
			client.closed.Store(true)
			if err := c.LastError(); err != nil {
				slog.ErrorContext(ctx, "nats connection closed", slogx.Error(err)) // puglint:exempt (nats callback, no span)
			}
		}),
	}

	if cfg.JWT != "" && cfg.Seed != "" {
		opts = append(opts, nats.UserJWTAndSeed(cfg.JWT, cfg.Seed))
	} else if cfg.CredsFile != "" {
		opts = append(opts, nats.UserCredentials(cfg.CredsFile))
	}

	conn, err := nats.Connect(cfg.NATSUrl, opts...)
	if _, ok := errors.AsType[*url.Error](err); ok {
		// It quotes the address, and so the password.
		return nil, errors.New("NATS_URL is not a valid address. Its user and password must be URL-encoded")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to connect to NATS: %w", err)
	}

	js, err := jetstream.New(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to create JetStream context: %w", err)
	}

	client.conn = conn
	client.jetStream = &tracedJetStream{js}
	return client, nil
}

// IsConnected reports whether the underlying NATS connection is currently
// established. Used by the worker readiness probe; a closed or reconnecting
// conn is not ready.
func (nc *NATSClient) IsConnected() bool {
	return nc.conn != nil && nc.conn.IsConnected()
}

// IsClosed reports whether the connection has closed for good, which nats.go still does
// on a repeated auth error or an unknown server error despite unlimited reconnects. It
// reads a flag since conn.IsClosed waits on a lock a reconnect holds through its dial.
func (nc *NATSClient) IsClosed() bool {
	return nc.conn == nil || nc.closed.Load()
}

// MaxPayload is the connected server's max_payload, the largest message it accepts, or 0
// with no connection.
func (nc *NATSClient) MaxPayload() int64 {
	if nc.conn == nil {
		return 0
	}
	return nc.conn.MaxPayload()
}

// ClusterName returns the connected server's cluster name, or "" when the server
// is standalone. Callers use it to tell a real JetStream cluster from a single
// server that would accept a replicated stream and then lose it on restart.
func (nc *NATSClient) ClusterName() string {
	if nc.conn == nil {
		return ""
	}
	return nc.conn.ConnectedClusterName()
}

// Address returns the connected server's host and port, without the user, password or token
// that its URL can hold, or "" with no connection.
func (nc *NATSClient) Address() string {
	u, err := url.Parse(nc.conn.ConnectedUrl())
	if err != nil {
		return ""
	}
	return u.Host
}

// Close closes the NATS connection
func (nc *NATSClient) Close() {
	if nc.conn != nil {
		nc.conn.Close()
	}
}

// GetJetStream returns the JetStream context
func (nc *NATSClient) GetJetStream() jetstream.JetStream {
	return nc.jetStream
}

// GetConfig returns the NATS configuration
func (nc *NATSClient) GetConfig() *Config {
	return nc.config
}

// ReadStreamConfig reads the stream configuration from the specified file: the streams to
// create, and the names of the removed ones to delete
func (nc *NATSClient) ReadStreamConfig() ([]StreamConfig, []string, error) {
	if _, err := os.Stat(nc.config.StreamsConfig); os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("streams config file does not exist: %s", nc.config.StreamsConfig)
	}

	data, err := os.ReadFile(nc.config.StreamsConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read streams config file: %w", err)
	}

	var config struct {
		Streams        []StreamConfig `yaml:"streams"`
		RemovedStreams []string       `yaml:"removed_streams"`
	}

	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, nil, fmt.Errorf("failed to parse streams config: %w", err)
	}

	for _, stream := range config.Streams {
		if slices.Contains(config.RemovedStreams, stream.Name) {
			return nil, nil, fmt.Errorf("stream %s is in both streams and removed_streams", stream.Name)
		}
	}

	return config.Streams, config.RemovedStreams, nil
}

// ReadConsumerConfig reads the consumer configuration from the specified file
func (nc *NATSClient) ReadConsumerConfig() ([]ConsumerConfig, error) {
	if _, err := os.Stat(nc.config.ConsumersConfig); os.IsNotExist(err) {
		return nil, fmt.Errorf("consumers config file does not exist: %s", nc.config.ConsumersConfig)
	}

	data, err := os.ReadFile(nc.config.ConsumersConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to read consumers config file: %w", err)
	}

	var config struct {
		Consumers []ConsumerConfig `yaml:"consumers"`
	}

	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to parse consumers config: %w", err)
	}

	for i := range config.Consumers {
		if config.Consumers[i].AckExplicit == nil {
			ack := true
			config.Consumers[i].AckExplicit = &ack
		}
		if config.Consumers[i].DeliverPolicy == "" {
			config.Consumers[i].DeliverPolicy = "all"
		}
		if config.Consumers[i].ReplayPolicy == "" {
			config.Consumers[i].ReplayPolicy = "instant"
		}
	}

	return config.Consumers, nil
}

// GetConsumerConfigByName retrieves a consumer configuration by its name
func (nc *NATSClient) GetConsumerConfigByName(name string) (*ConsumerConfig, error) {
	consumers, err := nc.ReadConsumerConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to read consumer configs: %w", err)
	}

	for _, consumer := range consumers {
		if consumer.Name == name || consumer.DurableName == name {
			return &consumer, nil
		}
	}

	return nil, fmt.Errorf("consumer configuration not found for name: %s", name)
}

// GetStreamConfigByName retrieves a stream configuration by its name
func (nc *NATSClient) GetStreamConfigByName(name string) (*StreamConfig, error) {
	streams, _, err := nc.ReadStreamConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to read stream configs: %w", err)
	}

	for _, stream := range streams {
		if stream.Name == name {
			return &stream, nil
		}
	}

	return nil, fmt.Errorf("stream configuration not found for name: %s", name)
}

// Publish publishes a message to the specified subject
func (nc *NATSClient) Publish(ctx context.Context, subject string, data []byte) error {
	_, err := nc.jetStream.Publish(ctx, subject, data)
	return err
}

// nats-server's JSStreamDuplicateMessageConflict; nats.go v1.54.0 has no constant for it.
const errCodeDuplicateInProcess jetstream.ErrorCode = 10158

// IsDuplicateInProcess reports a publish refused because a replicated stream has staged
// a message with the same msg ID but not stored it yet: a retry signal, not a fault.
func IsDuplicateInProcess(err error) bool {
	apiErr, ok := errors.AsType[*jetstream.APIError](err)
	return ok && apiErr.ErrorCode == errCodeDuplicateInProcess
}
