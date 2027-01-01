package events

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/pug-sh/pug/internal/app/cron"
	coreevents "github.com/pug-sh/pug/internal/core/events"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
)

const (
	// If none of so many arrives, the cause isn't fixed.
	firstGroup = 10
	// As much as the worker stores in one go, so live events hardly wait.
	groupBatches = 250
	groupBytes   = 4 << 20

	askWorker = 250 * time.Millisecond
	retryLock = time.Second
	sayEvery  = 10 * time.Second
)

// RestoreOptions says which batches a restore looks at: the numbered ones, those accepted from
// Since to Until (now if zero), or with neither every one in the DLQ.
type RestoreOptions struct {
	Batches      []uint64
	Since, Until time.Time
	DryRun       bool
}

type restore struct {
	*CLI
	RestoreOptions
	out       io.Writer
	publisher *coreevents.Publisher
	last      uint64 // the last batch accepted before asOf
	asOf      time.Time
	said      time.Time // when it last said how far it is, or began
}

var errStopped = errors.New("stopped before the end. Run it again to go on")

// Restore returns an error if an event that should be stored isn't in the end. It can be stopped
// at any moment, since the next run finds what this one stored.
func (c *CLI) Restore(ctx context.Context, out io.Writer, opts RestoreOptions) (err error) {
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = errStopped
		}
	}()
	if err := c.openStores(ctx, out); err != nil {
		return err
	}
	r := &restore{
		CLI:            c,
		RestoreOptions: opts,
		out:            out,
		publisher:      coreevents.NewPublisher(c.nats.GetJetStream()),
		said:           time.Now(),
	}
	if r.DryRun {
		r.print("Dry run: nothing is sent or removed.\n")
	}
	if err := r.catchUp(ctx); err != nil {
		return err
	}
	if r.DryRun {
		_, err := r.survey(ctx)
		return err
	}
	return r.withLock(ctx, func(ctx context.Context) error {
		// Again, since a restore that was stopped can have left batches on their way.
		if err := r.catchUp(ctx); err != nil {
			return err
		}
		p, err := r.survey(ctx)
		if err != nil {
			return err
		}
		return r.carryOut(ctx, p)
	})
}

func (r *restore) print(format string, args ...any) {
	fmt.Fprintf(r.out, format, args...)
}

func (r *restore) say(format string, args ...any) {
	if time.Since(r.said) >= sayEvery {
		r.said = time.Now()
		r.print(format, args...)
	}
}

// withLock holds the lock of `pug cron erasure` while fn runs. An erasure then can't miss what
// is on its way to ClickHouse, and no other restore sends the same events.
func (r *restore) withLock(ctx context.Context, fn func(context.Context) error) error {
	for said := false; ; said = true {
		err := cron.WithLock(ctx, r.pg, cron.JobErasure, fn)
		if !errors.Is(err, cron.ErrLockHeld) {
			return err
		}
		if !said {
			r.print("Waiting for an erasure pass or another restore to end.\n")
		}
		if err := sleep(ctx, retryLock); err != nil {
			return err
		}
	}
}

// catchUp waits for every batch accepted so far. One still on its way would look like a missing
// one, and be stored twice.
func (r *restore) catchUp(ctx context.Context) error {
	info, err := lookUp(ctx, r.accepted)
	if err != nil {
		return err
	}
	r.last, r.asOf = info.State.LastSeq, time.Now()
	if info.State.Msgs == 0 {
		return nil
	}
	return r.await(ctx, r.last)
}

// await returns once the worker stored or gave up on every batch up to the one numbered last.
func (r *restore) await(ctx context.Context, last uint64) error {
	worker, err := r.accepted.Consumer(ctx, natsworker.EventsConsumer)
	if err != nil {
		return fmt.Errorf("look up the events worker: %w", err)
	}
	var done uint64
	moved := time.Now()
	for {
		info, err := worker.Info(ctx)
		if err != nil {
			return fmt.Errorf("ask how far the events worker is: %w", err)
		}
		at := info.AckFloor.Stream
		// The ack floor alone won't do: a batch whose worker was killed in its last try holds it
		// back until another one is acknowledged.
		if at >= last || info.Delivered.Stream >= last && info.NumAckPending == 0 {
			return nil
		}
		if at > done {
			done, moved = at, time.Now()
		}
		left := batchCount(int(min(last-at, info.NumPending+uint64(info.NumAckPending))))
		if time.Since(moved) >= r.patience {
			return fmt.Errorf("the events worker has finished no batch for %s, with %s left. Is it running, and is ClickHouse up? Run this again once it goes on",
				strings.TrimSuffix(r.patience.String(), "0s"), left)
		}
		r.say("Waiting for the worker, which has %s left.\n", left)
		if err := sleep(ctx, askWorker); err != nil {
			return err
		}
	}
}

type plan struct {
	send  []ref    // batches with an event to store
	done  []uint64 // places in the DLQ of batches that need nothing more
	stuck []uint64 // numbers of batches in the DLQ with an event that can't be stored
	unfit bool     // a batch, in the DLQ or not, has such an event
}

func (r *restore) survey(ctx context.Context) (plan, error) {
	r.print("The worker is done with everything accepted before %s UTC.\n\n", r.asOf.UTC().Format(time.TimeOnly))
	var p plan
	var batches int
	var total tally
	tw := tabwriter.NewWriter(r.out, 0, 0, 2, ' ', 0)
	listed := false
	seen := map[eventKey]uint64{}
	err := r.inGroups(ctx, func(group []*batch) error {
		if err := r.compare(ctx, group); err != nil {
			return err
		}
		batches += len(group)
		r.say("%s compared so far.\n", batchCount(batches))
		for _, b := range group {
			repeats := leaveRepeatsOut(seen, b)
			t := b.tally()
			for o, n := range t {
				total[o] += n
			}
			unfit := b.broken != "" || t[cantStore] > 0
			p.unfit = p.unfit || unfit
			if unfit && b.dlq != 0 {
				p.stuck = append(p.stuck, b.number)
			}
			if t[toStore] > 0 || repeats {
				p.send = append(p.send, b.ref)
			} else if b.dlq != 0 && !unfit {
				p.done = append(p.done, b.dlq)
			}
			if r.Since.IsZero() || t[toStore] > 0 || unfit {
				if !listed {
					listed = true
					row(tw, "Batch", "Project", "Events", "To store", "Stored already", "Left out", "Can't store", "Why")
				}
				row(tw, numberText(b.number), b.projectID, num(len(b.events)), num(t[toStore]), num(t[stored]),
					num(t[leftOut]), num(t[cantStore]), short(b.why()))
			}
		}
		return nil
	})
	if listed {
		row(tw)
	}
	if err := errors.Join(err, tw.Flush()); err != nil {
		return plan{}, err
	}
	if batches == 0 {
		if r.Since.IsZero() {
			r.print("The DLQ is empty.\n")
		} else {
			r.print("No batch was accepted in that time.\n")
		}
		return plan{}, nil
	}
	r.print("%s, %s: %s to store, %s stored already, %s left out, %s can't be stored.\n", batchCount(batches),
		eventCount(total[toStore]+total[stored]+total[leftOut]+total[cantStore]),
		num(total[toStore]), num(total[stored]), num(total[leftOut]), num(total[cantStore]))
	if total[stored] > 0 {
		r.print("An event counts once for each batch it is in, including retries and restores.\n" +
			"This looks only for missing events. `pug clickhouse repair-rollups` lists where charts count wrong.\n")
	}
	if len(r.Batches) == 0 && r.Since.IsZero() && r.full() {
		r.print(noRoom)
	}
	return p, nil
}

func (r *restore) inGroups(ctx context.Context, fn func([]*batch) error) error {
	var group []*batch
	size := 0
	err := r.each(ctx, func(b *batch) error {
		group = append(group, b)
		size += b.size
		if len(group) < groupBatches && size < groupBytes {
			return nil
		}
		full := group
		group, size = nil, 0
		return fn(full)
	})
	if err != nil || len(group) == 0 {
		return err
	}
	return fn(group)
}

// each hands fn only what the worker is done with: batches in the DLQ, and those accepted up to
// last.
func (r *restore) each(ctx context.Context, fn func(*batch) error) error {
	switch {
	case len(r.Batches) > 0:
		return r.eachNumbered(ctx, fn)
	case !r.Since.IsZero():
		return r.eachAccepted(ctx, fn)
	}
	info, err := lookUp(ctx, r.dlq)
	if err != nil {
		return err
	}
	for msg, err := range read(ctx, r.dlq, jetstream.OrderedConsumerConfig{}, info.State.LastSeq) {
		if err != nil {
			return err
		}
		if err := fn(fromDLQ(msg)); err != nil {
			return err
		}
	}
	return nil
}

func (r *restore) eachNumbered(ctx context.Context, fn func(*batch) error) error {
	failed, err := r.failures(ctx, 1)
	if err != nil {
		return err
	}
	numbers := slices.Compact(slices.Sorted(slices.Values(r.Batches)))
	for chunk := range slices.Chunk(numbers, atOnce) {
		refs := make([]ref, len(chunk))
		for i, n := range chunk {
			refs[i] = ref{number: n, dlq: failed[n].dlq}
		}
		batches, err := r.load(ctx, refs)
		if err != nil {
			return err
		}
		for i, b := range batches {
			if b == nil || b.dlq == 0 && b.number > r.last {
				return noBatch(refs[i].number)
			}
			if err := fn(b); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *restore) eachAccepted(ctx context.Context, fn func(*batch) error) error {
	info, err := lookUp(ctx, r.accepted)
	if err != nil {
		return err
	}
	if st := info.State; st.FirstSeq > 1 && r.Since.Before(st.FirstTime) {
		r.print("NATS no longer has what was accepted before %s UTC.\n\n", st.FirstTime.UTC().Format(time.DateTime))
	}
	failed, err := r.failures(ctx, 1)
	if err != nil {
		return err
	}
	for msg, err := range read(ctx, r.accepted, jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartTimePolicy,
		OptStartTime:  &r.Since,
	}, r.last) {
		if err != nil {
			return err
		}
		if !r.Until.IsZero() && msg.Time.After(r.Until) {
			return nil
		}
		b := newBatch(ref{number: msg.Sequence}, msg)
		if f, ok := failed[b.number]; ok && f.msgID == b.msgID {
			b.dlq = f.dlq
		}
		if err := fn(b); err != nil {
			return err
		}
	}
	return nil
}

// result is what came of sending batches. Each goes back as a new one, with only its missing
// events and a number of its own.
type result struct {
	stored  int      // events
	removed int      // batches that left the DLQ
	failed  []uint64 // new batches that the worker gave up on again, now in the DLQ
	reasons []string // why
	lost    []uint64 // new batches that are neither in ClickHouse nor in the DLQ
	expired []uint64 // old batches that NATS dropped before they could be sent
}

func (r *result) add(more result) {
	r.stored += more.stored
	r.removed += more.removed
	r.failed = append(r.failed, more.failed...)
	r.lost = append(r.lost, more.lost...)
	r.expired = append(r.expired, more.expired...)
	for _, reason := range more.reasons {
		r.addReason(reason)
	}
}

func (r *result) addReason(reason string) {
	if !slices.Contains(r.reasons, reason) {
		r.reasons = append(r.reasons, reason)
	}
}

func (r *restore) carryOut(ctx context.Context, p plan) error {
	if len(p.send)+len(p.done)+len(p.stuck) > 0 {
		r.print("\n")
	}
	if err := r.remove(ctx, p.done); err != nil {
		return err
	}
	total := result{removed: len(p.done)}
	left := p.send
	for len(left) > 0 {
		n := groupLen(left)
		if total.stored == 0 {
			n = min(n, firstGroup)
		}
		got, err := r.sendGroup(ctx, left[:n])
		total.add(got)
		if err != nil {
			r.report(total, p.stuck, 0)
			return err
		}
		left = left[n:]
		if got.stored == 0 && len(got.failed)+len(got.lost) > 0 {
			break
		}
		r.say("%s of %s are done.\n", num(len(p.send)-len(left)), batchCount(len(p.send)))
	}
	r.report(total, p.stuck, len(left))
	if p.unfit || len(total.failed)+len(total.lost)+len(total.expired) > 0 {
		return errors.New("not every event could be stored")
	}
	return nil
}

func (r *restore) report(got result, stuck []uint64, notSent int) {
	if got.stored > 0 {
		r.print("%s sent to the worker, and found in ClickHouse afterwards.\n", eventCount(got.stored))
	}
	if n := len(got.failed); n > 0 {
		r.print("The worker gave up on %s again, in the DLQ as %s now:\n", batchCount(n), numberList(got.failed))
		const most = 5
		for _, reason := range got.reasons[:min(most, len(got.reasons))] {
			r.print("  %s\n", short(reason))
		}
		if more := len(got.reasons) - most; more > 0 {
			r.print("  and %s more\n", num(more))
		}
	}
	if n := len(got.lost); n > 0 {
		r.print("%s arrived neither in ClickHouse nor in the DLQ: %s.\n"+
			"Either these settings name another ClickHouse than the worker's, or the DLQ is full and the\n"+
			"worker's log says why it gave up.\n", batchCount(n), numberList(got.lost))
	}
	if n := len(got.expired); n > 0 {
		r.print("NATS dropped %s during the restore, since it keeps each for 30 days: %s.\n", batchCount(n), numberList(got.expired))
	}
	if got.removed > 0 || len(stuck) > 0 {
		r.print("%s removed from the DLQ.", batchCount(got.removed))
		switch n := len(stuck); {
		case n == 1:
			r.print(" 1 stays, since not all of its events can be stored: %s.", numberList(stuck))
		case n > 1:
			r.print(" %s stay, since not all of their events can be stored: %s.", num(n), numberList(stuck))
		}
		r.print("\n")
	}
	if notSent > 0 {
		r.print("The other %s were not sent. ", num(notSent))
	}
	if len(got.failed)+len(got.lost) > 0 {
		r.print("Fix the cause, then run this again.\n")
	}
}

func groupLen(refs []ref) int {
	n, size := 0, 0
	for n < min(len(refs), groupBatches) && (n == 0 || size+refs[n].size <= groupBytes) {
		size += refs[n].size
		n++
	}
	return n
}

// sending is a new batch: the missing events of an old one.
type sending struct {
	number uint64
	items  []item
}

func (r *restore) sendGroup(ctx context.Context, refs []ref) (result, error) {
	batches, err := r.load(ctx, refs)
	if err != nil {
		return result{}, err
	}
	// NATS dropped what is nil since the survey, 30 days after it came.
	var expired []uint64
	for i, b := range batches {
		if b == nil {
			expired = append(expired, refs[i].number)
		}
	}
	batches = slices.DeleteFunc(batches, func(b *batch) bool { return b == nil })
	// Once more, since a customer can have sent some of them again since the survey.
	if err := r.compare(ctx, batches); err != nil {
		return result{}, err
	}
	dlq, err := lookUp(ctx, r.dlq)
	if err != nil {
		return result{}, err
	}
	sent, err := r.sendMissing(ctx, batches)
	if err != nil {
		return result{}, fmt.Errorf("send events to the worker: %w", err)
	}
	if len(sent) > 0 {
		last := slices.MaxFunc(sent, func(a, b sending) int { return cmp.Compare(a.number, b.number) })
		if err := r.await(ctx, last.number); err != nil {
			return result{}, err
		}
		if err := r.compare(ctx, batches); err != nil {
			return result{}, err
		}
	}
	failed, err := r.failures(ctx, dlq.State.LastSeq+1)
	if err != nil {
		return result{}, err
	}
	got, done := settle(batches, sent, failed)
	got.expired = expired
	if err := r.remove(ctx, done); err != nil {
		got.removed = 0
		return got, err
	}
	return got, nil
}

func (r *restore) sendMissing(ctx context.Context, batches []*batch) ([]sending, error) {
	seen := map[eventKey]uint64{}
	var sent []sending
	for _, b := range batches {
		leaveRepeatsOut(seen, b)
		var s sending
		for i, v := range b.verdicts {
			if v.outcome == toStore {
				s.items = append(s.items, item{b, i})
			}
		}
		if len(s.items) > 0 {
			sent = append(sent, s)
		}
	}
	err := together(ctx, len(sent), func(ctx context.Context, i int) error {
		events := make([]*eventsv1.Event, len(sent[i].items))
		for j, it := range sent[i].items {
			events[j] = it.event()
		}
		ack, err := r.publisher.Republish(ctx, sent[i].items[0].batch.projectID, events)
		if err != nil {
			return err
		}
		sent[i].number = ack.Sequence
		return nil
	})
	return sent, err
}

// settle says what came of sending a group, after compare looked at its batches again, and which
// places of the DLQ need nothing more. A batch keeps its place for an event that is neither
// stored nor left out, unless the DLQ has the event in a new batch.
func settle(batches []*batch, sent []sending, failed map[uint64]failure) (got result, done []uint64) {
	again := map[eventKey]bool{}
	for _, s := range sent {
		f, gaveUp := failed[s.number]
		lost := false
		for _, it := range s.items {
			switch it.verdict().outcome {
			case stored:
				got.stored++
			case toStore:
				lost = true
			case leftOut, cantStore:
			}
			if gaveUp {
				again[keyOf(it)] = true
			}
		}
		if gaveUp {
			got.failed = append(got.failed, s.number)
			got.addReason(f.reason)
		} else if lost {
			got.lost = append(got.lost, s.number)
		}
	}
	slices.Sort(got.failed)
	slices.Sort(got.lost)
	for _, b := range batches {
		stays, replaced := b.broken != "", false
		for i, v := range b.verdicts {
			switch v.outcome {
			case toStore:
				if again[keyOf(item{b, i})] {
					replaced = true
				} else {
					stays = true
				}
			case cantStore:
				stays = true
			case stored, leftOut:
			}
		}
		if b.dlq == 0 || stays {
			continue
		}
		done = append(done, b.dlq)
		if !replaced {
			got.removed++
		}
	}
	return got, done
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
