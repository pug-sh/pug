package events

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/pug-sh/pug/internal/app/dlq"
	coreevents "github.com/pug-sh/pug/internal/core/events"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
)

const (
	// If none of so many arrives, the cause isn't fixed.
	firstGroup = 10
	// As much as the worker stores in one go, so live events hardly wait.
	groupBatches = 250
	groupBytes   = 4 << 20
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
	*dlq.Progress
	RestoreOptions
	publisher *coreevents.Publisher
	last      uint64 // the last batch accepted before asOf
	asOf      time.Time
}

// Restore returns an error if an event that should be stored isn't in the end. It can be stopped
// at any moment, since the next run finds what this one stored.
func (c *CLI) Restore(ctx context.Context, out io.Writer, opts RestoreOptions) (err error) {
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = dlq.ErrStopped
		}
	}()
	if err := c.OpenStores(ctx, out); err != nil {
		return err
	}
	r := &restore{
		CLI:            c,
		Progress:       dlq.NewProgress(out),
		RestoreOptions: opts,
		publisher:      coreevents.NewPublisher(c.NATS.GetJetStream()),
	}
	if r.DryRun {
		r.Print("Dry run: nothing is sent or removed.\n")
	}
	if err := r.catchUp(ctx); err != nil {
		return err
	}
	if r.DryRun {
		_, err := r.survey(ctx)
		return err
	}
	return r.WithLock(ctx, r.Progress, func(ctx context.Context) error {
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

// catchUp waits for every batch accepted so far. One still on its way would look like a missing
// one, and be stored twice.
func (r *restore) catchUp(ctx context.Context) error {
	info, err := dlq.LookUp(ctx, r.Accepted)
	if err != nil {
		return err
	}
	r.last, r.asOf = info.State.LastSeq, time.Now()
	if info.State.Msgs == 0 {
		return nil
	}
	return r.Await(ctx, r.Progress, worker, r.last)
}

type plan struct {
	send  []ref    // batches with an event to store
	done  []uint64 // places in the DLQ of batches that need nothing more
	stuck []uint64 // numbers of batches in the DLQ with an event that can't be stored
	unfit bool     // a batch, in the DLQ or not, has such an event
}

func (r *restore) survey(ctx context.Context) (plan, error) {
	r.Print("The worker is done with everything accepted before %s UTC.\n\n", r.asOf.UTC().Format(time.TimeOnly))
	var p plan
	var batches int
	var total tally
	tw := tabwriter.NewWriter(r.Out, 0, 0, 2, ' ', 0)
	listed := false
	seen := map[eventKey]uint64{}
	err := r.inGroups(ctx, func(group []*batch) error {
		if err := r.compare(ctx, group); err != nil {
			return err
		}
		batches += len(group)
		r.Say("%s compared so far.\n", batchCount(batches))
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
					dlq.Row(tw, "Batch", "Project", "Events", "To store", "Stored already", "Left out", "Can't store", "Why")
				}
				dlq.Row(tw, dlq.NumberText(b.number), b.projectID, dlq.Num(len(b.events)), dlq.Num(t[toStore]), dlq.Num(t[stored]),
					dlq.Num(t[leftOut]), dlq.Num(t[cantStore]), dlq.Short(b.why()))
			}
		}
		return nil
	})
	if listed {
		dlq.Row(tw)
	}
	if err := errors.Join(err, tw.Flush()); err != nil {
		return plan{}, err
	}
	if batches == 0 {
		if r.Since.IsZero() {
			r.Print("The DLQ is empty.\n")
		} else {
			r.Print("No batch was accepted in that time.\n")
		}
		return plan{}, nil
	}
	r.Print("%s, %s: %s to store, %s stored already, %s left out, %s can't be stored.\n", batchCount(batches),
		eventCount(total[toStore]+total[stored]+total[leftOut]+total[cantStore]),
		dlq.Num(total[toStore]), dlq.Num(total[stored]), dlq.Num(total[leftOut]), dlq.Num(total[cantStore]))
	if total[stored] > 0 {
		r.Print("An event counts once for each batch it is in, including retries and restores.\n" +
			"This looks only for missing events. `pug clickhouse repair-rollups` lists where charts count wrong.\n")
	}
	if len(r.Batches) == 0 && r.Since.IsZero() && r.Full() {
		r.Print(noRoom)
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
	info, err := dlq.LookUp(ctx, r.DLQ)
	if err != nil {
		return err
	}
	for msg, err := range dlq.Read(ctx, r.DLQ, jetstream.OrderedConsumerConfig{}, info.State.LastSeq) {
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
	failed, err := r.Failures(ctx, 1)
	if err != nil {
		return err
	}
	numbers := slices.Compact(slices.Sorted(slices.Values(r.Batches)))
	for chunk := range slices.Chunk(numbers, dlq.AtOnce) {
		refs := make([]ref, len(chunk))
		for i, n := range chunk {
			refs[i] = ref{number: n, dlq: failed[n].Place}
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
	info, err := dlq.LookUp(ctx, r.Accepted)
	if err != nil {
		return err
	}
	if st := info.State; st.FirstSeq > 1 && r.Since.Before(st.FirstTime) {
		r.Print("NATS no longer has what was accepted before %s UTC.\n\n", st.FirstTime.UTC().Format(time.DateTime))
	}
	failed, err := r.Failures(ctx, 1)
	if err != nil {
		return err
	}
	for msg, err := range dlq.Read(ctx, r.Accepted, jetstream.OrderedConsumerConfig{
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
		if f, ok := failed[b.number]; ok && f.MsgID == b.msgID {
			b.dlq = f.Place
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
		r.Print("\n")
	}
	if err := r.Remove(ctx, p.done); err != nil {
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
		r.Say("%s of %s are done.\n", dlq.Num(len(p.send)-len(left)), batchCount(len(p.send)))
	}
	r.report(total, p.stuck, len(left))
	if p.unfit || len(total.failed)+len(total.lost)+len(total.expired) > 0 {
		return errors.New("not every event could be stored")
	}
	return nil
}

func (r *restore) report(got result, stuck []uint64, notSent int) {
	if got.stored > 0 {
		r.Print("%s sent to the worker, and found in ClickHouse afterwards.\n", eventCount(got.stored))
	}
	if n := len(got.failed); n > 0 {
		r.Print("The worker gave up on %s again, in the DLQ as %s now:\n", batchCount(n), dlq.NumberList(got.failed))
		const most = 5
		for _, reason := range got.reasons[:min(most, len(got.reasons))] {
			r.Print("  %s\n", dlq.Short(reason))
		}
		if more := len(got.reasons) - most; more > 0 {
			r.Print("  and %s more\n", dlq.Num(more))
		}
	}
	if n := len(got.lost); n > 0 {
		r.Print("%s arrived neither in ClickHouse nor in the DLQ: %s.\n"+
			"Either these settings name another ClickHouse than the worker's, or the DLQ is full and the\n"+
			"worker's log says why it gave up.\n", batchCount(n), dlq.NumberList(got.lost))
	}
	if n := len(got.expired); n > 0 {
		r.Print("NATS dropped %s during the restore, since it keeps each for 30 days: %s.\n", batchCount(n), dlq.NumberList(got.expired))
	}
	if got.removed > 0 || len(stuck) > 0 {
		r.Print("%s removed from the DLQ.", batchCount(got.removed))
		switch n := len(stuck); {
		case n == 1:
			r.Print(" 1 stays, since not all of its events can be stored: %s.", dlq.NumberList(stuck))
		case n > 1:
			r.Print(" %s stay, since not all of their events can be stored: %s.", dlq.Num(n), dlq.NumberList(stuck))
		}
		r.Print("\n")
	}
	if notSent > 0 {
		r.Print("The other %s were not sent. ", dlq.Num(notSent))
	}
	if len(got.failed)+len(got.lost) > 0 {
		r.Print("Fix the cause, then run this again.\n")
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
	before, err := dlq.LookUp(ctx, r.DLQ)
	if err != nil {
		return result{}, err
	}
	sent, err := r.sendMissing(ctx, batches)
	if err != nil {
		return result{}, fmt.Errorf("send events to the worker: %w", err)
	}
	if len(sent) > 0 {
		last := slices.MaxFunc(sent, func(a, b sending) int { return cmp.Compare(a.number, b.number) })
		if err := r.Await(ctx, r.Progress, worker, last.number); err != nil {
			return result{}, err
		}
		if err := r.compare(ctx, batches); err != nil {
			return result{}, err
		}
	}
	failed, err := r.Failures(ctx, before.State.LastSeq+1)
	if err != nil {
		return result{}, err
	}
	got, done := settle(batches, sent, failed)
	got.expired = expired
	if err := r.Remove(ctx, done); err != nil {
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
	err := dlq.Together(ctx, len(sent), func(ctx context.Context, i int) error {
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
func settle(batches []*batch, sent []sending, failed map[uint64]dlq.Failure) (got result, done []uint64) {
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
			got.addReason(f.Reason)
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
