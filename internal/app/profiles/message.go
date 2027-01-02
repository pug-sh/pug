package profiles

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"buf.build/go/protovalidate"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/dlq"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	workerprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/workers/profiles/v1"
)

// inProject is anything with an id that only its project knows: a person, their profile, an
// anonymous id or a device.
type inProject struct{ projectID, id string }

type ref struct {
	number uint64 // place in the profiles stream, or 0 if the DLQ's copy doesn't say
	place  uint64 // place in the DLQ, or 0 if it isn't there
	size   int
	person inProject // whom it is about, so that two of one person never go at once
}

// message is one that a profile worker takes: one of identify, upsert and alias.
type message struct {
	ref
	kind     string
	data     []byte
	since    uint64    // the number that what it says dates from: that of the identify it repeats, or its own
	accepted time.Time // when NATS took it, if findAccepted found out
	asked    bool
	identify *sdkprofilesv1.ProfileIdentifyMessage
	upsert   *workerprofilesv1.ProfileUpsertMessage
	alias    *workerprofilesv1.ProfileAliasMessage
	broken   string // why nothing can be done with it, or empty
	verdict
}

func newMessage(r ref, msg *jetstream.RawStreamMsg) *message {
	r.size = len(msg.Data)
	m := &message{ref: r, data: msg.Data, since: r.number}
	if n, err := strconv.ParseUint(msg.Header.Get(restoredFrom), 10, 64); err == nil {
		m.since = n
	}
	if r.place == 0 {
		m.accepted = msg.Time
	}
	subject := strings.TrimPrefix(msg.Subject, "dlq.")
	m.kind = dlq.Printable(strings.TrimPrefix(subject, "profiles."))
	var content proto.Message
	switch subject {
	case natsworker.ProfileIdentifySubject:
		m.identify = &sdkprofilesv1.ProfileIdentifyMessage{}
		content = m.identify
	case natsworker.ProfileUpsertSubject:
		m.upsert = &workerprofilesv1.ProfileUpsertMessage{}
		content = m.upsert
	case natsworker.ProfileAliasSubject:
		m.alias = &workerprofilesv1.ProfileAliasMessage{}
		content = m.alias
	default:
		m.broken = "no profile worker takes these"
		return m
	}
	if err := proto.Unmarshal(msg.Data, content); err != nil {
		m.broken = "can't be read: " + dlq.OneLine(err.Error())
		return m
	}
	switch {
	case m.identify != nil:
		m.person = inProject{m.identify.GetProjectId(), m.identify.GetExternalId()}
	case m.alias != nil:
		m.person = inProject{m.alias.GetProjectId(), m.alias.GetExternalId()}
	case m.upsert.GetExternalId() != "":
		m.person = inProject{m.upsert.GetProjectId(), m.upsert.GetExternalId()}
	default: // an anonymous id that is gone, now that its person is known
		m.person = inProject{m.upsert.GetProjectId(), m.upsert.GetProfileId()}
	}
	if err := protovalidate.Validate(content); err != nil {
		m.broken = dlq.OneLine(err.Error())
	}
	return m
}

func fromDLQ(msg *jetstream.RawStreamMsg) *message {
	return newMessage(ref{number: dlq.Number(msg), place: msg.Sequence}, msg)
}

func (m *message) inProject(id string) inProject { return inProject{m.person.projectID, id} }

// anonymousID is the one that m says something about, or empty.
func (m *message) anonymousID() string {
	switch {
	case m.alias != nil:
		return m.alias.GetAliasId()
	case m.upsert.GetIsDeleted():
		return m.upsert.GetProfileId()
	}
	return m.identify.GetAnonymousId()
}

// profileID is empty for an identify, which doesn't know it.
func (m *message) profileID() string {
	if m.alias != nil {
		return m.alias.GetProfileId()
	}
	return m.upsert.GetProfileId()
}

func (m *message) traits() []string {
	fields := m.identify.GetTraits().GetFields()
	if m.upsert != nil {
		fields = m.upsert.GetProperties().GetFields()
	}
	return slices.Sorted(maps.Keys(fields))
}

// load returns nil for a message that NATS no longer has.
func (c *CLI) load(ctx context.Context, refs []ref) ([]*message, error) {
	messages := make([]*message, len(refs))
	err := dlq.Together(ctx, len(refs), func(ctx context.Context, i int) error {
		stream, seq := c.Accepted, refs[i].number
		if refs[i].place != 0 {
			stream, seq = c.DLQ, refs[i].place
		}
		msg, err := stream.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get message %s from NATS: %w", dlq.NumberText(refs[i].number), err)
		}
		messages[i] = newMessage(refs[i], msg)
		return nil
	})
	return messages, err
}

// findAccepted asks the profiles stream when m was accepted, which the DLQ's copy doesn't say.
func (c *CLI) findAccepted(ctx context.Context, m *message) error {
	if !m.accepted.IsZero() || m.asked || m.number == 0 {
		return nil
	}
	m.asked = true
	msg, err := c.Accepted.GetMsg(ctx, m.number)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("ask NATS when message %d was accepted: %w", m.number, err)
	}
	// The number is another message's if the stream was made anew since.
	if bytes.Equal(msg.Data, m.data) {
		m.accepted = msg.Time
	}
	return nil
}
