package dlq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/pug-sh/pug/internal/app/cron"
)

const (
	askWorker = 250 * time.Millisecond
	retryLock = time.Second
	sayEvery  = 10 * time.Second
)

// ErrStopped is what a restore returns that was told to stop. The next one finds what it stored.
var ErrStopped = errors.New("stopped before the end. Run it again to go on")

// Progress is where a command says what it does.
type Progress struct {
	Out  io.Writer
	said time.Time // when it last said how far it is, or began
}

func NewProgress(out io.Writer) *Progress {
	return &Progress{Out: out, said: time.Now()}
}

func (p *Progress) Print(format string, args ...any) {
	fmt.Fprintf(p.Out, format, args...)
}

// Say prints only if nothing was said for a while.
func (p *Progress) Say(format string, args ...any) {
	if time.Since(p.said) >= sayEvery {
		p.said = time.Now()
		p.Print(format, args...)
	}
}

// Worker is one of those that take a stream's messages.
type Worker struct {
	Name      string // as in "the events worker"
	Consumer  string
	Store     string // the database it writes to
	One, Many string // what it takes, as in "batch" and "batches"
}

// Await returns once w stored or gave up on every message of its own up to the one numbered last.
func (q *Queue) Await(ctx context.Context, p *Progress, w Worker, last uint64) error {
	worker, err := q.Accepted.Consumer(ctx, w.Consumer)
	if err != nil {
		return fmt.Errorf("look up the %s worker: %w", w.Name, err)
	}
	var done uint64
	moved := time.Now()
	for {
		info, err := worker.Info(ctx)
		if err != nil {
			return fmt.Errorf("ask how far the %s worker is: %w", w.Name, err)
		}
		at := info.AckFloor.Stream
		// The ack floor alone won't do: a message whose worker was killed in its last try holds it
		// back until another one is acknowledged.
		if at >= last || info.Delivered.Stream >= last && info.NumAckPending == 0 {
			return nil
		}
		if at > done {
			done, moved = at, time.Now()
		}
		left := Count(int(min(last-at, info.NumPending+uint64(info.NumAckPending))), w.One, w.Many)
		if time.Since(moved) >= q.Patience {
			return fmt.Errorf("the %s worker has finished no %s for %s, with %s left. Is it running, and is %s up? Run this again once it goes on",
				w.Name, w.One, strings.TrimSuffix(q.Patience.String(), "0s"), left, w.Store)
		}
		p.Say("Waiting for the %s worker, which has %s left.\n", w.Name, left)
		if err := sleep(ctx, askWorker); err != nil {
			return err
		}
	}
}

// WithLock holds the lock of `pug cron erasure` while fn runs. An erasure then can't miss what
// is on its way to a database, and no other restore sends the same.
func (q *Queue) WithLock(ctx context.Context, p *Progress, fn func(context.Context) error) error {
	for said := false; ; said = true {
		err := cron.WithLock(ctx, q.Postgres, cron.JobErasure, fn)
		if !errors.Is(err, cron.ErrLockHeld) {
			return err
		}
		if !said {
			p.Print("Waiting for an erasure pass or another restore to end.\n")
		}
		if err := sleep(ctx, retryLock); err != nil {
			return err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
