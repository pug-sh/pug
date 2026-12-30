package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/otelconnect"
	"github.com/pug-sh/pug/internal/slogx"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

const shutdownTimeout = 5 * time.Second

// An exit flush arrives with this deadline already set, which shutdownContext
// preserves — so it outranks that function's 5s no-deadline fallback.
const exitShutdownTimeout = 10 * time.Second

var (
	setupOnce   sync.Once
	setupResult func(context.Context) error
	setupErr    error
)

// SetupSDK bootstraps the OpenTelemetry pipeline (propagator, tracer, meter, and
// logger providers). It is safe to call from multiple goroutines; only the first
// call initializes the SDK. Subsequent calls return the same shutdown function.
//
// The returned shutdown is idempotent: only the first call performs the actual
// shutdown; later calls do not re-run it and return the result (including any
// error) cached from the first call — so they return nil only if that first
// shutdown succeeded. The first caller's context governs the shutdown, so pass a
// context with a live deadline; the cached result is reused for the rest of the
// process lifetime.
//
// On failure (only the OTLP path can fail, during exporter/provider init; the
// stdout path is infallible), returns a non-nil error and a nil shutdown
// function — do not invoke shutdown when err != nil.
//
// The export mode is detected from the standard OTLP endpoint environment
// variables on the first call only (sync.Once): a configured OTLP endpoint
// selects OTLP export, otherwise telemetry logs to stdout. Set those vars in
// the process environment before starting the server or any worker.
func SetupSDK(ctx context.Context) (func(context.Context) error, error) {
	setupOnce.Do(func() {
		switch resolveOtelMode() {
		case "otlp":
			setupResult, setupErr = doSetupSDK(ctx)
		default: // "stdout"
			setupResult = doSetupWithoutExport(ctx)
		}
	})
	return setupResult, setupErr
}

func doSetupSDK(ctx context.Context) (func(context.Context) error, error) {
	var shutdowns []func(context.Context) error
	success := false
	defer func() {
		if !success {
			for _, shutdown := range slices.Backward(shutdowns) {
				if err := shutdown(ctx); err != nil {
					slog.ErrorContext(ctx, "cleanup error during init rollback", slogx.Error(err))
				}
			}
		}
	}()

	otel.SetTextMapPropagator(newPropagator())

	tracerProvider, err := newTracesProvider(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "unable to create tracer provider", slogx.Error(err))
		return nil, err
	}
	shutdowns = append(shutdowns, tracerProvider.Shutdown)

	meterProvider, err := newMetricsProvider(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "unable to create meter provider", slogx.Error(err))
		return nil, err
	}
	shutdowns = append(shutdowns, meterProvider.Shutdown)

	loggerProvider, err := newLoggerProvider(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "unable to create logger provider", slogx.Error(err))
		return nil, err
	}
	shutdowns = append(shutdowns, loggerProvider.Shutdown)

	// Set globals now that all providers initialized successfully.
	otel.SetTracerProvider(tracerProvider)
	otel.SetMeterProvider(meterProvider)
	otel.SetLoggerProvider(loggerProvider)

	serviceName := os.Getenv("OTEL_SERVICE_NAME")
	if serviceName == "" {
		slog.WarnContext(ctx, "OTEL_SERVICE_NAME is not set; traces, metrics, and logs will lack a service name identifier")
	}
	installOTLPLogHandler(serviceName, loggerProvider)
	slog.InfoContext(ctx, "OTLP endpoint configured; exporting telemetry via OTLP")

	success = true
	return onceShutdown(func(ctx context.Context) error {
		shutdownCtx, cancel := shutdownContext(ctx)
		defer cancel()
		var errs []error
		if err := tracerProvider.Shutdown(shutdownCtx); err != nil {
			slog.ErrorContext(shutdownCtx, "failed to shutdown tracer provider", slogx.Error(err))
			errs = append(errs, err)
		}
		if err := meterProvider.Shutdown(shutdownCtx); err != nil {
			slog.ErrorContext(shutdownCtx, "failed to shutdown meter provider", slogx.Error(err))
			errs = append(errs, err)
		}
		// Restore a plain stderr logger before shutting down the OTel logger
		// provider so its own shutdown error can still be logged.
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
		if err := loggerProvider.Shutdown(shutdownCtx); err != nil {
			slog.ErrorContext(shutdownCtx, "failed to shutdown logger provider", slogx.Error(err))
			errs = append(errs, err)
		}
		return errors.Join(errs...)
	}), nil
}

// ShutdownOnExit flushes telemetry as a process exits, with cancellation
// stripped: the caller's ctx is usually the already-cancelled shutdown signal,
// and inheriting it would abort the final flush.
func ShutdownOnExit(ctx context.Context, shutdown func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exitShutdownTimeout)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		slog.ErrorContext(ctx, "failed to shutdown telemetry", slogx.Error(err))
	}
}

// shutdownContext preserves the caller's deadline when present and applies a
// fallback timeout only when the caller provides no deadline.
func shutdownContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return context.WithTimeout(context.Background(), shutdownTimeout)
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, shutdownTimeout)
}

// onceShutdown wraps a shutdown function so that only the first call executes it;
// subsequent calls return the same result without re-running the function. The
// context passed to the first call is the one used for the shutdown; contexts
// from later calls are ignored.
func onceShutdown(fn func(context.Context) error) func(context.Context) error {
	var once sync.Once
	var err error
	return func(ctx context.Context) error {
		once.Do(func() { err = fn(ctx) })
		return err
	}
}

// NewOtelInterceptor initializes the OpenTelemetry SDK and returns a Connect RPC
// interceptor for automatic span creation, along with a cleanup function that
// must be called on shutdown.
func NewOtelInterceptor(ctx context.Context) (*otelconnect.Interceptor, func(context.Context) error, error) {
	shutdown, err := SetupSDK(ctx)
	if err != nil {
		return nil, nil, err
	}

	otelInterceptor, err := otelconnect.NewInterceptor()
	if err != nil {
		slog.ErrorContext(ctx, "failed to create otel interceptor", slogx.Error(err))
		if shutdownErr := shutdown(ctx); shutdownErr != nil {
			slog.ErrorContext(ctx, "failed to shutdown otel after interceptor failure", slogx.Error(shutdownErr))
		}
		return nil, nil, err
	}

	return otelInterceptor, shutdown, nil
}

// insecureExporter returns true when OTEL_EXPORTER_OTLP_INSECURE is "true" or
// unset. The OTel SDK's gRPC exporters default to TLS; this helper defaults to
// insecure for local development while allowing production deployments to enable
// TLS by setting the env var to "false".
func insecureExporter() bool {
	v := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_INSECURE"))
	return v == "" || strings.EqualFold(v, "true")
}

// tlsEndpoint returns the http:// endpoint of a signal ("TRACES", "METRICS" or
// "LOGS") as an https:// one, for when insecureExporter is false. The exporters go
// by the scheme before OTEL_EXPORTER_OTLP_INSECURE, so to an http:// endpoint they
// would send plaintext although the operator asked for TLS. Passing them TLS
// credentials instead would drop the certificates that the environment names.
// A signal's own OTEL_EXPORTER_OTLP_<SIGNAL>_INSECURE=true still means plaintext.
func tlsEndpoint(signal string) (string, bool) {
	own := "OTEL_EXPORTER_OTLP_" + signal
	if strings.EqualFold(strings.TrimSpace(os.Getenv(own+"_INSECURE")), "true") {
		return "", false
	}
	for _, name := range []string{own + "_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT"} {
		endpoint := strings.TrimSpace(os.Getenv(name))
		u, err := url.Parse(endpoint)
		if endpoint == "" || err != nil {
			continue // the exporters skip a blank or malformed one too
		}
		if u.Scheme != "http" {
			return "", false
		}
		u.Scheme = "https"
		return u.String(), true
	}
	return "", false
}

func newPropagator() propagation.TextMapPropagator {
	return propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
}
