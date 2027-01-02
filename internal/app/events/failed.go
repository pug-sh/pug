package events

import (
	"context"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/pug-sh/pug/internal/app/dlq"
)

const noRoom = "The DLQ is full, so it may lack some failed batches. `pug events restore --since <time>` finds those too.\n"

// Failed lists the batches in the DLQ.
func (c *CLI) Failed(ctx context.Context, out io.Writer) error {
	fmt.Fprintf(out, "Using NATS at %s.\n\n", c.NATS.Address())
	info := c.DLQ.CachedInfo()
	if info.State.Msgs == 0 {
		_, err := fmt.Fprintln(out, "The DLQ is empty.")
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	dlq.Row(tw, "Batch", "Failed (UTC)", "Project", "Events", "Tries", "Reason")
	batches, events := 0, 0
	for msg, err := range dlq.Read(ctx, c.DLQ, jetstream.OrderedConsumerConfig{}, info.State.LastSeq) {
		if err != nil {
			return errors.Join(err, tw.Flush())
		}
		b := fromDLQ(msg)
		batches++
		events += len(b.events)
		dlq.Row(tw, dlq.NumberText(b.number), msg.Time.UTC().Format(time.DateTime), b.projectID, dlq.Num(len(b.events)),
			dlq.OrUnknown(msg.Header.Get("delivery_count")), dlq.Short(dlq.Reason(msg)))
	}
	fmt.Fprintf(tw, "\n%s, %s.", batchCount(batches), eventCount(events))
	if kept := info.Config.MaxAge; kept > 0 {
		fmt.Fprintf(tw, " The first one expires on %s.", info.State.FirstTime.Add(kept).UTC().Format(time.DateOnly))
	}
	fmt.Fprintln(tw)
	if c.Full() {
		fmt.Fprint(tw, noRoom)
	}
	return tw.Flush()
}

// FailedBatch describes one batch, in the DLQ or not.
func (c *CLI) FailedBatch(ctx context.Context, out io.Writer, number uint64) error {
	fmt.Fprintf(out, "Using NATS at %s.\n\n", c.NATS.Address())
	failed, err := c.Failures(ctx, 1)
	if err != nil {
		return err
	}
	f, inDLQ := failed[number]
	batches, err := c.load(ctx, []ref{{number: number, dlq: f.Place}})
	if err != nil {
		return err
	}
	b := batches[0]
	if b == nil {
		return noBatch(number)
	}
	accepted, err := c.acceptedAt(ctx, b)
	if err != nil {
		return err
	}

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	dlq.Row(tw, "Batch", dlq.NumberText(number))
	dlq.Row(tw, "Project", dlq.OrUnknown(b.projectID))
	when := "unknown, since NATS keeps a batch for 30 days"
	if !accepted.IsZero() {
		when = accepted.UTC().Format(time.DateTime) + " UTC"
	}
	dlq.Row(tw, "Accepted", when)
	if inDLQ {
		dlq.Row(tw, "Failed", f.At.UTC().Format(time.DateTime)+" UTC")
		dlq.Row(tw, "Tries", dlq.OrUnknown(f.Tries))
		dlq.Row(tw, "Reason", f.Reason)
	} else {
		dlq.Row(tw, "Failed", "it isn't in the DLQ")
	}
	if b.broken != "" {
		dlq.Row(tw, "Content", b.broken)
	}
	if len(b.events) > 0 {
		dlq.Row(tw)
		dlq.Row(tw, "Event", "Name", "Time (UTC)")
	}
	for _, e := range b.events {
		dlq.Row(tw, dlq.Printable(e.GetEventId()), dlq.Printable(e.GetKind()), e.GetOccurTime().AsTime().UTC().Format("2006-01-02 15:04:05.000"))
	}
	return tw.Flush()
}

func noBatch(number uint64) error {
	return fmt.Errorf("NATS has no batch %d. It keeps each for 30 days", number)
}
