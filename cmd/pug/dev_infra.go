package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	redislog "github.com/redis/go-redis/v9/logging"
)

const infraProbeTimeout = 3 * time.Second

// A parser's own error can quote the password.
var errAddress = errors.New("not a valid address")

type infraHealth struct {
	label string
	// Only host, port and database, since a password can be anywhere else in a URL. It is the
	// variable's name if the URL can't be parsed.
	address string
	err     error
}

func probeInfrastructure(ctx context.Context) []infraHealth {
	targets := []struct {
		label  string
		envKey string
		probe  func(context.Context, string) (string, error)
	}{
		{"PostgreSQL", "DATABASE_URL", probePostgres},
		{"ClickHouse", "CLICKHOUSE_URL", probeClickHouse},
		{"NATS", "NATS_URL", probeNATS},
		{"Redis", "REDIS_URL", probeRedis},
	}

	probeCtx, cancel := context.WithTimeout(ctx, infraProbeTimeout)
	defer cancel()

	results := make([]infraHealth, len(targets))
	var wg sync.WaitGroup

	for i, target := range targets {
		url := os.Getenv(target.envKey)
		if url == "" {
			continue
		}

		wg.Add(1)
		go func(i int, label, url string, probe func(context.Context, string) (string, error)) {
			defer wg.Done()
			address, err := probe(probeCtx, url)
			results[i] = infraHealth{label: label, address: address, err: err}
		}(i, target.label, url, target.probe)
	}

	wg.Wait()

	ordered := make([]infraHealth, 0, len(targets))
	for _, r := range results {
		if r.label == "" {
			continue
		}
		ordered = append(ordered, r)
	}
	return ordered
}

func printInfrastructure(ctx context.Context) {
	fmt.Println(bold + "Infrastructure:" + reset)
	for _, h := range probeInfrastructure(ctx) {
		fmt.Println("  "+green+h.label+":"+reset, h.address, formatInfraHealth(h.err))
	}
	fmt.Println()
}

func formatInfraHealth(err error) string {
	if err == nil {
		return green + "connected" + reset
	}
	return red + "unreachable (" + shortProbeError(err) + ")" + reset
}

func shortProbeError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	msg := err.Error()
	if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
		msg = msg[:idx]
	}
	msg = strings.TrimRight(msg, ": ")
	if len(msg) > 80 {
		return msg[:77] + "..."
	}
	return msg
}

func probePostgres(ctx context.Context, dbURL string) (string, error) {
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return "DATABASE_URL", errAddress
	}
	address := fmt.Sprintf("%s:%d/%s", cfg.ConnConfig.Host, cfg.ConnConfig.Port, cfg.ConnConfig.Database)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return address, err
	}
	defer pool.Close()
	return address, pool.Ping(ctx)
}

func probeClickHouse(ctx context.Context, chURL string) (string, error) {
	opts, err := ch.ParseDSN(chURL)
	if err != nil {
		return "CLICKHOUSE_URL", errAddress
	}
	address := strings.Join(opts.Addr, ",") + "/" + opts.Auth.Database
	conn, err := ch.Open(opts)
	if err != nil {
		return address, err
	}
	defer func() {
		_ = conn.Close()
	}()
	return address, conn.Ping(ctx)
}

func probeNATS(_ context.Context, natsURL string) (string, error) {
	var hosts []string
	for server := range strings.SplitSeq(natsURL, ",") {
		server = strings.TrimSpace(server)
		if !strings.Contains(server, "://") {
			server = "nats://" + server
		}
		u, err := url.Parse(server)
		if err != nil {
			return "NATS_URL", errAddress
		}
		hosts = append(hosts, u.Host)
	}
	address := strings.Join(hosts, ",")
	if len(hosts) > 1 && strings.Contains(natsURL, "@") {
		// A comma in a password splits it too, and its start then reads as a host and port.
		address = "NATS_URL"
	}

	opts := []nats.Option{
		nats.Name("pug-dev-probe"),
		nats.Timeout(infraProbeTimeout),
	}
	if jwt := os.Getenv("NATS_JWT"); jwt != "" {
		if seed := os.Getenv("NATS_SEED"); seed != "" {
			opts = append(opts, nats.UserJWTAndSeed(jwt, seed))
		}
	} else if creds := os.Getenv("NATS_CREDS_FILE"); creds != "" {
		opts = append(opts, nats.UserCredentials(creds))
	}

	conn, err := nats.Connect(natsURL, opts...)
	if err != nil {
		return address, err
	}
	conn.Close()
	return address, nil
}

func probeRedis(ctx context.Context, redisURL string) (string, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return "REDIS_URL", errAddress
	}
	opts.DialerRetries = 1
	opts.DialTimeout = time.Second

	redislog.Disable()
	defer redislog.Enable()

	client := redis.NewClient(opts)
	defer func() {
		_ = client.Close()
	}()
	return fmt.Sprintf("%s/%d", opts.Addr, opts.DB), client.Ping(ctx).Err()
}
