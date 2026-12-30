package telemetry

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/log"
)

func TestInstallStdoutLogHandler_wrapsCorrelationHandler(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	installStdoutLogHandler()
	if _, ok := slog.Default().Handler().(*correlationHandler); !ok {
		t.Fatalf("handler type = %T, want *correlationHandler", slog.Default().Handler())
	}
}

func TestInstallOTLPLogHandler_wrapsCorrelationHandler(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	installOTLPLogHandler("test", log.NewLoggerProvider())
	if _, ok := slog.Default().Handler().(*correlationHandler); !ok {
		t.Fatalf("handler type = %T, want *correlationHandler", slog.Default().Handler())
	}
}

func TestShutdownContextPreservesDeadline(t *testing.T) {
	parent := context.Background()
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()

	shutdownCtx, shutdownCancel := shutdownContext(ctx)
	defer shutdownCancel()

	if shutdownCtx != ctx {
		t.Fatal("expected shutdown context to reuse caller context when deadline exists")
	}

	deadline, ok := shutdownCtx.Deadline()
	if !ok {
		t.Fatal("expected shutdown context deadline to be preserved")
	}
	parentDeadline, _ := ctx.Deadline()
	if !deadline.Equal(parentDeadline) {
		t.Fatalf("expected deadline %v, got %v", parentDeadline, deadline)
	}
}

func TestShutdownContextAddsDefaultTimeoutWithoutDeadline(t *testing.T) {
	ctx := context.Background()

	before := time.Now()
	shutdownCtx, cancel := shutdownContext(ctx)
	defer cancel()

	deadline, ok := shutdownCtx.Deadline()
	if !ok {
		t.Fatal("expected shutdown context to add a fallback deadline")
	}
	remaining := time.Until(deadline)
	if remaining > shutdownTimeout || remaining < shutdownTimeout-time.Second {
		t.Fatalf("expected remaining timeout near %v, got %v", shutdownTimeout, remaining)
	}
	if deadline.Before(before) {
		t.Fatal("expected shutdown deadline to be in the future")
	}
}

func TestShutdownOnExitDropsCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// The callback is the only point the shutdown context is still live, so the
	// assertions sit there.
	called := false
	ShutdownOnExit(ctx, func(c context.Context) error {
		called = true
		if err := c.Err(); err != nil {
			t.Errorf("shutdown context inherited cancellation: %v", err)
		}
		deadline, ok := c.Deadline()
		if !ok {
			t.Error("expected a shutdown deadline")
			return nil
		}
		if budget := time.Until(deadline); budget <= 0 || budget > exitShutdownTimeout {
			t.Errorf("deadline budget = %v, want (0, %v]", budget, exitShutdownTimeout)
		}
		return nil
	})

	if !called {
		t.Fatal("shutdown func was not called")
	}
}

// One process may set telemetry up many times, as the scheduler does with every pass. Only the first one ends it.
func TestSetupSDKGivesOnlyItsFirstCallerTheShutdown(t *testing.T) {
	prevTracer, prevMeter, prevLogger, prevSlog := otel.GetTracerProvider(), otel.GetMeterProvider(), otel.GetLoggerProvider(), slog.Default()
	setupOnce = sync.Once{}
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTracer)
		otel.SetMeterProvider(prevMeter)
		otel.SetLoggerProvider(prevLogger)
		slog.SetDefault(prevSlog)
		setupOnce = sync.Once{}
	})
	clearOTLPEndpointEnv(t)
	t.Setenv(envOTLPEndpoint, "http://127.0.0.1:1")

	first, err := SetupSDK(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	second, err := SetupSDK(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	recording := func() bool {
		_, span := otel.Tracer("test").Start(t.Context(), "span")
		defer span.End()
		return span.IsRecording()
	}
	if err := second(t.Context()); err != nil {
		t.Errorf("the second caller's shutdown: %v", err)
	}
	if !recording() {
		t.Error("the second caller's shutdown ended telemetry for everyone")
	}
	// Nothing listens on that port, so the last flush fails.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_ = first(ctx)
	if recording() {
		t.Error("the first caller's shutdown didn't end telemetry")
	}
}
