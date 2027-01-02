package profiles

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/pug-sh/pug/internal/app/dlq"
)

const noRoom = "The DLQ is full, so it may lack some failed messages. The workers log the number of each, as\n" +
	"stream_sequence beside `DLQ publish failed`. `pug profiles restore <number>` restores those too.\n"

// Failed lists the messages in the DLQ.
func (c *CLI) Failed(ctx context.Context, out io.Writer) error {
	fmt.Fprintf(out, "Using NATS at %s.\n\n", c.NATS.Address())
	info := c.DLQ.CachedInfo()
	if info.State.Msgs == 0 {
		_, err := fmt.Fprintln(out, "The DLQ is empty.")
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	dlq.Row(tw, "Message", "Failed (UTC)", "Project", "Kind", "Tries", "Reason")
	messages := 0
	for msg, err := range dlq.Read(ctx, c.DLQ, jetstream.OrderedConsumerConfig{}, info.State.LastSeq) {
		if err != nil {
			return errors.Join(err, tw.Flush())
		}
		m := fromDLQ(msg)
		messages++
		dlq.Row(tw, dlq.NumberText(m.number), msg.Time.UTC().Format(time.DateTime), m.project(), m.kind,
			dlq.OrUnknown(msg.Header.Get("delivery_count")), dlq.Short(dlq.Reason(msg)))
	}
	fmt.Fprintf(tw, "\n%s.", messageCount(messages))
	if kept := info.Config.MaxAge; kept > 0 {
		fmt.Fprintf(tw, " The first one expires on %s.", info.State.FirstTime.Add(kept).UTC().Format(time.DateOnly))
	}
	fmt.Fprintln(tw)
	if c.Full() {
		fmt.Fprint(tw, noRoom)
	}
	return tw.Flush()
}

// FailedMessage describes one message, in the DLQ or not.
func (c *CLI) FailedMessage(ctx context.Context, out io.Writer, number uint64) error {
	fmt.Fprintf(out, "Using NATS at %s.\n\n", c.NATS.Address())
	failed, err := c.Failures(ctx, 1)
	if err != nil {
		return err
	}
	f, inDLQ := failed[number]
	messages, err := c.load(ctx, []ref{{number: number, place: f.Place}})
	if err != nil {
		return err
	}
	m := messages[0]
	if m == nil {
		return noMessage(number)
	}
	if err := c.findAccepted(ctx, m); err != nil {
		return err
	}

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	dlq.Row(tw, "Message", dlq.NumberText(number))
	dlq.Row(tw, "Kind", m.kind)
	dlq.Row(tw, "Project", dlq.OrUnknown(m.project()))
	when := "unknown, since NATS keeps a message for 30 days"
	if !m.accepted.IsZero() {
		when = m.accepted.UTC().Format(time.DateTime) + " UTC"
	}
	dlq.Row(tw, "Accepted", when)
	if inDLQ {
		dlq.Row(tw, "Failed", f.At.UTC().Format(time.DateTime)+" UTC")
		dlq.Row(tw, "Tries", dlq.OrUnknown(f.Tries))
		dlq.Row(tw, "Reason", f.Reason)
	} else {
		dlq.Row(tw, "Failed", "it isn't in the DLQ")
	}
	if m.broken != "" {
		dlq.Row(tw, "Content", m.broken)
	}
	if names := m.traits(); len(names) > 0 {
		dlq.Row(tw, "Traits", dlq.Printable(strings.Join(names, ", ")))
	}
	var links []string
	if m.identify.GetAnonymousId() != "" {
		links = append(links, "an anonymous id")
	}
	if m.identify.GetDeviceId() != "" {
		links = append(links, "a device")
	}
	if len(links) > 0 {
		dlq.Row(tw, "Links", strings.Join(links, " and "))
	}
	return tw.Flush()
}

func (m *message) project() string { return dlq.Printable(m.person.projectID) }

func messageCount(n int) string { return dlq.Count(n, "message", "messages") }

func noMessage(number uint64) error {
	return fmt.Errorf("NATS has no message %d. It keeps each for 30 days", number)
}
