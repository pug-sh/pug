package events

import (
	"context"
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
	width := max(len("Batch"), len(numberText(c.accepted.CachedInfo().State.LastSeq)))
	const row = "%-*s  %-19s  %-20s  %6v  %5s  %s\n"
	fmt.Fprintf(out, row, width, "Batch", "Failed (UTC)", "Project", "Events", "Tries", "Reason")
	batches, events := 0, 0
	for msg, err := range read(ctx, c.dlq, jetstream.OrderedConsumerConfig{}, info.State.LastSeq) {
		if err != nil {
			return err
		}
		b := fromDLQ(msg)
		batches++
		events += len(b.events)
		fmt.Fprintf(out, row, width, numberText(b.number), msg.Time.UTC().Format(time.DateTime), b.projectID, len(b.events),
			orUnknown(msg.Header.Get("delivery_count")), short(oneLine(msg.Header.Get("error_reason"))))
	}
	fmt.Fprintf(out, "\n%s, %s.", batchCount(batches), eventCount(events))
	if kept := info.Config.MaxAge; kept > 0 {
		fmt.Fprintf(out, " The first one expires on %s.", info.State.FirstTime.Add(kept).UTC().Format(time.DateOnly))
	}
	end := "\n"
	if c.full() {
		end += noRoom
	}
	_, err := fmt.Fprint(out, end)
	return err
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
	fmt.Fprintf(tw, "Batch\t%d\n", number)
	fmt.Fprintf(tw, "Project\t%s\n", orUnknown(b.projectID))
	when := "unknown, since NATS keeps a batch for 30 days"
	if !accepted.IsZero() {
		when = accepted.UTC().Format(time.DateTime) + " UTC"
	}
	fmt.Fprintf(tw, "Accepted\t%s\n", when)
	if inDLQ {
		fmt.Fprintf(tw, "Failed\t%s UTC\n", f.at.UTC().Format(time.DateTime))
		fmt.Fprintf(tw, "Tries\t%s\n", orUnknown(f.tries))
		fmt.Fprintf(tw, "Reason\t%s\n", f.reason)
	} else {
		fmt.Fprint(tw, "Failed\tit isn't in the DLQ\n")
	}
	if b.broken != "" {
		fmt.Fprintf(tw, "Content\t%s\n", b.broken)
	}
	if len(b.events) > 0 {
		fmt.Fprint(tw, "\nEvent\tName\tTime (UTC)\n")
	}
	for _, e := range b.events {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", printable(e.GetEventId()), printable(e.GetKind()),
			e.GetOccurTime().AsTime().UTC().Format("2006-01-02 15:04:05.000"))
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
