package annotations

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// exceptions counts the errors recorded on the span call runs in.
func exceptions(t *testing.T, call func(ctx context.Context) error) int {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	ctx, span := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("test").Start(t.Context(), "call")
	if err := call(ctx); err == nil {
		t.Fatal("call succeeded, want a database error")
	}
	span.End()
	n := 0
	for _, s := range rec.Ended() {
		for _, e := range s.Events() {
			if e.Name == "exception" {
				n++
			}
		}
	}
	return n
}

// A database error is recorded where the service meets it, once, so the
// handler only translates it.
func TestDatabaseErrorsAreRecordedOnce(t *testing.T) {
	// Nothing listens on port 1: every query fails to connect.
	pg, err := pgxpool.New(t.Context(), "postgres://pug@127.0.0.1:1/pug?connect_timeout=1")
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pg.Close)
	svc := NewService(pg)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for name, call := range map[string]func(ctx context.Context) error{
		"List": func(ctx context.Context) error {
			_, _, err := svc.List(ctx, "p", at, at.Add(time.Hour), 0, "")
			return err
		},
		"Create": func(ctx context.Context) error {
			_, err := svc.Create(ctx, "p", "a", PersonNote{Text: "Launch", Start: at})
			return err
		},
		"Update": func(ctx context.Context) error {
			_, err := svc.Update(ctx, "p", "n", PersonNote{Text: "Launch", Start: at}, Fields{Text: true})
			return err
		},
		"Delete": func(ctx context.Context) error { return svc.Delete(ctx, "p", "n") },
	} {
		if got := exceptions(t, call); got != 1 {
			t.Errorf("%s recorded %d errors, want 1", name, got)
		}
	}
}

// An emoji Twemoji doesn't draw is the caller's mistake, not a failure, so
// nothing records it.
func TestUnsupportedEmojiIsNotRecorded(t *testing.T) {
	svc := NewService(nil)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	got := exceptions(t, func(ctx context.Context) error {
		_, err := svc.Create(ctx, "p", "a", PersonNote{Text: "Launch", Start: at, Emoji: "x"})
		return err
	})
	if got != 0 {
		t.Errorf("Create with an emoji Twemoji doesn't draw recorded %d errors, want 0", got)
	}
}
