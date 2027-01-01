package events

import (
	"context"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const noRoom = "The DLQ is full, so it may lack some failed batches. `pug events restore --since <time>` finds those too.\n"

// full says whether NATS may have refused to put a batch in the DLQ, for want of room.
func (c *CLI) full() bool {
	info := c.dlq.CachedInfo()
	return info.Config.MaxBytes > 0 && int64(info.State.Bytes)+c.nats.MaxPayload() > info.Config.MaxBytes
}

// Failed lists the batches in the DLQ.
func (c *CLI) Failed(ctx context.Context, out io.Writer) error {
	fmt.Fprintf(out, "Using NATS at %s.\n\n", c.nats.Address())
	info := c.dlq.CachedInfo()
	if info.State.Msgs == 0 {
		_, err := fmt.Fprintln(out, "The DLQ is empty.")
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	row(tw, "Batch", "Failed (UTC)", "Project", "Events", "Tries", "Reason")
	batches, events := 0, 0
	for msg, err := range read(ctx, c.dlq, jetstream.OrderedConsumerConfig{}, info.State.LastSeq) {
		if err != nil {
			return errors.Join(err, tw.Flush())
		}
		b := fromDLQ(msg)
		batches++
		events += len(b.events)
		row(tw, numberText(b.number), msg.Time.UTC().Format(time.DateTime), b.projectID, num(len(b.events)),
			orUnknown(msg.Header.Get("delivery_count")), short(oneLine(msg.Header.Get("error_reason"))))
	}
	fmt.Fprintf(tw, "\n%s, %s.", batchCount(batches), eventCount(events))
	if kept := info.Config.MaxAge; kept > 0 {
		fmt.Fprintf(tw, " The first one expires on %s.", info.State.FirstTime.Add(kept).UTC().Format(time.DateOnly))
	}
	fmt.Fprintln(tw)
	if c.full() {
		fmt.Fprint(tw, noRoom)
	}
	return tw.Flush()
}

// FailedBatch describes one batch, in the DLQ or not.
func (c *CLI) FailedBatch(ctx context.Context, out io.Writer, number uint64) error {
	fmt.Fprintf(out, "Using NATS at %s.\n\n", c.nats.Address())
	failed, err := c.failures(ctx, 1)
	if err != nil {
		return err
	}
	f, inDLQ := failed[number]
	batches, err := c.load(ctx, []ref{{number: number, dlq: f.dlq}})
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
	row(tw, "Batch", numberText(number))
	row(tw, "Project", orUnknown(b.projectID))
	when := "unknown, since NATS keeps a batch for 30 days"
	if !accepted.IsZero() {
		when = accepted.UTC().Format(time.DateTime) + " UTC"
	}
	row(tw, "Accepted", when)
	if inDLQ {
		row(tw, "Failed", f.at.UTC().Format(time.DateTime)+" UTC")
		row(tw, "Tries", orUnknown(f.tries))
		row(tw, "Reason", f.reason)
	} else {
		row(tw, "Failed", "it isn't in the DLQ")
	}
	if b.broken != "" {
		row(tw, "Content", b.broken)
	}
	if len(b.events) > 0 {
		row(tw)
		row(tw, "Event", "Name", "Time (UTC)")
	}
	for _, e := range b.events {
		row(tw, printable(e.GetEventId()), printable(e.GetKind()), e.GetOccurTime().AsTime().UTC().Format("2006-01-02 15:04:05.000"))
	}
	return tw.Flush()
}

func noBatch(number uint64) error {
	return fmt.Errorf("NATS has no batch %d. It keeps each for 30 days", number)
}

func orUnknown(s string) string {
	if s == "" {
		return "?"
	}
	return s
}
