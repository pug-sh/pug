// Package scheduler runs pug's scheduled jobs in one process, each on its own timer, for those who would rather not
// schedule every one of them.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
)

const (
	startGap   = 10 * time.Second // between the first passes of two jobs
	retryAfter = time.Hour        // for a job that runs less often than this
)

// Run runs the jobs that are on until ctx is done, and returns once their passes have stopped.
func Run(ctx context.Context) error {
	// Ahead of every pass, so that telemetry ends with the process and not with the first pass that sets it up.
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	var cfg settings
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return fmt.Errorf("scheduler settings: %w", err)
	}
	all, err := jobs(ctx, cfg)
	if err != nil {
		return err
	}
	var on, off []job
	for _, j := range all {
		if j.off == "" {
			on = append(on, j)
		} else {
			off = append(off, j)
		}
	}

	slog.InfoContext(ctx, "scheduler started", slog.Int("on", len(on)), slog.Int("off", len(off)))
	for _, j := range on {
		slog.InfoContext(ctx, "job on", slog.String("job", j.String()), slog.Duration("every", j.every))
	}
	for _, j := range off {
		slog.InfoContext(ctx, "job off", slog.String("job", j.String()), slog.String("reason", j.off))
	}

	s := newScheduler()
	nats.ServeHealth(ctx, s.probes())
	s.run(ctx, on)
	slog.InfoContext(ctx, "scheduler stopped")
	return nil
}

type scheduler struct {
	mu     sync.Mutex
	failed map[string]bool // the jobs whose last pass failed
}

func newScheduler() *scheduler { return &scheduler{failed: map[string]bool{}} }

func (s *scheduler) run(ctx context.Context, jobs []job) {
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Go(func() { s.repeat(ctx, j, time.Duration(i)*startGap) })
	}
	wg.Wait()
}

// repeat runs j after wait, and then every time it is due. A pass that takes longer than that skips the turns it missed.
func (s *scheduler) repeat(ctx context.Context, j job, wait time.Duration) {
	for sleep(ctx, wait) {
		start := time.Now()
		err := pass(ctx, j)
		if ctx.Err() != nil {
			return
		}
		every := j.every
		if err != nil {
			every = min(every, retryAfter)
		}
		wait = every - time.Since(start)%every
		s.ended(ctx, j, err, wait)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// pass runs j once. A panic is a failure like any other, so that the other jobs go on. One in a goroutine that j starts
// can't be recovered here, and ends the process.
func pass(ctx context.Context, j job) (err error) {
	defer func() {
		if p := recover(); p != nil {
			ctx := context.WithoutCancel(ctx)
			err = fmt.Errorf("panic in job %s: %v", j, p)
			slog.ErrorContext(ctx, "recovered panic in job", slogx.Error(err), slog.String("job", j.String()),
				slog.String("stack", string(debug.Stack())))
			telemetry.RecordError(ctx, err)
		}
	}()
	return j.run(ctx)
}

func (s *scheduler) ended(ctx context.Context, j job, err error, wait time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.failed, j.String())
		return
	}
	s.failed[j.String()] = true
	// The pass logged the error itself, as one.
	slog.WarnContext(ctx, "job failed", slog.String("job", j.String()), slogx.Error(err), slog.Duration("runs_again_in", wait.Round(time.Second)))
}

// probes says the process is live even while a job fails, since a restart doesn't mend that.
func (s *scheduler) probes() http.Handler {
	return nats.HealthMux(func() error { return nil }, s.ready)
}

// ready fails while a job's last pass did, which is what a CronJob's exit code would show.
func (s *scheduler) ready() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.failed) == 0 {
		return nil
	}
	return errors.New("the last pass failed: " + strings.Join(slices.Sorted(maps.Keys(s.failed)), ", "))
}
