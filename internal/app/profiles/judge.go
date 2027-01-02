package profiles

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"strings"

	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/pug-sh/pug/internal/app/dlq"
	identifyworker "github.com/pug-sh/pug/internal/app/workers/profiles/identify"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

type outcome string

const (
	toStore   outcome = "to store"
	stored    outcome = "stored already"
	leftOut   outcome = "left out"        // it must not be stored
	cantStore outcome = "can't be stored" // it should be, and can't
)

const (
	deletedSince  = "person deleted"
	tooManyTraits = "the person has more than 1 MB of traits, which NATS refuses"
	tooOld        = "NATS no longer knows what came later"
)

// headerRoom is for what tracing adds to a message, which counts towards its largest size.
const headerRoom = 512

// verdict is what to do with a message, as things are now.
type verdict struct {
	outcome outcome
	why     string
	missing []part   // what the databases lack of a message to store
	parcel  parcel   // what brings it
	revived []string // the erasures whose person is there again
}

// part is what one worker stores of a change. Both a message in the DLQ and what the databases
// lack can be told by it.
type part struct {
	subject string    // of the worker
	number  uint64    // of an identify, see message.since
	id      inProject // the profile of an upsert, or the anonymous id of an alias
	owner   string    // the profile of an alias
}

type parcel struct {
	part
	data []byte
}

func identifyPart(number uint64) part {
	return part{subject: natsworker.ProfileIdentifySubject, number: number}
}

func upsertPart(profile inProject) part {
	return part{subject: natsworker.ProfileUpsertSubject, id: profile}
}

func aliasPart(anonymous inProject, profileID string) part {
	return part{subject: natsworker.ProfileAliasSubject, id: anonymous, owner: profileID}
}

// judge gives each message a verdict. It asks the databases first, so that the profiles stream
// then explains all they have.
func (r *restore) judge(ctx context.Context, messages []*message) error {
	var open []*message
	for _, m := range messages {
		if m.broken != "" {
			m.verdict = verdict{outcome: cantStore, why: m.broken}
		} else {
			open = append(open, m)
		}
	}
	s, err := r.lookUp(ctx, open)
	if err != nil {
		return err
	}
	if err := r.history.catchUp(ctx, r.Queue, r.Progress); err != nil {
		return err
	}
	for _, m := range open {
		if m.verdict, err = r.verdictOn(ctx, m, s); err != nil {
			return fmt.Errorf("message %s: %w", dlq.NumberText(m.number), err)
		}
	}
	return nil
}

func (r *restore) verdictOn(ctx context.Context, m *message, s *state) (verdict, error) {
	deleted, known := s.projects[m.person.projectID]
	switch {
	case !known:
		return verdict{outcome: cantStore, why: "project not in Postgres"}, nil
	case deleted:
		return verdict{outcome: leftOut, why: "project deleted"}, nil
	case m.identify != nil:
		return r.judgeIdentify(ctx, m, s)
	case m.alias != nil:
		return r.judgeAlias(m, s), nil
	case m.upsert.GetIsDeleted():
		return judgeGone(m, s), nil
	}
	return r.judgeUpsert(ctx, m, s)
}

func (r *restore) judgeIdentify(ctx context.Context, m *message, s *state) (verdict, error) {
	if s.erased(m.person, m.accepted) {
		return verdict{outcome: leftOut, why: "person erased", revived: s.revived(m.person)}, nil
	}
	left, why := r.stillTrue(m, s)
	traits := left.GetTraits().AsMap()
	if len(traits) == 0 && left.GetAnonymousId() == "" && left.GetDeviceId() == "" && r.history.setAfter(m, personThing(m.person)) {
		return verdict{outcome: leftOut, why: "everything in it changed since"}, nil
	}
	missing := s.missing(m, left, traits)
	if len(missing) == 0 {
		return verdict{outcome: stored, why: why}, nil
	}

	p, exists := s.byExternalID[m.person]
	if !exists {
		p = dbread.Profile{ID: xid.New().String(), ProjectID: m.person.projectID, ExternalID: postgres.NewText(m.person.id)}
	}
	whole := map[string]any{}
	maps.Copy(whole, p.Properties)
	maps.Copy(whole, traits)
	p.Properties = whole
	v, err := r.sendPerson(ctx, p)
	if err != nil || v.outcome != toStore {
		return v, err
	}
	own := v.parcel.part
	v.why, v.missing = why, missing
	if missing[len(missing)-1] == own && (len(missing) == 1 || r.tries[identifyPart(m.since)] > 0) {
		return v, nil
	}
	if !r.history.has(m) {
		return verdict{outcome: cantStore, why: tooOld}, nil
	}
	v.parcel.part = identifyPart(m.since)
	v.parcel.data, err = proto.Marshal(left)
	return v, err
}

// missing is what the databases lack of an identify, of which left is still true. If that is the
// person's own upsert, it comes last.
func (s *state) missing(m *message, left *sdkprofilesv1.ProfileIdentifyMessage, traits map[string]any) []part {
	p, exists := s.byExternalID[m.person]
	d := s.devices[m.inProject(left.GetDeviceId())]
	if !exists || !hasAll(p.Properties, traits) || d.exists && d.owner != p.ID {
		return []part{identifyPart(m.since)}
	}
	var missing []part
	// An app can send the profile's id as the anonymous one, and then there is nothing to link.
	if a := m.inProject(left.GetAnonymousId()); a.id != "" && a.id != p.ID {
		if s.owners[a] != p.ID {
			missing = append(missing, aliasPart(a, p.ID))
		}
		if !s.copies[a].deleted {
			missing = append(missing, upsertPart(a))
		}
	}
	if !s.current(p) {
		missing = append(missing, upsertPart(inProject{p.ProjectID, p.ID}))
	}
	return missing
}

// stillTrue is an identify without what was set again since, and says what that was.
func (r *restore) stillTrue(m *message, s *state) (*sdkprofilesv1.ProfileIdentifyMessage, string) {
	left := proto.CloneOf(m.identify)
	var whys []string
	traits := left.GetTraits().GetFields()
	all := len(traits)
	maps.DeleteFunc(traits, func(name string, _ *structpb.Value) bool {
		return r.history.setAfter(m, traitThing(m.person, name))
	})
	if gone := all - len(traits); gone > 0 {
		whys = append(whys, fmt.Sprintf("%d of %s changed since", gone, dlq.Count(all, "trait", "traits")))
	}
	switch a := m.inProject(left.GetAnonymousId()); {
	case a.id == "":
	case s.erased(a, m.accepted):
		left.ClearAnonymousId()
		whys = append(whys, "its anonymous id was erased")
	case r.history.setAfter(m, anonymousThing(a)):
		left.ClearAnonymousId()
		whys = append(whys, "its anonymous id was used again since")
	}
	if d := m.inProject(left.GetDeviceId()); d.id != "" && (r.history.setAfter(m, deviceThing(d)) || s.movedAfter(d, m)) {
		left.ClearDeviceId()
		whys = append(whys, "its device was used again since")
	}
	return left, strings.Join(whys, "; ")
}

func hasAll(have, want map[string]any) bool {
	for name, value := range want {
		if got, ok := have[name]; !ok || !reflect.DeepEqual(got, value) {
			return false
		}
	}
	return true
}

func (r *restore) judgeAlias(m *message, s *state) verdict {
	anonymous, profileID := m.inProject(m.alias.GetAliasId()), m.alias.GetProfileId()
	_, exists := s.byID[m.inProject(profileID)]
	switch {
	case !exists:
		return verdict{outcome: leftOut, why: deletedSince}
	case s.erased(anonymous, m.accepted):
		return verdict{outcome: leftOut, why: "the id was erased"}
	case r.history.takenFrom(m.person, anonymous):
		return verdict{outcome: leftOut, why: "somebody else used the id since"}
	case s.owners[anonymous] == profileID:
		return verdict{outcome: stored}
	case !r.history.has(m):
		return verdict{outcome: cantStore, why: tooOld}
	}
	return sendAsIs(aliasPart(anonymous, profileID), m)
}

func (r *restore) judgeUpsert(ctx context.Context, m *message, s *state) (verdict, error) {
	p, exists := s.byID[m.inProject(m.upsert.GetProfileId())]
	own := upsertPart(inProject{p.ProjectID, p.ID})
	_, failed := r.failed[own]
	// ClickHouse keeps only milliseconds, so its copy can be of an earlier change in the same one.
	unsure := m.upsert.GetUpdateTime().AsTime().Equal(p.UpdateTime.Time) && (failed || r.tries[own] == 0)
	switch {
	case !exists:
		return verdict{outcome: leftOut, why: deletedSince}, nil
	case s.current(p) && !unsure:
		return verdict{outcome: stored}, nil
	}
	return r.sendPerson(ctx, p)
}

// judgeGone is for an upsert that says that an anonymous id is gone. Nothing ever takes that back.
func judgeGone(m *message, s *state) verdict {
	id := m.inProject(m.upsert.GetProfileId())
	switch {
	case s.erased(id, m.accepted):
		return verdict{outcome: leftOut, why: "the id was erased"}
	case s.copies[id].deleted:
		return verdict{outcome: stored}
	}
	return sendAsIs(upsertPart(id), m)
}

func sendAsIs(p part, m *message) verdict {
	return verdict{outcome: toStore, missing: []part{p}, parcel: parcel{p, m.data}}
}

// sendPerson sends a person as p has them, in the worker's own words.
func (r *restore) sendPerson(ctx context.Context, p dbread.Profile) (verdict, error) {
	data, err := identifyworker.BuildUpsertData(ctx, p.ID, p.ProjectID, p.ExternalID.String, p.Properties, false, p.CreateTime.Time, p.UpdateTime.Time)
	if err != nil {
		return verdict{}, err
	}
	if int64(len(data)+headerRoom) > r.NATS.MaxPayload() {
		return verdict{outcome: cantStore, why: tooManyTraits}, nil
	}
	return sendAsIs(upsertPart(inProject{p.ProjectID, p.ID}), &message{data: data}), nil
}
