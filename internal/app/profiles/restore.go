package profiles

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/pug-sh/pug/internal/app/dlq"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
)

const (
	// If none of so many arrives, the cause isn't fixed.
	firstGroup = 10
	// The workers take 100 at once, so live changes hardly wait.
	groupMessages = 250
	groupBytes    = 4 << 20
	// A change that comes in meanwhile can undo what was sent of a person.
	upsertTries = 3
)

// restoredFrom is the header that says which identify a restore sent again. What that sets is older
// than its place in the stream.
const restoredFrom = "restored_from"

// The identify worker comes first, since it makes work for the other two.
var workers = []struct {
	dlq.Worker
	subject string
}{
	{dlq.Worker{Name: "identify", Consumer: natsworker.ProfileIdentifyConsumer, Store: "Postgres", One: "message", Many: "messages"}, natsworker.ProfileIdentifySubject},
	{dlq.Worker{Name: "upsert", Consumer: natsworker.ProfileUpsertConsumer, Store: "ClickHouse", One: "message", Many: "messages"}, natsworker.ProfileUpsertSubject},
	{dlq.Worker{Name: "alias", Consumer: natsworker.ProfileAliasConsumer, Store: "ClickHouse", One: "message", Many: "messages"}, natsworker.ProfileAliasSubject},
}

// RestoreOptions says which messages a restore looks at: the numbered ones, or every one in the DLQ.
type RestoreOptions struct {
	Messages []uint64
	DryRun   bool
}

type restore struct {
	*CLI
	*dlq.Progress
	RestoreOptions
	history *history
	last    uint64 // the last message accepted before asOf
	asOf    time.Time

	dlqRead uint64           // the place in the DLQ up to which it was read
	failed  map[part]failure // what came into the DLQ since
	tries   map[part]int     // of what was sent
}

type failure struct {
	number uint64
	reason string
}

// Restore returns an error if something that should be stored isn't in the end. It can be stopped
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
		history:        newHistory(),
		failed:         map[part]failure{},
		tries:          map[part]int{},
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
		// Again, since a restore that was stopped can have left messages on their way.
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

func (r *restore) catchUp(ctx context.Context) error {
	info, err := dlq.LookUp(ctx, r.Accepted)
	if err != nil {
		return err
	}
	r.last, r.asOf = info.State.LastSeq, time.Now()
	return r.await(ctx)
}

// await returns once the workers are done with everything accepted so far. Each takes one subject,
// so the last message of that is the last it can be done with.
func (r *restore) await(ctx context.Context) error {
	for _, w := range workers {
		msg, err := r.Accepted.GetLastMsgForSubject(ctx, w.subject)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("ask NATS for the last message for the %s worker: %w", w.Name, err)
		}
		if err := r.Await(ctx, r.Progress, w.Worker, msg.Sequence); err != nil {
			return err
		}
	}
	return nil
}

type plan struct {
	send  []ref    // messages to store
	done  []uint64 // places in the DLQ of messages that need nothing more
	stuck []uint64 // numbers of messages in the DLQ that can't be stored
	unfit bool     // a message, in the DLQ or not, can't be stored

	expired []uint64 // numbers of messages that NATS dropped meanwhile
	revived []string // erasures whose person is there again
}

func (r *restore) survey(ctx context.Context) (plan, error) {
	r.Print("The workers are done with everything accepted before %s UTC.\n\n", r.asOf.UTC().Format(time.TimeOnly))
	refs, err := r.gather(ctx)
	if err != nil {
		return plan{}, err
	}
	if len(refs) == 0 {
		r.Print("The DLQ is empty.\n")
		return plan{}, nil
	}
	var p plan
	total := map[outcome]int{}
	tw := tabwriter.NewWriter(r.Out, 0, 0, 2, ' ', 0)
	dlq.Row(tw, "Message", "Project", "Kind", "Result", "Why")
	for left := refs; len(left) > 0; {
		n := groupLen(left)
		messages, expired, err := r.loadAll(ctx, left[:n])
		if err != nil {
			return plan{}, errors.Join(err, tw.Flush())
		}
		p.expired = append(p.expired, expired...)
		if err := r.judge(ctx, messages); err != nil {
			return plan{}, errors.Join(err, tw.Flush())
		}
		left = left[n:]
		for _, m := range messages {
			total[m.outcome]++
			p.revived = union(p.revived, m.revived)
			switch m.outcome {
			case toStore:
				p.send = append(p.send, m.ref)
			case cantStore:
				p.unfit = true
				if m.place != 0 {
					p.stuck = append(p.stuck, m.number)
				}
			case stored, leftOut:
				if m.place != 0 {
					p.done = append(p.done, m.place)
				}
			}
			dlq.Row(tw, dlq.NumberText(m.number), m.project(), m.kind, string(m.outcome), dlq.Short(m.why))
		}
		r.Say("%s looked up so far.\n", messageCount(len(refs)-len(left)))
	}
	dlq.Row(tw)
	if err := tw.Flush(); err != nil {
		return plan{}, err
	}
	r.Print("%s: %s to store, %s stored already, %s left out, %s can't be stored.\n",
		messageCount(total[toStore]+total[stored]+total[leftOut]+total[cantStore]),
		dlq.Num(total[toStore]), dlq.Num(total[stored]), dlq.Num(total[leftOut]), dlq.Num(total[cantStore]))
	if len(r.Messages) == 0 && r.Full() {
		r.Print(noRoom)
	}
	return p, nil
}

// gather finds the messages to look at, and has the history watch out for what they set.
func (r *restore) gather(ctx context.Context) ([]ref, error) {
	info, err := dlq.LookUp(ctx, r.DLQ)
	if err != nil {
		return nil, err
	}
	r.dlqRead = info.State.LastSeq
	var refs []ref
	add := func(m *message) {
		r.history.watch(m)
		refs = append(refs, m.ref)
	}
	if len(r.Messages) > 0 {
		err = r.eachNumbered(ctx, add)
		return refs, err
	}
	for msg, err := range dlq.Read(ctx, r.DLQ, jetstream.OrderedConsumerConfig{}, r.dlqRead) {
		if err != nil {
			return nil, err
		}
		add(fromDLQ(msg))
	}
	slices.SortStableFunc(refs, func(a, b ref) int { return cmp.Compare(a.number, b.number) })
	return refs, nil
}

func (r *restore) eachNumbered(ctx context.Context, fn func(*message)) error {
	failed, err := r.Failures(ctx, 1)
	if err != nil {
		return err
	}
	numbers := slices.Compact(slices.Sorted(slices.Values(r.Messages)))
	for chunk := range slices.Chunk(numbers, dlq.AtOnce) {
		refs := make([]ref, len(chunk))
		for i, n := range chunk {
			refs[i] = ref{number: n, place: failed[n].Place}
		}
		messages, err := r.load(ctx, refs)
		if err != nil {
			return err
		}
		for i, m := range messages {
			// The workers may not be done with one that came later.
			if m == nil || m.place == 0 && m.number > r.last {
				return noMessage(refs[i].number)
			}
			fn(m)
		}
	}
	return nil
}

// loadAll also has the numbers of the messages that NATS dropped by now, 30 days after they came.
func (r *restore) loadAll(ctx context.Context, refs []ref) (messages []*message, expired []uint64, err error) {
	if messages, err = r.load(ctx, refs); err != nil {
		return nil, nil, err
	}
	for i, m := range messages {
		if m == nil {
			expired = append(expired, refs[i].number)
		}
	}
	return slices.DeleteFunc(messages, func(m *message) bool { return m == nil }), expired, nil
}

// inTurns puts the first message of each person first, then the second of each, and so on. So
// somebody whose changes all fail holds nobody else up.
func inTurns(refs []ref) []ref {
	seen, turn := map[inProject]int{}, map[ref]int{}
	for _, r := range refs {
		turn[r] = seen[r.person]
		seen[r.person]++
	}
	slices.SortStableFunc(refs, func(a, b ref) int { return cmp.Compare(turn[a], turn[b]) })
	// The first group is from all over, so ten people who always fail don't end the run.
	if n := len(seen); n > firstGroup {
		for i := range firstGroup {
			j := i * (n - 1) / (firstGroup - 1)
			refs[i], refs[j] = refs[j], refs[i]
		}
	}
	return refs
}

func groupLen(refs []ref) int {
	n, size := 0, 0
	for n < min(len(refs), groupMessages) && (n == 0 || size+refs[n].size <= groupBytes) {
		size += refs[n].size
		n++
	}
	return n
}

// result is what came of a restore, or of a part of it.
type result struct {
	stored  int      // messages that are stored now
	removed int      // messages that left the DLQ
	again   int      // messages that failed again
	failed  []uint64 // the new ones in the DLQ in place of those
	reasons []string // why
	lost    []uint64 // messages of which neither the databases nor the DLQ got all
	stuck   []uint64 // messages in the DLQ that can't be stored
	expired []uint64 // messages that NATS dropped before they could be sent
	revived []string // erasures whose person is there again
}

func (r *result) add(more result) {
	r.stored += more.stored
	r.removed += more.removed
	r.again += more.again
	r.failed = union(r.failed, more.failed)
	r.reasons = union(r.reasons, more.reasons)
	r.lost = append(r.lost, more.lost...)
	r.stuck = append(r.stuck, more.stuck...)
	r.expired = append(r.expired, more.expired...)
	r.revived = union(r.revived, more.revived)
}

func union[T comparable](all, more []T) []T {
	for _, v := range more {
		if !slices.Contains(all, v) {
			all = append(all, v)
		}
	}
	return all
}

func (r *restore) carryOut(ctx context.Context, p plan) error {
	if len(p.send)+len(p.done)+len(p.stuck) > 0 {
		r.Print("\n")
	}
	if err := r.Remove(ctx, p.done); err != nil {
		return err
	}
	total := result{removed: len(p.done), stuck: p.stuck, expired: p.expired, revived: p.revived}
	left := inTurns(p.send)
	for len(left) > 0 {
		n := groupLen(left)
		if total.stored == 0 {
			n = min(n, firstGroup)
		}
		got, err := r.sendGroup(ctx, left[:n])
		total.add(got)
		if err != nil {
			r.report(total, 0)
			return err
		}
		left = left[n:]
		if total.stored == 0 && got.again+len(got.lost) > 0 {
			break
		}
		r.Say("%s of %s are done.\n", dlq.Num(len(p.send)-len(left)), messageCount(len(p.send)))
	}
	r.report(total, len(left))
	if p.unfit || total.again+len(total.lost)+len(total.stuck)+len(total.expired) > 0 {
		return errors.New("not every message could be stored")
	}
	if len(total.revived) > 0 {
		return errors.New("somebody is there again whose erasure was asked for")
	}
	return nil
}

func (r *restore) report(got result, notSent int) {
	if got.stored > 0 {
		r.Print("%s stored now.\n", dlq.Count(got.stored, "message is", "messages are"))
	}
	if got.again > 0 {
		r.Print("The workers gave up on %s again, in the DLQ as %s now:\n", messageCount(got.again), dlq.NumberList(got.failed))
		const most = 5
		for _, reason := range got.reasons[:min(most, len(got.reasons))] {
			r.Print("  %s\n", dlq.Short(reason))
		}
		if more := len(got.reasons) - most; more > 0 {
			r.Print("  and %s more\n", dlq.Num(more))
		}
	}
	if n := len(got.lost); n > 0 {
		r.Print("%s arrived neither in the databases nor in the DLQ: %s.\n"+
			"Either these settings name other databases than the workers', or the DLQ is full and the\n"+
			"workers' log says why they gave up.\n", messageCount(n), dlq.NumberList(got.lost))
	}
	if n := len(got.expired); n > 0 {
		r.Print("NATS dropped %s during the restore, since it keeps each for 30 days: %s.\n", messageCount(n), dlq.NumberList(got.expired))
	}
	if got.removed > 0 || len(got.stuck) > 0 {
		r.Print("%s removed from the DLQ.", messageCount(got.removed))
		switch n := len(got.stuck); {
		case n == 1:
			r.Print(" 1 stays, since it can't be stored: %s.", dlq.NumberList(got.stuck))
		case n > 1:
			r.Print(" %s stay, since they can't be stored: %s.", dlq.Num(n), dlq.NumberList(got.stuck))
		}
		r.Print("\n")
	}
	if n := len(got.revived); n > 0 {
		r.Print("%s missed somebody who was stored meanwhile: %s.\n"+
			"Ask for each again once it is completed.\n", dlq.Count(n, "erasure", "erasures"), strings.Join(got.revived, ", "))
	}
	if notSent > 0 {
		r.Print("%s not sent. ", dlq.Count(notSent, "other was", "others were"))
	}
	if got.again+len(got.lost) > 0 {
		r.Print("Fix the cause, then run this again.\n")
	}
}

// sendGroup sends until nothing more would help. An identify makes an upsert and an alias of its
// own, and one that is lost on the way is sent next.
func (r *restore) sendGroup(ctx context.Context, refs []ref) (result, error) {
	messages, expired, err := r.loadAll(ctx, refs)
	if err != nil {
		return result{}, err
	}
	for {
		if err := r.judge(ctx, messages); err != nil {
			return result{}, err
		}
		sent, err := r.send(ctx, messages)
		if err != nil {
			return result{}, fmt.Errorf("send messages to the workers: %w", err)
		}
		if sent == 0 {
			break
		}
		if err := r.await(ctx); err != nil {
			return result{}, err
		}
		if err := r.readFailures(ctx); err != nil {
			return result{}, err
		}
	}
	got, done := r.settle(messages)
	got.expired = expired
	if err := r.Remove(ctx, done); err != nil {
		got.removed = 0
		return got, err
	}
	return got, nil
}

// send sends the next parcel of each person, and returns how many those are. Never two of one
// person, since the workers take many at once and ClickHouse would keep the last to arrive.
func (r *restore) send(ctx context.Context, messages []*message) (int, error) {
	busy := map[inProject]bool{}
	var parcels []parcel
	for _, m := range messages {
		tries := 1
		if m.parcel.subject == natsworker.ProfileUpsertSubject {
			tries = upsertTries
		}
		if m.outcome != toStore || busy[m.person] || r.tries[m.parcel.part] >= tries || len(r.failures(m)) > 0 {
			continue
		}
		busy[m.person] = true
		r.tries[m.parcel.part]++
		parcels = append(parcels, m.parcel)
	}
	js := r.NATS.GetJetStream()
	return len(parcels), dlq.Together(ctx, len(parcels), func(ctx context.Context, i int) error {
		msg := nats.NewMsg(parcels[i].subject)
		msg.Data = parcels[i].data
		if n := parcels[i].number; n != 0 {
			msg.Header.Set(restoredFrom, strconv.FormatUint(n, 10))
		}
		_, err := js.PublishMsg(ctx, msg)
		return err
	})
}

// readFailures reads what came into the DLQ since it was last read.
func (r *restore) readFailures(ctx context.Context) error {
	info, err := dlq.LookUp(ctx, r.DLQ)
	if err != nil {
		return err
	}
	last := info.State.LastSeq
	if last == r.dlqRead {
		return nil
	}
	for msg, err := range dlq.Read(ctx, r.DLQ, jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:   r.dlqRead + 1,
	}, last) {
		if err != nil {
			return err
		}
		f := failure{dlq.Number(msg), dlq.Reason(msg)}
		switch m := fromDLQ(msg); {
		case m.alias != nil:
			r.failed[aliasPart(m.inProject(m.alias.GetAliasId()), m.alias.GetProfileId())] = f
		case m.upsert != nil:
			r.failed[upsertPart(m.inProject(m.upsert.GetProfileId()))] = f
		case m.identify != nil:
			r.failed[identifyPart(m.since)] = f
		}
	}
	r.dlqRead = last
	return nil
}

// failures has the new messages in the DLQ that hold everything the databases lack of m. It has
// none if something is in neither.
func (r *restore) failures(m *message) []failure {
	if f, ok := r.failed[identifyPart(m.since)]; ok && m.identify != nil {
		return []failure{f}
	}
	var all []failure
	for _, p := range m.missing {
		f, ok := r.failed[p]
		if !ok {
			return nil
		}
		all = append(all, f)
	}
	return all
}

// settle says what came of a group, after judge looked at it once more, and which places of the
// DLQ need nothing more.
func (r *restore) settle(messages []*message) (got result, done []uint64) {
	for _, m := range messages {
		got.revived = append(got.revived, m.revived...)
		switch m.outcome {
		case stored:
			got.stored++
		case leftOut:
		case cantStore:
			got.stuck = append(got.stuck, m.number)
			continue
		case toStore:
			failures := r.failures(m)
			if len(failures) == 0 {
				got.lost = append(got.lost, m.number)
				continue
			}
			got.again++
			for _, f := range failures {
				got.failed = union(got.failed, []uint64{f.number})
				got.reasons = union(got.reasons, []string{f.reason})
			}
		}
		if m.place == 0 {
			continue
		}
		done = append(done, m.place)
		if m.outcome != toStore {
			got.removed++
		}
	}
	return got, done
}
