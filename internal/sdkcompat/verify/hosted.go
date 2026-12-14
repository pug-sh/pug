package verify

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1/activityv1connect"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/expect"
)

// windowSlack widens the event read's time range on both sides of the run's events.
const windowSlack = 5 * time.Minute

// errChallenged is a read Cloudflare, in front of the hosted API, answered with a challenge,
// which a script can't pass and waiting doesn't end.
var errChallenged = errors.New("challenged by Cloudflare")

// hosted reads a run's data back through the hosted read API.
type hosted struct {
	url      string
	timeout  time.Duration
	activity activityv1connect.ActivityServiceClient
	profiles profilesv1connect.ProfilesServiceClient
}

func newHosted(opt Options) *hosted {
	client := challengeChecked(opt.HTTPClient)
	key := connect.WithInterceptors(apiKey(opt.Keys.Private))
	return &hosted{
		url:      opt.ReadURL,
		timeout:  cmp.Or(opt.Timeout, defaultTimeout),
		activity: activityv1connect.NewActivityServiceClient(client, opt.ReadURL, key),
		profiles: profilesv1connect.NewProfilesServiceClient(client, opt.ReadURL, key),
	}
}

// eventCheck is an accepted event and what reading it back found. It is compared once, when it
// is first read: a stored event doesn't change.
type eventCheck struct {
	msg      protoreflect.Message // the sdk.events.v1.Event sent
	id       string               // its event_id, lowercased as the read API shows it
	at       time.Time            // its occur_time
	where    string               // the event, as problems name it
	found    bool
	problems []string
	notes    []string
}

// profileCheck is a profile the run identified or erased, as its last read found it.
type profileCheck struct {
	externalID string
	exchanges  []int                      // the identifies' exchanges
	traits     map[string]*structpb.Value // what the identifies set, a later one winning
	erased     bool                       // it must read as not found
	where      string                     // the profile, as problems name it
	settled    bool
	found      bool
	mismatches []string
}

// readBack reads the run's data back until every accepted event and profile reads as the
// capture says, or the timeout passes, and reports what doesn't. Only a canceled ctx is an
// error.
func (h *hosted) readBack(ctx context.Context, out expect.Outcome, r *Report) error {
	events := eventChecks(out, r)
	profiles := profileChecks(out)
	readCtx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()
	interval := min(max(h.timeout/20, 10*time.Millisecond), 2*time.Second)
	var lastErr error
	for !settled(events, profiles) {
		err := h.round(readCtx, events, profiles)
		if errors.Is(err, errChallenged) {
			h.challenged(r)
			return nil
		}
		if err != nil && readCtx.Err() == nil {
			lastErr = err
		}
		if settled(events, profiles) || !sleep(readCtx, interval) {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	after := duration(h.timeout)
	for _, e := range events {
		if !e.found {
			r.problem("%s: not readable after %s", e.where, after)
		}
		r.Problems = append(r.Problems, e.problems...)
		r.Notes = append(r.Notes, e.notes...)
	}
	for _, p := range profiles {
		switch {
		case p.settled:
		case p.erased:
			r.problem("%s: still readable after %s", p.where, after)
		case !p.found:
			r.problem("%s: not readable after %s", p.where, after)
		default:
			r.Problems = append(r.Problems, p.mismatches...)
		}
	}
	if lastErr != nil && !settled(events, profiles) {
		r.problem("reading back from %s: %v", h.url, lastErr)
	}
	return nil
}

func (h *hosted) challenged(r *Report) {
	r.problem("Cloudflare challenged the runner reading back from %s (HTTP 403, cf-mitigated: challenge)", h.url)
}

// erasureWait is an erasure the run asked for, as its last read found it.
type erasureWait struct {
	expect.Erasure
	status string // the last status read, such as PENDING; empty until a read succeeds
	err    error  // the last read's error, when the last read failed
}

func (w *erasureWait) where() string {
	return fmt.Sprintf("erasure request %q (exchange %d)", w.RequestID, w.Exchange)
}

// waitErasures waits until each erasure the run asked for completes, or the timeout passes, so
// the read-back after it finds what the erasures leave. An erasure that failed, that hosted
// doesn't know or refuses to read, or that is still open at the timeout is a problem. A read
// that fails otherwise is tried again until the timeout. An erasure whose answer
// carried no request id has been reported already, and isn't waited for. A challenge is reported
// and returned as errChallenged, since the read-back would meet it too; otherwise only a
// canceled ctx is an error.
func (h *hosted) waitErasures(ctx context.Context, erasures []expect.Erasure, timeout time.Duration, r *Report) error {
	var open []*erasureWait
	for _, e := range erasures {
		if e.RequestID != "" {
			open = append(open, &erasureWait{Erasure: e})
		}
	}
	if len(open) == 0 {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	interval, perRead := pollInterval(timeout), readTimeout(timeout)
	for {
		var still []*erasureWait
		for _, w := range open {
			over, err := h.readErasure(waitCtx, perRead, w, r)
			if err != nil {
				h.challenged(r)
				return err
			}
			if !over {
				still = append(still, w)
			}
		}
		open = still
		if len(open) == 0 || !sleep(waitCtx, interval) {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	after := duration(timeout)
	for _, w := range open {
		switch {
		case w.err != nil && w.status != "":
			// The status is old news: the erasure may have completed since.
			r.problem("%s: unread after %s: %v (it last read %s)", w.where(), after, w.err, w.status)
		case w.err != nil:
			r.problem("%s: unread after %s: %v", w.where(), after, w.err)
		case w.status != "":
			r.problem("%s: still %s after %s", w.where(), w.status, after)
		default:
			// The wait ran out before a read of it ended.
			r.problem("%s: unread after %s", w.where(), after)
		}
	}
	return nil
}

// pollInterval is how long a wait of timeout leaves between reads of an erasure: a twentieth of
// it, from 10ms up to 15 s. Hosted completes erasures on a pass every few minutes, so reading more
// often than every 15 s would only add calls through Cloudflare.
func pollInterval(timeout time.Duration) time.Duration {
	return min(max(timeout/20, 10*time.Millisecond), 15*time.Second)
}

// readTimeout bounds each read of a wait of timeout: a quarter of it, from 100ms up to 30 s. A read
// that stalls then fails on its own, and the wait goes on to read the other erasures.
func readTimeout(timeout time.Duration) time.Duration {
	return min(max(timeout/4, 100*time.Millisecond), 30*time.Second)
}

// refused reports whether err is an answer that asking again can't change: about the key, what
// it may read, or the request itself.
func refused(err error) bool {
	code := connect.CodeOf(err)
	return code == connect.CodeUnauthenticated || code == connect.CodePermissionDenied ||
		code == connect.CodeInvalidArgument
}

// readErasure reads w's request once, within timeout, and reports whether waiting for it is over:
// it completed, failed, hosted doesn't know it, or refused the read, the last three each a problem.
// ctx is the wait's. Its only error is errChallenged.
func (h *hosted) readErasure(ctx context.Context, timeout time.Duration, w *erasureWait, r *Report) (bool, error) {
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req := profilesv1.GetDeletionRequestRequest_builder{RequestId: proto.String(w.RequestID)}.Build()
	resp, err := h.profiles.GetDeletionRequest(readCtx, connect.NewRequest(req))
	switch {
	case errors.Is(err, errChallenged):
		return true, errChallenged
	case connect.CodeOf(err) == connect.CodeNotFound:
		r.problem("%s: not found", w.where())
		return true, nil
	case refused(err):
		// Reported now, since waiting would only end in the same answer at the timeout.
		r.problem("%s: %v", w.where(), err)
		return true, nil
	case err != nil:
		// A read that ran out of its own time failed; one cut off by the end of the wait didn't.
		if ctx.Err() == nil {
			w.err = err
		}
		return false, nil
	}
	w.err = nil
	switch status := resp.Msg.GetStatus(); status {
	case profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_COMPLETED:
		return true, nil
	case profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_FAILED:
		if msg := resp.Msg.GetError(); msg != "" {
			r.problem("%s: FAILED (%s)", w.where(), msg)
		} else {
			r.problem("%s: FAILED", w.where())
		}
		return true, nil
	case profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_PENDING,
		profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_PROCESSING:
		w.status = strings.TrimPrefix(status.String(), "COMPLIANCE_REQUEST_STATUS_")
		return false, nil
	default:
		// UNSPECIFIED, or a status newer than this build. Neither ends the wait, and if it
		// never ends, the timeout's problem names the status.
		w.status = strings.TrimPrefix(status.String(), "COMPLIANCE_REQUEST_STATUS_")
		return false, nil
	}
}

func eventChecks(out expect.Outcome, r *Report) []*eventCheck {
	erased := out.ErasedIDs()
	var checks []*eventCheck
	skipped := 0
	for _, ev := range out.Accepted {
		if erased[text(ev.Msg, "distinct_id")] {
			skipped++
			continue
		}
		id := text(ev.Msg, "event_id")
		checks = append(checks, &eventCheck{
			msg:   ev.Msg,
			id:    strings.ToLower(id),
			at:    timestamp(ev.Msg, "occur_time"),
			where: fmt.Sprintf("exchange %d, event %d (%s)", ev.Exchange, ev.Index, id),
		})
	}
	if skipped > 0 {
		r.note("%d %s not read back: %s erased", skipped, plural(skipped, "event", "events"),
			plural(skipped, "its distinct ID was", "their distinct IDs were"))
	}
	return checks
}

func profileChecks(out expect.Outcome) []*profileCheck {
	erased := map[string]bool{}
	for _, e := range out.Erased {
		erased[e.ExternalID] = true
	}
	var checks []*profileCheck
	byID := map[string]*profileCheck{}
	for _, id := range out.Identified {
		if erased[id.ExternalID] {
			continue
		}
		p := byID[id.ExternalID]
		if p == nil {
			p = &profileCheck{externalID: id.ExternalID, traits: map[string]*structpb.Value{}}
			byID[id.ExternalID] = p
			checks = append(checks, p)
		}
		if !slices.Contains(p.exchanges, id.Exchange) {
			p.exchanges = append(p.exchanges, id.Exchange)
		}
		maps.Copy(p.traits, id.Traits.GetFields())
	}
	for _, p := range checks {
		ex := make([]string, len(p.exchanges))
		for i, n := range p.exchanges {
			ex[i] = strconv.Itoa(n)
		}
		p.where = fmt.Sprintf("profile %q (identified by %s %s)", p.externalID,
			plural(len(ex), "exchange", "exchanges"), strings.Join(ex, ", "))
	}
	for _, e := range out.Erased {
		if id := e.ExternalID; erased[id] {
			delete(erased, id) // once each
			checks = append(checks, &profileCheck{externalID: id, erased: true,
				where: fmt.Sprintf("profile %q, which the capture erased", id)})
		}
	}
	return checks
}

func settled(events []*eventCheck, profiles []*profileCheck) bool {
	for _, e := range events {
		if !e.found {
			return false
		}
	}
	for _, p := range profiles {
		if !p.settled {
			return false
		}
	}
	return true
}

// round reads once whatever isn't settled yet.
func (h *hosted) round(ctx context.Context, events []*eventCheck, profiles []*profileCheck) error {
	if err := h.readEvents(ctx, events); err != nil {
		return err
	}
	for _, p := range profiles {
		if p.settled {
			continue
		}
		if err := h.readProfile(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// readEvents lists the events around the run's, page by page, until it has found each event not
// found yet or run out of pages.
func (h *hosted) readEvents(ctx context.Context, events []*eventCheck) error {
	waiting := map[string][]*eventCheck{}
	var from, to time.Time
	for _, e := range events {
		if from.IsZero() || e.at.Before(from) {
			from = e.at
		}
		if e.at.After(to) {
			to = e.at
		}
		if !e.found {
			waiting[e.id] = append(waiting[e.id], e)
		}
	}
	if len(waiting) == 0 {
		return nil
	}
	to = to.Add(windowSlack)
	if now := time.Now(); now.After(to) {
		to = now
	}
	window := commonv1.TimeRange_builder{From: timestamppb.New(from.Add(-windowSlack)), To: timestamppb.New(to)}.Build()
	for token := ""; ; {
		req := activityv1.GetEventExplorerRequest_builder{TimeRange: window, PageSize: proto.Int32(1000), IncludeBots: proto.Bool(true)}.Build()
		if token != "" {
			req.SetPageToken(token)
		}
		resp, err := h.activity.GetEventExplorer(ctx, connect.NewRequest(req))
		if err != nil {
			return fmt.Errorf("list events: %w", err)
		}
		for _, got := range resp.Msg.GetEvents() {
			id := strings.ToLower(got.GetEventId())
			for _, e := range waiting[id] { // an event a retried batch sent twice is found once
				e.found = true
				e.problems, e.notes = compareEvent(e, got)
			}
			delete(waiting, id)
		}
		if token = resp.Msg.GetNextPageToken(); token == "" || len(waiting) == 0 {
			return nil
		}
	}
}

func (h *hosted) readProfile(ctx context.Context, p *profileCheck) error {
	req := profilesv1.GetByExternalIdRequest_builder{ExternalId: proto.String(p.externalID), IncludeBots: proto.Bool(true)}.Build()
	resp, err := h.profiles.GetByExternalId(ctx, connect.NewRequest(req))
	switch {
	case connect.CodeOf(err) == connect.CodeNotFound:
		p.found, p.mismatches, p.settled = false, nil, p.erased
		return nil
	case err != nil:
		return fmt.Errorf("read profile %q: %w", p.externalID, err)
	}
	p.found = true
	if !p.erased {
		p.mismatches = compareTraits(p, resp.Msg.GetProfile().GetProperties())
		p.settled = len(p.mismatches) == 0
	}
	return nil
}

// compareEvent compares an accepted event with the read API's: its kind, its distinct ID, and
// every custom property the request set.
func compareEvent(e *eventCheck, got *activityv1.ActivityEvent) (problems, notes []string) {
	add := func(list *[]string, format string, args ...any) {
		*list = append(*list, e.where+": "+fmt.Sprintf(format, args...))
	}
	kind := text(e.msg, "kind")
	if got.GetKind() != kind {
		add(&problems, "kind: sent %q, read back %q", kind, got.GetKind())
	}
	// The server names a cookieless visitor and a crawler itself.
	switch distinct := got.GetDistinctId(); {
	case flag(e.msg, "cookieless"):
		if !strings.HasPrefix(distinct, "cookieless-") {
			add(&problems, `distinct_id: read back %q for a cookieless event, want a "cookieless-" ID`, distinct)
		}
	case kind == "crawler_request":
		if !strings.HasPrefix(distinct, "crawler-") {
			add(&problems, `distinct_id: read back %q for a crawler_request, want a "crawler-" ID`, distinct)
		}
	default:
		if want := text(e.msg, "distinct_id"); distinct != want {
			add(&problems, "distinct_id: sent %q, read back %q", want, distinct)
		}
	}
	stored := got.GetCustomProperties().GetFields()
	for _, p := range customProperties(e.msg) {
		switch mismatch, skip := compareValue(p.value, stored[p.key]); {
		case skip != "":
			add(&notes, "custom_properties[%q] not compared: %s", p.key, skip)
		case mismatch != "":
			add(&problems, "custom_properties[%q]: %s", p.key, mismatch)
		}
	}
	return problems, notes
}

type property struct {
	key   string
	value protoreflect.Message // a common.v1.PropertyValue
}

// customProperties is an event's custom_properties, sorted by key.
func customProperties(m protoreflect.Message) []property {
	fd := m.Descriptor().Fields().ByName("custom_properties")
	if fd == nil || !fd.IsMap() || fd.MapValue().Message() == nil {
		return nil
	}
	var out []property
	m.Get(fd).Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		out = append(out, property{k.String(), v.Message()})
		return true
	})
	slices.SortFunc(out, func(a, b property) int { return strings.Compare(a.key, b.key) })
	return out
}

// compareValue compares a PropertyValue a request set with the value the read API shows for it,
// nil for none. It returns how they differ, or why they can't be compared; both are empty when
// they match.
func compareValue(pv protoreflect.Message, got *structpb.Value) (mismatch, skip string) {
	var fd protoreflect.FieldDescriptor
	var v protoreflect.Value
	pv.Range(func(f protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		fd, v = f, val
		return false
	})
	if fd == nil {
		return "", "it holds no value"
	}
	var sent string
	var same bool
	switch fd.Name() {
	case "string_value":
		sent, same = strconv.Quote(v.String()), isString(got, v.String())
	case "int_value":
		n := v.Int()
		if n > 1<<53 || n < -(1<<53) {
			return "", fmt.Sprintf("int64 %d is beyond 2^53, which the read API can't show exactly; the replay checks it", n)
		}
		sent, same = strconv.FormatInt(n, 10), isNumber(got, float64(n))
	case "double_value":
		sent, same = number(v.Float()), isNumber(got, v.Float())
	case "bool_value":
		sent, same = strconv.FormatBool(v.Bool()), isBool(got, v.Bool())
	case "timestamp_value":
		t := timeOf(v.Message())
		s, ok := got.GetKind().(*structpb.Value_StringValue)
		sent, same = t.Format(time.RFC3339Nano), ok && sameInstant(t, s.StringValue)
	case "duration_value":
		f := float64(integer(v.Message(), "seconds")) + float64(integer(v.Message(), "nanos"))/1e9 // as pug stores it
		sent, same = number(f)+"s", isNumber(got, f)
	default:
		return "", fmt.Sprintf("the read-back doesn't compare a %s", fd.Name())
	}
	if same {
		return "", ""
	}
	return fmt.Sprintf("sent %s, read back %s", sent, show(got)), ""
}

// compareTraits checks that a profile's properties hold every trait its identifies set.
func compareTraits(p *profileCheck, got *structpb.Struct) []string {
	var out []string
	stored := got.GetFields()
	for _, k := range slices.Sorted(maps.Keys(p.traits)) {
		if !sameValue(p.traits[k], stored[k]) {
			out = append(out, fmt.Sprintf("%s: properties[%q]: sent %s, read back %s", p.where, k, show(p.traits[k]), show(stored[k])))
		}
	}
	return out
}

// sameValue reports whether got shows a trait as sent: a number as the same number, a string as
// the same string or the same RFC 3339 instant, and a struct as one holding the same fields. A
// null trait may also be gone.
func sameValue(sent, got *structpb.Value) bool {
	switch s := sent.GetKind().(type) {
	case *structpb.Value_NullValue:
		_, null := got.GetKind().(*structpb.Value_NullValue)
		return got == nil || null
	case *structpb.Value_NumberValue:
		return isNumber(got, s.NumberValue)
	case *structpb.Value_StringValue:
		g, ok := got.GetKind().(*structpb.Value_StringValue)
		if !ok {
			return false
		}
		t, err := time.Parse(time.RFC3339Nano, s.StringValue)
		return g.StringValue == s.StringValue || err == nil && sameInstant(t, g.StringValue)
	case *structpb.Value_BoolValue:
		return isBool(got, s.BoolValue)
	case *structpb.Value_StructValue:
		g, ok := got.GetKind().(*structpb.Value_StructValue)
		if !ok {
			return false
		}
		for k, v := range s.StructValue.GetFields() {
			if !sameValue(v, g.StructValue.GetFields()[k]) {
				return false
			}
		}
		return true
	case *structpb.Value_ListValue:
		g, ok := got.GetKind().(*structpb.Value_ListValue)
		if !ok || len(g.ListValue.GetValues()) != len(s.ListValue.GetValues()) {
			return false
		}
		for i, v := range s.ListValue.GetValues() {
			if !sameValue(v, g.ListValue.GetValues()[i]) {
				return false
			}
		}
		return true
	}
	return false
}

func isString(v *structpb.Value, s string) bool {
	g, ok := v.GetKind().(*structpb.Value_StringValue)
	return ok && g.StringValue == s
}

func isNumber(v *structpb.Value, f float64) bool {
	g, ok := v.GetKind().(*structpb.Value_NumberValue)
	return ok && g.NumberValue == f
}

func isBool(v *structpb.Value, b bool) bool {
	g, ok := v.GetKind().(*structpb.Value_BoolValue)
	return ok && g.BoolValue == b
}

// sameInstant reports whether s is an RFC 3339 time in the same millisecond as t.
func sameInstant(t time.Time, s string) bool {
	g, err := time.Parse(time.RFC3339Nano, s)
	return err == nil && millis(t) == millis(g)
}

// millis is t in Unix milliseconds, truncated toward zero, as the ClickHouse driver stores a
// DateTime64(3).
func millis(t time.Time) int64 {
	ms := t.UnixMilli() // rounds down
	if t.Unix() < 0 && t.Nanosecond()%1e6 != 0 {
		ms++
	}
	return ms
}

// show renders a read API value for a problem; none when there is no value.
func show(v *structpb.Value) string {
	switch k := v.GetKind().(type) {
	case nil:
		return "none"
	case *structpb.Value_NullValue:
		return "null"
	case *structpb.Value_NumberValue:
		return number(k.NumberValue)
	case *structpb.Value_StringValue:
		return strconv.Quote(k.StringValue)
	case *structpb.Value_BoolValue:
		return strconv.FormatBool(k.BoolValue)
	}
	b, err := protojson.Marshal(v)
	if err != nil {
		return fmt.Sprintf("an unprintable value (%v)", err)
	}
	return string(b)
}

// number renders f with no exponent while it is a whole number short of 1e21.
func number(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e21 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// duration renders d as a person would write it: 3m, not 3m0s.
func duration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// The field readers below give the zero value for a field m's descriptor lacks or types
// otherwise, as an SDK's older protos may.

func text(m protoreflect.Message, name protoreflect.Name) string {
	fd := m.Descriptor().Fields().ByName(name)
	if fd == nil || fd.IsList() || fd.Kind() != protoreflect.StringKind {
		return ""
	}
	return m.Get(fd).String()
}

func flag(m protoreflect.Message, name protoreflect.Name) bool {
	fd := m.Descriptor().Fields().ByName(name)
	if fd == nil || fd.IsList() || fd.Kind() != protoreflect.BoolKind {
		return false
	}
	return m.Get(fd).Bool()
}

// integer is the int64 or int32 field name of m, such as a Timestamp's seconds and nanos.
func integer(m protoreflect.Message, name protoreflect.Name) int64 {
	fd := m.Descriptor().Fields().ByName(name)
	if fd == nil || fd.IsList() || fd.Kind() != protoreflect.Int64Kind && fd.Kind() != protoreflect.Int32Kind {
		return 0
	}
	return m.Get(fd).Int()
}

// timestamp is the google.protobuf.Timestamp field name of m.
func timestamp(m protoreflect.Message, name protoreflect.Name) time.Time {
	fd := m.Descriptor().Fields().ByName(name)
	if fd == nil || fd.IsList() || fd.Message() == nil || !m.Has(fd) {
		return time.Time{}
	}
	return timeOf(m.Get(fd).Message())
}

// timeOf reads a google.protobuf.Timestamp.
func timeOf(m protoreflect.Message) time.Time {
	return time.Unix(integer(m, "seconds"), integer(m, "nanos")).UTC()
}

// sleep waits d, or until ctx is done, and reports whether it waited d.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// apiKey sends key in every request's x-api-key header.
func apiKey(key string) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("X-Api-Key", key)
			return next(ctx, req)
		}
	}
}

// challengeChecked is c, or a default client, turning a Cloudflare challenge into errChallenged.
func challengeChecked(c *http.Client) *http.Client {
	out := &http.Client{}
	if c != nil {
		*out = *c
	}
	next := out.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	out.Transport = challengeCheck{next}
	return out
}

type challengeCheck struct{ next http.RoundTripper }

func (c challengeCheck) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.next.RoundTrip(req)
	if err != nil || !capture.Challenged(resp.StatusCode, resp.Header) {
		return resp, err
	}
	_ = resp.Body.Close()
	return nil, errChallenged
}
