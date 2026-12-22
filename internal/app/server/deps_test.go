package server

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sethvargo/go-envconfig"
)

func TestNewDepsFailsWithoutPostgres(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	t.Setenv("PUG_JWT_SECRET_KEY", "test")
	t.Setenv("DATABASE_URL", "postgres://pug@127.0.0.1:1/pug")
	for _, k := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"} {
		t.Setenv(k, "")
	}

	if _, err := newDeps(t.Context()); !errors.As(err, new(*pgconn.ConnectError)) {
		t.Fatalf("newDeps = %v, want a Postgres connect error", err)
	}
}

// The settings sit in a nested struct. Unread, they would quietly put every insight back on the
// daily rollup, and every query under the default memory limit.
func TestConfigReadsTheInsightsSettings(t *testing.T) {
	for value, want := range map[string]bool{"true": true, "false": false, "": false} {
		var cfg config
		if err := envconfig.ProcessWith(t.Context(), &envconfig.Config{
			Target:   &cfg,
			Lookuper: envconfig.MapLookuper(map[string]string{"PUG_JWT_SECRET_KEY": "key", "PUG_ROLLUP_30M_ENABLED": value, "PUG_INSIGHTS_MAX_MEMORY_USAGE": "5000000000"}),
		}); err != nil {
			t.Fatal(err)
		}
		if got := cfg.Insights.Rollup30mEnabled; got != want {
			t.Errorf("PUG_ROLLUP_30M_ENABLED=%q reads as %t, want %t", value, got, want)
		}
		if got := cfg.Insights.MaxMemoryUsage; got != 5_000_000_000 {
			t.Errorf("PUG_INSIGHTS_MAX_MEMORY_USAGE=5000000000 reads as %d", got)
		}
	}
}
