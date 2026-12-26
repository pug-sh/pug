// Package expect works out what a capture should have left on the server: the events and
// identifies its answers accepted, the events the check sent to be refused, and the profiles an
// erasure removed. The hosted verifier and the replay both check the stores against it.
package expect

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/checkcompat"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

const (
	batchCreate       = "/sdk.events.v1.EventsService/BatchCreate"
	identify          = "/sdk.profiles.v1.ProfilesSDKService/Identify"
	batchIdentify     = "/sdk.profiles.v1.ProfilesSDKService/BatchIdentify"
	deleteProfile     = "/shared.profiles.v1.ProfilesService/Delete"
	deleteDataSubject = "/shared.profiles.v1.ProfilesService/DeleteDataSubject"

	profile protoreflect.FullName = "shared.profiles.v1.Profile"

	// invalidReason is the drop reason of an event that broke a rule.
	invalidReason = "invalid_event"

	// MarkerKey is the custom property that marks the event a check sends to be refused, with
	// the value MarkerRefused.
	MarkerKey     = "sdkcheck_expect"
	MarkerRefused = "refused"
)

// Event is the Index-th event of exchange Exchange's batch; Msg is its sdk.events.v1.Event.
type Event struct {
	Exchange, Index int
	Msg             *dynamicpb.Message
	Private         bool // sent with the private key, which skips geo enrichment
}

// Identify is one identify an answer accepted.
type Identify struct {
	Exchange                int
	ExternalID, AnonymousID string
	Traits                  *structpb.Struct // nil when the identify set none
}

// Outcome is what a capture should have left on the server.
type Outcome struct {
	Accepted   []Event    // every event whose batch answer accepted it
	Refused    []Event    // events marked sdkcheck_expect=refused
	Identified []Identify // in the order they were sent
	Erased     []Erasure  // each Delete or DeleteDataSubject an answer accepted, in the order sent
	// Problems break the rule that every request succeeds, except that the batch holding the
	// refused event refuses exactly that event.
	Problems []string
	Notes    []string // what the answers couldn't show, and why
}

// Erasure is a profile a Delete or DeleteDataSubject erased.
type Erasure struct {
	Exchange   int
	ExternalID string // the profile's, which reads as not found once the erasure finishes
	RequestID  string // the answer's, which GetDeletionRequest reads; empty when it had none
}

// ErasedIDs is every distinct ID whose events an erasure removes: each erased external ID, and
// each anonymous ID an identify merged into one, since erasure follows the profile's aliases.
func (o Outcome) ErasedIDs() map[string]bool {
	erased := make(map[string]bool, len(o.Erased))
	for _, e := range o.Erased {
		erased[e.ExternalID] = true
	}
	ids := maps.Clone(erased)
	for _, id := range o.Identified {
		if erased[id.ExternalID] && id.AnonymousID != "" {
			ids[id.AnonymousID] = true
		}
	}
	return ids
}

// writes are the procedures whose requests change what the server stores. The capture's
// descriptors must describe each one it calls.
var writes = map[string]func(*reader, protoreflect.Message, protoreflect.Message){
	batchCreate:       (*reader).batch,
	identify:          (*reader).identify,
	batchIdentify:     (*reader).batchIdentify,
	deleteProfile:     (*reader).deleteProfile,
	deleteDataSubject: (*reader).deleteDataSubject,
}

// FromCapture reads c's exchanges in order. An error means c can't be read, such as a body its
// descriptors don't decode.
func FromCapture(c *capture.Capture, r *protoset.Registry) (Outcome, error) {
	rd := reader{profiles: map[string]string{}}
	for i, ex := range c.Exchanges {
		if ex.Request.Path == checkcompat.Path {
			// verify judges these as the SDK does: it holds while it retries a refusal, so a
			// refusal loses nothing.
			continue
		}
		rd.exchange = i
		rd.private = usesPrivateKey(ex.Request)
		rd.where = fmt.Sprintf("exchange %d (%s %s)", i, ex.Request.Method, ex.Request.Path)
		if code := capture.Code(ex.Response.Status, ex.Response.Header, ex.Response.Body); code != "" {
			rd.problem("%s", failure(ex.Response, code))
			continue
		}
		if ex.Request.Method == http.MethodOptions {
			continue
		}
		write := writes[ex.Request.Path]
		m, err := r.Method(ex.Request.Path)
		if err != nil {
			if write != nil {
				return Outcome{}, fmt.Errorf("%s: %w", rd.where, err)
			}
			continue // not a procedure, or one whose answers can't name a profile
		}
		answers, err := r.Response(m, ex.Response)
		if err != nil {
			return Outcome{}, fmt.Errorf("%s: decode the answer: %w", rd.where, err)
		}
		if write != nil {
			reqs, err := r.Request(m, ex.Request)
			if err != nil {
				return Outcome{}, fmt.Errorf("%s: decode the request: %w", rd.where, err)
			}
			if len(reqs) != 1 || len(answers) != 1 {
				return Outcome{}, fmt.Errorf("%s: %d request and %d answer messages, want one each", rd.where, len(reqs), len(answers))
			}
			write(&rd, reqs[0], answers[0])
		}
		// Only answers before a Delete can tell it which profile it names.
		for _, a := range answers {
			profilesIn(a, func(id, externalID string) { rd.profiles[id] = externalID })
		}
	}
	rd.confirm()
	return rd.out, nil
}

// inference is a batch whose drops are taken to be its refused events' on their count alone.
type inference struct {
	where    string
	exchange int
	claim    string
}

// confirm settles each inference: only reading back the batch's other events shows the refused
// events were the ones dropped, so one whose distinct ID an erasure takes, which no read-back
// checks, leaves the count unconfirmed.
func (rd *reader) confirm() {
	erased := rd.out.ErasedIDs()
	for _, inf := range rd.inferences {
		id := ""
		for _, e := range rd.out.Accepted {
			if d := text(e.Msg, "distinct_id"); e.Exchange == inf.exchange && erased[d] {
				id = d
				break
			}
		}
		if id != "" {
			rd.out.Problems = append(rd.out.Problems, fmt.Sprintf("%s: %s, and the erasure of %s keeps the other events from reading back to confirm it", inf.where, inf.claim, id))
			continue
		}
		rd.out.Notes = append(rd.out.Notes, fmt.Sprintf("%s: %s, and reading back the other events confirms it", inf.where, inf.claim))
	}
}

// usesPrivateKey reports whether a request went with the private key, which the capture keeps
// in its header or query as a placeholder.
func usesPrivateKey(r capture.Request) bool {
	if strings.Contains(r.Query, capture.PrivateKeyPlaceholder) {
		return true
	}
	for _, vs := range r.Header {
		for _, v := range vs {
			if strings.Contains(v, capture.PrivateKeyPlaceholder) {
				return true
			}
		}
	}
	return false
}

// failure says why an answer failed.
func failure(resp capture.Response, code string) string {
	if capture.Challenged(resp.Status, resp.Header) {
		return "Cloudflare challenged the runner (HTTP 403, cf-mitigated: challenge)"
	}
	return fmt.Sprintf("answered %s (HTTP %d)", code, resp.Status)
}

// reader holds what FromCapture has learned so far.
type reader struct {
	out        Outcome
	exchange   int
	where      string            // the exchange, as problems name it
	profiles   map[string]string // profile ID to external ID, from every answer so far
	inferences []inference       // drops taken to be the refused events' on their count alone
	private    bool              // the exchange went with the private key
}

func (rd *reader) problem(format string, args ...any) {
	rd.out.Problems = append(rd.out.Problems, rd.where+": "+fmt.Sprintf(format, args...))
}

// batch accounts for every event of a BatchCreate. invalid_events names each event that broke a
// rule, and the server lists those before anything else can drop an event, so a refused event
// must be listed. Any other drop, such as salt_unavailable, is only counted, and is a problem of
// its own: hosted dropped an event for a reason the script didn't ask for.
//
// An SDK whose protos predate invalid_events can't read the listing, so its answer only counts
// the refusals. Those drops are taken to be the refused events' when they are exactly as many,
// every one for invalid_event; any other event dropped in place of one is then an accepted event
// that doesn't read back, so an erasure that keeps the batch's events from reading back leaves
// the count unconfirmed (confirm). Older protos predate the drop counts too, and read the answer
// as its accepted count alone: every event it doesn't count was dropped, for no reason they can
// read, so the drops are taken to be the refused events' when they are exactly as many.
func (rd *reader) batch(req, resp protoreflect.Message) {
	events := messages(req, "events")
	invalid := map[int][]string{}
	for _, e := range messages(resp, "invalid_events") {
		invalid[number(e, "index")] = stringList(e, "violations")
	}
	marked := map[int]bool{}
	for k, e := range events {
		if refusedMarker(e) {
			marked[k] = true
			rd.out.Refused = append(rd.out.Refused, Event{Exchange: rd.exchange, Index: k, Msg: dynamic(e), Private: rd.private})
		}
	}
	for _, k := range slices.Sorted(maps.Keys(invalid)) {
		if !marked[k] {
			rd.problem("event %d refused: %s", k, strings.Join(invalid[k], "; "))
		}
	}
	accepted, dropped := number(resp, "accepted"), number(resp, "dropped")
	if !countsDrops(resp) {
		dropped = max(len(events)-accepted, 0)
	}
	unlisted := dropped - len(invalid)
	if unlisted < 0 || accepted+dropped != len(events) {
		rd.problem("the answer counts %d accepted and %d dropped of %d events", accepted, dropped, len(events))
	} else if ks := unlistedMarked(marked, invalid); !listsInvalid(resp) && len(ks) > 0 &&
		unlisted == len(ks) && (!countsDrops(resp) || dropsFor(resp, invalidReason) == unlisted) {
		inf := inference{where: rd.where, exchange: rd.exchange}
		if len(ks) == 1 {
			inf.claim = fmt.Sprintf("the capture's protos predate invalid_events, so only the count shows the refused event (event %d) was dropped", ks[0])
		} else {
			inf.claim = fmt.Sprintf("the capture's protos predate invalid_events, so only the count shows the %d refused events (events %s) were dropped", len(ks), join(ks))
		}
		rd.inferences = append(rd.inferences, inf)
	} else {
		if len(ks) > 0 {
			// Unlisted, it was accepted, unless a drop the answer doesn't list took it.
			fate := [2]string{"was accepted", "were accepted"}
			if unlisted > 0 {
				fate = [2]string{"wasn't listed invalid", "weren't listed invalid"}
			}
			if len(ks) == 1 {
				rd.problem("the refused event %s (event %d)", fate[0], ks[0])
			} else {
				rd.problem("%d of the refused events %s (events %s)", len(ks), fate[1], join(ks))
			}
		}
		if unlisted > 0 {
			rd.problem("%d %s dropped without being listed invalid (dropped_by_reason: %s)", unlisted, plural(unlisted, "event"), reasons(resp))
		}
	}
	for k, e := range events {
		if !marked[k] && invalid[k] == nil {
			rd.out.Accepted = append(rd.out.Accepted, Event{Exchange: rd.exchange, Index: k, Msg: dynamic(e), Private: rd.private})
		}
	}
}

func (rd *reader) identify(req, _ protoreflect.Message) {
	rd.out.Identified = append(rd.out.Identified, rd.identifyOf(req))
}

func (rd *reader) batchIdentify(req, resp protoreflect.Message) {
	items := messages(req, "identifies")
	invalid := map[int][]string{}
	for _, it := range messages(resp, "invalid_identifies") {
		invalid[number(it, "index")] = stringList(it, "violations")
	}
	for k, it := range items {
		if v, ok := invalid[k]; ok {
			rd.problem("identify %d refused: %s", k, strings.Join(v, "; "))
			continue
		}
		rd.out.Identified = append(rd.out.Identified, rd.identifyOf(it))
	}
	if accepted := number(resp, "accepted"); accepted+len(invalid) != len(items) {
		rd.problem("the answer counts %d accepted and %d invalid of %d identifies", accepted, len(invalid), len(items))
	}
}

func (rd *reader) identifyOf(m protoreflect.Message) Identify {
	id := Identify{Exchange: rd.exchange, ExternalID: text(m, "external_id"), AnonymousID: text(m, "anonymous_id")}
	if fd := m.Descriptor().Fields().ByName("traits"); fd != nil && fd.Message() != nil && m.Has(fd) {
		id.Traits = &structpb.Struct{}
		// The registry decoded traits under its own descriptor; the wire bytes are a Struct's.
		b, err := proto.Marshal(m.Get(fd).Message().Interface())
		if err == nil {
			err = proto.Unmarshal(b, id.Traits)
		}
		if err != nil {
			rd.problem("traits of %q can't be read: %v", id.ExternalID, err)
		}
	}
	return id
}

func (rd *reader) deleteProfile(req, resp protoreflect.Message) {
	id := text(req, "id")
	switch externalID, ok := rd.profiles[id]; {
	case !ok:
		rd.problem("Delete names profile %q, which no earlier answer carried, so its erasure can't be checked", id)
	case externalID == "":
		rd.problem("Delete names profile %q, which has no external ID, so its erasure can't be checked", id)
	default:
		rd.erased(externalID, resp)
	}
}

func (rd *reader) deleteDataSubject(req, resp protoreflect.Message) {
	rd.erased(text(req, "external_id"), resp)
}

// erased records an erasure its answer accepted. The answer's request id is how verify learns
// when the erasure finished. Without one the erasure still counts, so the profile's events
// aren't expected back.
func (rd *reader) erased(externalID string, resp protoreflect.Message) {
	requestID := text(resp, "request_id")
	if requestID == "" {
		rd.problem("the erasure's answer carries no request id, so its completion can't be checked")
	}
	rd.out.Erased = append(rd.out.Erased, Erasure{Exchange: rd.exchange, ExternalID: externalID, RequestID: requestID})
}

// refusedMarker reports whether an event carries the marker for the event sent to be refused.
func refusedMarker(e protoreflect.Message) bool {
	fd := e.Descriptor().Fields().ByName("custom_properties")
	if fd == nil || !fd.IsMap() {
		return false
	}
	v := e.Get(fd).Map().Get(protoreflect.ValueOfString(MarkerKey).MapKey())
	if !v.IsValid() {
		return false
	}
	pv := v.Message()
	sv := pv.Descriptor().Fields().ByName("string_value")
	return sv != nil && pv.Has(sv) && pv.Get(sv).String() == MarkerRefused
}

func unlistedMarked(marked map[int]bool, invalid map[int][]string) []int {
	var out []int
	for _, k := range slices.Sorted(maps.Keys(marked)) {
		if invalid[k] == nil {
			out = append(out, k)
		}
	}
	return out
}

// listsInvalid reports whether resp's descriptor has invalid_events, where the answer names
// each event that broke a rule. SDKs vendored BatchCreateResponse without it until it was added.
func listsInvalid(resp protoreflect.Message) bool {
	return resp.Descriptor().Fields().ByName("invalid_events") != nil
}

// countsDrops reports whether resp's descriptor has dropped, with dropped_by_reason, added beside
// it. SDKs vendored BatchCreateResponse with accepted alone until then (sdk-flutter before 0.0.6).
func countsDrops(resp protoreflect.Message) bool {
	return resp.Descriptor().Fields().ByName("dropped") != nil
}

// dropsFor is the count dropped_by_reason gives reason.
func dropsFor(resp protoreflect.Message, reason string) int {
	fd := resp.Descriptor().Fields().ByName("dropped_by_reason")
	if fd == nil || !fd.IsMap() {
		return 0
	}
	n := resp.Get(fd).Map().Get(protoreflect.ValueOfString(reason).MapKey())
	if !n.IsValid() {
		return 0
	}
	return int(n.Uint())
}

// reasons renders dropped_by_reason as sorted reason=count pairs.
func reasons(resp protoreflect.Message) string {
	fd := resp.Descriptor().Fields().ByName("dropped_by_reason")
	if fd == nil {
		return "the capture's protos predate it"
	}
	if !fd.IsMap() {
		return "none"
	}
	var out []string
	resp.Get(fd).Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		out = append(out, fmt.Sprintf("%s=%d", k.String(), v.Uint()))
		return true
	})
	if len(out) == 0 {
		return "none"
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// profilesIn calls fn with the ID and external ID of every shared.profiles.v1.Profile in m.
func profilesIn(m protoreflect.Message, fn func(id, externalID string)) {
	if m.Descriptor().FullName() == profile {
		fn(text(m, "id"), text(m, "external_id"))
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			// No answer keeps a profile in a map; one that did would leave its Delete
			// unresolved, which is a problem, not a silent pass.
		case fd.IsList():
			if fd.Message() != nil {
				for i := range v.List().Len() {
					profilesIn(v.List().Get(i).Message(), fn)
				}
			}
		case fd.Message() != nil:
			profilesIn(v.Message(), fn)
		}
		return true
	})
}

// The field readers below give the zero value for a field m's descriptor lacks or types
// otherwise, as an SDK's older protos may.

// text is the string field name of m.
func text(m protoreflect.Message, name protoreflect.Name) string {
	fd := m.Descriptor().Fields().ByName(name)
	if fd == nil || fd.IsList() || fd.Kind() != protoreflect.StringKind {
		return ""
	}
	return m.Get(fd).String()
}

// number is the uint32 field name of m.
func number(m protoreflect.Message, name protoreflect.Name) int {
	fd := m.Descriptor().Fields().ByName(name)
	if fd == nil || fd.IsList() || fd.Kind() != protoreflect.Uint32Kind {
		return 0
	}
	return int(m.Get(fd).Uint())
}

// messages is the repeated message field name of m.
func messages(m protoreflect.Message, name protoreflect.Name) []protoreflect.Message {
	fd := m.Descriptor().Fields().ByName(name)
	if fd == nil || !fd.IsList() || fd.Message() == nil {
		return nil
	}
	l := m.Get(fd).List()
	out := make([]protoreflect.Message, l.Len())
	for i := range out {
		out[i] = l.Get(i).Message()
	}
	return out
}

// stringList is the repeated string field name of m.
func stringList(m protoreflect.Message, name protoreflect.Name) []string {
	fd := m.Descriptor().Fields().ByName(name)
	if fd == nil || !fd.IsList() || fd.Kind() != protoreflect.StringKind {
		return nil
	}
	l := m.Get(fd).List()
	out := make([]string, l.Len())
	for i := range out {
		out[i] = l.Get(i).String()
	}
	return out
}

// dynamic is an event decoded by a registry, which only makes dynamic messages.
func dynamic(m protoreflect.Message) *dynamicpb.Message {
	return m.Interface().(*dynamicpb.Message)
}

func join(ks []int) string {
	out := make([]string, len(ks))
	for i, k := range ks {
		out[i] = strconv.Itoa(k)
	}
	return strings.Join(out, ", ")
}

func plural(n int, noun string) string {
	if n == 1 {
		return noun
	}
	return noun + "s"
}
