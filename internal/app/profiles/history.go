package profiles

import (
	"context"
	"hash/maphash"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/dlq"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
)

// history is what came after the failed messages. Only the profiles stream can tell, since neither
// database says when a trait was set. It remembers only what the failed messages set too, and
// hashes of that, so that even a full DLQ fits in memory.
type history struct {
	seed      maphash.Seed
	last      map[uint64]use // by the hash of a thing
	originals map[original]bool
	first     uint64 // the first number it read, since NATS no longer has those before
	next      uint64 // the first number it hasn't read, or 0 if it has nothing to read for
}

// thing is what an identify sets: a trait, or whose an anonymous id or a device is. The person is
// one too, since an identify can say no more than that they exist.
type thing struct {
	kind string
	inProject
	trait string
}

type use struct{ number, person uint64 }

// original is a failed message as the profiles stream has it, which is true once it was seen there.
type original struct{ number, content uint64 }

func newHistory() *history {
	return &history{
		seed:      maphash.MakeSeed(),
		last:      map[uint64]use{},
		originals: map[original]bool{},
	}
}

func personThing(who inProject) thing             { return thing{"person", who, ""} }
func traitThing(who inProject, name string) thing { return thing{"trait", who, name} }
func anonymousThing(id inProject) thing           { return thing{"anonymous id", id, ""} }
func deviceThing(id inProject) thing              { return thing{"device", id, ""} }

func (h *history) hash(t thing) uint64 { return maphash.Comparable(h.seed, t) }

func (h *history) original(number uint64, data []byte) original {
	return original{number, maphash.Bytes(h.seed, data)}
}

// watch makes the history look out for what m sets. An upsert needs none of this, since a restore
// sends the person as they are.
func (h *history) watch(m *message) {
	if m.number == 0 || m.broken != "" || m.upsert != nil {
		return
	}
	h.originals[h.original(m.number, m.data)] = false
	from := m.since
	if m.alias != nil {
		from = 1 // the identify that used the id last can be older than the alias
	}
	if h.next == 0 || from < h.next {
		h.next = from
	}
	things := []thing{anonymousThing(inProject{m.person.projectID, m.alias.GetAliasId()})}
	if m.identify != nil {
		things = thingsOf(m.identify)
	}
	for _, t := range things {
		h.last[h.hash(t)] = use{}
	}
}

func thingsOf(id *sdkprofilesv1.ProfileIdentifyMessage) []thing {
	who := inProject{id.GetProjectId(), id.GetExternalId()}
	things := []thing{personThing(who)}
	for name := range id.GetTraits().GetFields() {
		things = append(things, traitThing(who, name))
	}
	if a := id.GetAnonymousId(); a != "" {
		things = append(things, anonymousThing(inProject{who.projectID, a}))
	}
	if d := id.GetDeviceId(); d != "" {
		things = append(things, deviceThing(inProject{who.projectID, d}))
	}
	return things
}

// catchUp reads what was accepted since the last time.
func (h *history) catchUp(ctx context.Context, q *dlq.Queue, p *dlq.Progress) error {
	if h.next == 0 {
		return nil
	}
	info, err := dlq.LookUp(ctx, q.Accepted)
	if err != nil {
		return err
	}
	first, last := h.next, info.State.LastSeq
	if last < first {
		return nil
	}
	for msg, err := range dlq.Read(ctx, q.Accepted, jetstream.OrderedConsumerConfig{
		DeliverPolicy:  jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:    first,
		FilterSubjects: []string{natsworker.ProfileIdentifySubject, natsworker.ProfileAliasSubject},
	}, last) {
		if err != nil {
			return err
		}
		h.add(msg)
		p.Say("Reading what came later: %d%% done.\n", 100*(msg.Sequence-first)/(last-first+1))
	}
	h.next = last + 1
	return nil
}

func (h *history) add(msg *jetstream.RawStreamMsg) {
	if h.first == 0 {
		h.first = msg.Sequence
	}
	o := h.original(msg.Sequence, msg.Data)
	if _, ok := h.originals[o]; ok {
		h.originals[o] = true
	}
	if msg.Subject != natsworker.ProfileIdentifySubject || msg.Header.Get(restoredFrom) != "" {
		return
	}
	var id sdkprofilesv1.ProfileIdentifyMessage
	if err := proto.Unmarshal(msg.Data, &id); err != nil {
		return // The worker couldn't read it either, so it set nothing.
	}
	u := use{msg.Sequence, h.hash(personThing(inProject{id.GetProjectId(), id.GetExternalId()}))}
	for _, t := range thingsOf(&id) {
		key := h.hash(t)
		if _, ok := h.last[key]; ok {
			h.last[key] = u
		}
	}
}

// has says whether the profiles stream still has everything that came after what m says. An alias
// only repeats what an identify said, so the last one that used its id has to be there.
func (h *history) has(m *message) bool {
	if m.alias != nil {
		return h.last[h.hash(anonymousThing(m.inProject(m.alias.GetAliasId())))].number != 0
	}
	return m.since >= h.first && h.originals[h.original(m.number, m.data)]
}

// setAfter says whether t was set again after m.
func (h *history) setAfter(m *message, t thing) bool {
	return m.since != 0 && h.last[h.hash(t)].number > m.since
}

// takenFrom says whether somebody else than who was the last to use an anonymous id.
func (h *history) takenFrom(who, id inProject) bool {
	u := h.last[h.hash(anonymousThing(id))]
	return u.number != 0 && u.person != h.hash(personThing(who))
}
