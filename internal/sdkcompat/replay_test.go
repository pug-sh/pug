package sdkcompat

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/structpb"

	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/compare"
	"github.com/pug-sh/pug/internal/sdkcompat/expect"
	"github.com/pug-sh/pug/internal/sdkcompat/minted"
	"github.com/pug-sh/pug/internal/sdkcompat/patch"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
	"github.com/pug-sh/pug/internal/sdkcompat/readback"
)

// Variables, so a test of a replay whose stores never settle needn't wait them out.
var (
	// settleLimit is how long the replay waits, before a read, for the stores to show what the
	// exchanges before it wrote. A read that goes ahead unsettled says what it missed.
	settleLimit = 30 * time.Second
	// readBackLimit is how long the read-back after the last exchange waits for the stores.
	readBackLimit = time.Minute
)

// refreshedViews are the refreshable views a read answers from, which refresh every five
// minutes on their own: the profile property keys GetFilterSchema lists, rebuilt from every
// profile, the run's included. Event property keys need no refresh, since they fill on insert.
var refreshedViews = []string{"property_keys_profile_current_mv"}

// replay is one replay of a capture against a stack.
type replay struct {
	c        *capture.Capture
	reg      *protoset.Registry
	out      expect.Outcome
	values   []minted.Value // what hosted minted that a later request sends back
	baseURL  string
	keys     capture.Keys
	stores   readback.Stores
	client   *http.Client
	run      compare.Run
	swap     map[string]string // a value hosted minted -> the one the stack minted in its place
	problems []string
}

// replayCapture replays the capture in dir against st, in a project of its own, and returns each
// way the stack answered or stored worse than hosted did, naming the SDK release and where, with
// a link to the SDK's row on the compatibility page. An error means the replay itself broke. A
// capture that asserts nothing is refused before st is used.
func replayCapture(t *testing.T, st *stack, dir string) ([]string, error) {
	t.Helper()
	c, err := capture.Load(dir)
	if err != nil {
		return nil, err
	}
	reg, err := protoset.Load(dir)
	if err != nil {
		return nil, err
	}
	// The outcome's own problems are hosted's, which verify reported when the capture was made.
	// Only a capture that passed is imported, and a rule added since is no fault of the candidate.
	out, err := expect.FromCapture(c, reg)
	if err != nil {
		return nil, err
	}
	r := &replay{c: c, reg: reg, out: out, swap: map[string]string{}}
	if len(out.Accepted) == 0 {
		r.problem("the capture asserts nothing: hosted accepted none of its events")
		return r.problems, nil
	}
	if r.values, err = minted.Find(c, reg); err != nil {
		return nil, err
	}
	p := st.newProject(t)
	r.baseURL = st.BaseURL
	r.keys = capture.Keys{Public: p.PublicKey, Private: p.PrivateKey}
	r.stores = readback.Stores{CH: st.CH.Conn, ProjectID: p.ID}
	r.run = compare.Run{
		ID:           c.RunID,
		Sent:         map[string]bool{},
		PropertyKeys: propertyKeys(out),
		Shifted:      map[compare.Prop]map[int64]bool{},
		Swap:         r.swap,
		Shift:        patch.ShiftFor(c.CapturedAt, time.Now()),
	}
	r.client = newClient()
	defer r.client.CloseIdleConnections()

	ctx := t.Context()
	for i, ex := range c.Exchanges {
		where := fmt.Sprintf("exchange %d (%s %s)", i, ex.Request.Method, ex.Request.Path)
		if err := r.exchange(ctx, i, where); err != nil {
			return nil, fmt.Errorf("%s %s, %s: %w", c.SDK, c.Version, where, err)
		}
	}
	if out, err = r.expected(); err != nil {
		return nil, err
	}
	for _, problem := range readback.Check(ctx, r.stores, out, r.run.Shift, readBackLimit) {
		r.problem(problem)
	}
	return r.problems, nil
}

// exchange sends exchange i as the SDK sent it, patched, holds the stack's answer to hosted's,
// and keeps from it each value a later request sends back.
func (r *replay) exchange(ctx context.Context, i int, where string) error {
	req, m, err := r.prepare(i)
	if err != nil {
		return err
	}
	if strings.HasPrefix(req.Path, "/shared.") {
		if err := r.settle(ctx, i-1); err != nil {
			return err
		}
	}
	got, err := r.send(ctx, req)
	if err != nil {
		return err
	}
	for _, problem := range compare.Exchange(m, r.reg, r.c.Exchanges[i], got, r.run) {
		r.problem(where + ": " + problem)
	}
	r.resolve(i, m, got, where)
	return nil
}

// prepare fills exchange i's request with the replay's keys and patches it, and adds the strings
// it now carries to those the run sent, and the instant of each Timestamp it moved to those the
// run shifted. A path the capture's protos don't describe goes as
// captured, with no method: its answer is held to hosted's code alone.
func (r *replay) prepare(i int) (capture.Request, protoreflect.MethodDescriptor, error) {
	req := capture.Fill(r.c.Exchanges[i].Request, r.keys)
	m, err := r.reg.Method(req.Path)
	if err != nil {
		return req, nil, nil
	}
	captured, err := r.reg.Request(m, req)
	if err != nil {
		return req, nil, err
	}
	for _, msg := range captured {
		addInstants(r.run.Shifted, msg)
	}
	if req, err = patch.Request(req, m, patch.Patches{Shift: r.run.Shift, Strings: r.swap}); err != nil {
		return req, nil, err
	}
	msgs, err := r.reg.Request(m, req)
	if err != nil {
		return req, nil, err
	}
	for _, msg := range msgs {
		addStrings(r.run.Sent, msg)
	}
	return req, m, nil
}

// expected is the capture's outcome with each accepted event as the replay sent it: a value
// hosted minted that the event sent back is the candidate's in its place, so the stores are held
// to what the stack was sent. All else is hosted's: which events it accepted and which profiles
// its erasures took, which a Delete names by an ID only hosted's answers carry. A Timestamp stays
// as captured, since the read-back moves it itself.
func (r *replay) expected() (expect.Outcome, error) {
	if len(r.swap) == 0 {
		return r.out, nil
	}
	out := r.out
	out.Accepted = slices.Clone(r.out.Accepted)
	sent := map[int][]*dynamicpb.Message{} // each exchange's events, as the replay sends them
	for i, e := range out.Accepted {
		events, ok := sent[e.Exchange]
		if !ok {
			var err error
			if events, err = r.sentEvents(e.Exchange); err != nil {
				return expect.Outcome{}, fmt.Errorf("exchange %d: %w", e.Exchange, err)
			}
			sent[e.Exchange] = events
		}
		if e.Index >= len(events) {
			return expect.Outcome{}, fmt.Errorf("exchange %d: no event %d", e.Exchange, e.Index)
		}
		out.Accepted[i].Msg = events[e.Index]
	}
	return out, nil
}

// sentEvents is the events exchange i's request carries with the replay's swaps, as it sends them.
func (r *replay) sentEvents(i int) ([]*dynamicpb.Message, error) {
	req := r.c.Exchanges[i].Request
	m, err := r.reg.Method(req.Path)
	if err != nil {
		return nil, err
	}
	if req, err = patch.Request(req, m, patch.Patches{Strings: r.swap}); err != nil {
		return nil, err
	}
	msgs, err := r.reg.Request(m, req)
	if err != nil {
		return nil, err
	}
	var events []*dynamicpb.Message
	for _, msg := range msgs {
		fd := msg.Descriptor().Fields().ByName("events")
		if fd == nil || !fd.IsList() {
			continue
		}
		list := msg.Get(fd).List()
		for k := range list.Len() {
			events = append(events, list.Get(k).Message().Interface().(*dynamicpb.Message))
		}
	}
	return events, nil
}

// settle waits, up to settleLimit, for the stores to show what the exchanges up to upTo wrote,
// then refreshes the views a read answers from.
func (r *replay) settle(ctx context.Context, upTo int) error {
	out, err := r.expected()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(settleLimit)
	for {
		ok, err := readback.Settled(ctx, r.stores, out, upTo)
		if err != nil {
			return fmt.Errorf("wait for the stores: %w", err)
		}
		if ok || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(500 * time.Millisecond):
		}
	}
	for _, view := range refreshedViews {
		for _, query := range []string{"system refresh view ", "system wait view "} {
			if err := r.stores.CH.Exec(ctx, query+view); err != nil {
				return fmt.Errorf("refresh %s: %w", view, err)
			}
		}
	}
	return nil
}

// newClient returns what a replay sends with. It follows no redirect, which the SDK may not
// either, and with compression off it adds no Accept-Encoding of its own and keeps an answer's
// body as the stack encoded it, as the proxy kept hosted's.
func newClient() *http.Client {
	return &http.Client{
		Transport:     &http.Transport{DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// send sends req to the stack and returns its answer.
func (r *replay) send(ctx context.Context, req capture.Request) (capture.Response, error) {
	url := r.baseURL + req.Path
	if req.Query != "" {
		url += "?" + req.Query
	}
	hr, err := http.NewRequestWithContext(ctx, req.Method, url, bytes.NewReader(req.Body))
	if err != nil {
		return capture.Response{}, err
	}
	header := req.Header.Clone()
	if header == nil {
		header = http.Header{}
	}
	if _, ok := header["User-Agent"]; !ok {
		header["User-Agent"] = []string{""} // or Go sends its own
	}
	hr.Header = header
	resp, err := r.client.Do(hr)
	if err != nil {
		return capture.Response{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return capture.Response{}, err
	}
	return capture.Response{
		Status: resp.StatusCode,
		Code:   capture.Code(resp.StatusCode, resp.Header, body),
		Header: resp.Header,
		Body:   body,
	}, nil
}

// resolve finds, in the stack's answer to exchange i, each value hosted minted in its answer that
// a later request sends back. One it can't find is a problem: the later request then sends
// hosted's value, which this stack never minted.
func (r *replay) resolve(i int, m protoreflect.MethodDescriptor, got capture.Response, where string) {
	if m == nil {
		return // minted.Find skips an exchange the capture's protos don't describe
	}
	// An answer that doesn't decode resolves nothing, and compare.Exchange has said why.
	answer, _ := r.reg.Response(m, got)
	for _, v := range r.values {
		if v.Exchange != i {
			continue
		}
		if s, ok := minted.Resolve(v, answer); ok {
			r.swap[v.Captured] = s
			continue
		}
		r.problem(fmt.Sprintf("%s: hosted answered %q, which a later request sends back; the candidate answered none in its place",
			where, v.Captured))
	}
}

// problem records p, which says where it is, as the release check reports it.
func (r *replay) problem(p string) {
	r.problems = append(r.problems, fmt.Sprintf("%s %s, %s\n  https://compat.pugs.dev/#%s", r.c.SDK, r.c.Version, p, r.c.SDK))
}

// propertyKeys is every property the capture's accepted events set and its identifies set as a
// trait, in the field a read answers it in. An auto-property the server sets on a public-key
// event whatever was sent (readback.ServerOwned) is left out for every event: the read can't tell
// one event from another by key, and the read-back checks a private-key event's own in the
// stores. compare holds each to hosted's answer.
func propertyKeys(o expect.Outcome) map[compare.Prop]bool {
	keys := map[compare.Prop]bool{}
	for _, e := range o.Accepted {
		for _, name := range []protoreflect.Name{"auto_properties", "custom_properties"} {
			fd := e.Msg.Descriptor().Fields().ByName(name)
			if fd == nil {
				continue
			}
			e.Msg.Get(fd).Map().Range(func(k protoreflect.MapKey, _ protoreflect.Value) bool {
				if name == "custom_properties" || !readback.ServerOwned(k.String(), false) {
					keys[compare.Prop{Field: string(name), Key: k.String()}] = true
				}
				return true
			})
		}
	}
	for _, id := range o.Identified {
		for k := range id.Traits.GetFields() {
			keys[compare.Prop{Field: compare.Traits, Key: k}] = true
		}
	}
	return keys
}

// addStrings adds to sent every string, and every string map key, that m holds.
func addStrings(sent map[string]bool, m protoreflect.Message) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
				if fd.MapKey().Kind() == protoreflect.StringKind {
					sent[k.String()] = true
				}
				addString(sent, fd.MapValue(), mv)
				return true
			})
		case fd.IsList():
			for i := range v.List().Len() {
				addString(sent, fd, v.List().Get(i))
			}
		default:
			addString(sent, fd, v)
		}
		return true
	})
}

// addString adds v, a value of a field fd describes, to sent: a string itself, and a message's
// strings.
func addString(sent map[string]bool, fd protoreflect.FieldDescriptor, v protoreflect.Value) {
	switch {
	case fd.Message() != nil:
		addStrings(sent, v.Message())
	case fd.Kind() == protoreflect.StringKind:
		sent[v.String()] = true
	}
}

// The replay sends a request as the SDK sent it, adding no header of its own, and returns the
// stack's answer as it came: a redirect not followed, the body as encoded.
func TestReplaySendsAsCaptured(t *testing.T) {
	type arrival struct {
		method, path, query string
		header              http.Header
		body                []byte
	}
	arrived := make(chan arrival, 16) // a client that follows redirects gives up after 10
	answer := gzipBytes(t, []byte("moved"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		select {
		case arrived <- arrival{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Clone(), body}:
		default:
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write(answer)
	}))
	defer srv.Close()
	r := &replay{baseURL: srv.URL, client: newClient()}
	defer r.client.CloseIdleConnections()

	sent := capture.Request{Method: http.MethodPost, Path: "/sdk.events.v1.EventsService/BatchCreate", Query: "a=1",
		Header: http.Header{"Content-Type": {"application/proto"}, "X-Api-Key": {"pub_key"}}, Body: []byte("sent")}
	got, err := r.send(t.Context(), sent)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(arrived); n != 1 {
		t.Fatalf("%d requests arrived, want 1: a redirect isn't followed", n)
	}
	a := <-arrived
	if a.method != sent.Method || a.path != sent.Path || a.query != sent.Query || !bytes.Equal(a.body, sent.Body) {
		t.Errorf("arrived as %s %s?%s %q, want %s %s?%s %q", a.method, a.path, a.query, a.body,
			sent.Method, sent.Path, sent.Query, sent.Body)
	}
	for name, want := range map[string]string{
		"Content-Type": "application/proto", "X-Api-Key": "pub_key", "Accept-Encoding": "", "User-Agent": "",
	} {
		if v := a.header.Get(name); v != want {
			t.Errorf("arrived with %s %q, want %q", name, v, want)
		}
	}
	if got.Status != http.StatusFound || got.Header.Get("Location") != "/elsewhere" ||
		got.Header.Get("Content-Encoding") != "gzip" || !bytes.Equal(got.Body, answer) {
		t.Errorf("answered %d %v %q, want 302 to /elsewhere with the gzip body as sent", got.Status, got.Header, got.Body)
	}
}

// A read holds only the properties the server keeps as sent, each where it was sent: not the geo
// it sets from the client address on a public-key event, though the SDK sent it.
func TestPropertyKeys(t *testing.T) {
	event := func(private bool, auto string) expect.Event {
		t.Helper()
		m := dynamicpb.NewMessage((&eventsv1.Event{}).ProtoReflect().Descriptor())
		if err := protojson.Unmarshal([]byte(`{"autoProperties":{`+auto+`},"customProperties":{"$country":{"stringValue":"FR"},"plan":{"stringValue":"pro"}}}`), m); err != nil {
			t.Fatal(err)
		}
		return expect.Event{Msg: m, Private: private}
	}
	const auto = `"$country":{"stringValue":"FR"},"$city":{"stringValue":"Lyon"},"$region":{"stringValue":"ARA"},` +
		`"$ip":{"stringValue":"10.0.0.1"},"$browser":{"stringValue":"Firefox"}`
	got := propertyKeys(expect.Outcome{
		Accepted:   []expect.Event{event(false, auto), event(true, `"$timezone":{"stringValue":"Europe/Paris"},"$ip":{"stringValue":"10.0.0.1"}`)},
		Identified: []expect.Identify{{Traits: &structpb.Struct{Fields: map[string]*structpb.Value{"$city": structpb.NewStringValue("Paris")}}}},
	})
	// $country is a custom property too, and $city a trait: both are held, where they were sent.
	// A private-key event's own geo is left to the read-back, since a read can't tell its events
	// from public-key ones by key.
	want := map[compare.Prop]bool{
		{Field: "auto_properties", Key: "$browser"}: true, {Field: "custom_properties", Key: "$country"}: true,
		{Field: "custom_properties", Key: "plan"}: true, {Field: compare.Traits, Key: "$city"}: true,
	}
	if !maps.Equal(got, want) {
		t.Errorf("propertyKeys = %v, want %v", got, want)
	}
}

// addInstants adds to shifted, for each event property m holds, the instant, in Unix milliseconds,
// of every Timestamp under it. A Timestamp outside a property, such as occur_time, is in no Struct
// a read answers.
func addInstants(shifted map[compare.Prop]map[int64]bool, m protoreflect.Message) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap() && fd.MapValue().Message() != nil && (fd.Name() == "auto_properties" || fd.Name() == "custom_properties"):
			v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
				p := compare.Prop{Field: string(fd.Name()), Key: k.String()}
				eachTimestamp(mv.Message(), func(ms int64) {
					if shifted[p] == nil {
						shifted[p] = map[int64]bool{}
					}
					shifted[p][ms] = true
				})
				return true
			})
		default:
			eachMessage(fd, v, func(sub protoreflect.Message) { addInstants(shifted, sub) })
		}
		return true
	})
}

// eachTimestamp calls f with the instant, in Unix milliseconds, of every Timestamp m holds.
func eachTimestamp(m protoreflect.Message, f func(int64)) {
	if m.Descriptor().FullName() == "google.protobuf.Timestamp" {
		fields := m.Descriptor().Fields()
		f(time.Unix(m.Get(fields.ByNumber(1)).Int(), m.Get(fields.ByNumber(2)).Int()).UnixMilli())
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		eachMessage(fd, v, func(sub protoreflect.Message) { eachTimestamp(sub, f) })
		return true
	})
}

// eachMessage calls f with each message v, a value of field fd, holds directly: itself, a list's
// items or a map's values.
func eachMessage(fd protoreflect.FieldDescriptor, v protoreflect.Value, f func(protoreflect.Message)) {
	switch {
	case fd.IsMap():
		if fd.MapValue().Message() != nil {
			v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
				f(mv.Message())
				return true
			})
		}
	case fd.IsList():
		if fd.Message() != nil {
			for i := range v.List().Len() {
				f(v.List().Get(i).Message())
			}
		}
	case fd.Message() != nil:
		f(v.Message())
	}
}

// The replay moves every Timestamp a request holds; a read answers those under an event property
// as strings, each property its own.
func TestAddInstants(t *testing.T) {
	m := dynamicpb.NewMessage((&eventsv1.BatchCreateRequest{}).ProtoReflect().Descriptor())
	if err := protojson.Unmarshal([]byte(`{"events":[`+
		`{"occurTime":"2026-12-07T10:00:00.123456Z","customProperties":{"at":{"timestampValue":"2026-12-01T00:00:00.123456Z"},"label":{"stringValue":"2026-12-02T00:00:00Z"}},`+
		`"autoProperties":{"$seen":{"timestampValue":"2026-12-03T00:00:00Z"}}},`+
		`{"occurTime":"2026-12-07T11:00:00Z","customProperties":{"at":{"timestampValue":"2026-12-05T00:00:00Z"}}}]}`), m); err != nil {
		t.Fatal(err)
	}
	got := map[compare.Prop]map[int64]bool{}
	addInstants(got, m)
	ms := func(vs ...string) map[int64]bool {
		out := map[int64]bool{}
		for _, v := range vs {
			at, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				t.Fatal(err)
			}
			out[at.UnixMilli()] = true
		}
		return out
	}
	want := map[compare.Prop]map[int64]bool{
		{Field: "custom_properties", Key: "at"}:  ms("2026-12-01T00:00:00.123Z", "2026-12-05T00:00:00Z"),
		{Field: "auto_properties", Key: "$seen"}: ms("2026-12-03T00:00:00Z"),
	}
	if !maps.EqualFunc(got, want, maps.Equal) {
		t.Errorf("addInstants = %v, want %v", got, want)
	}
}

// The read-back holds the stores to the events as the replay sent them: a value hosted minted
// that a request sent back is the candidate's, while a Timestamp stays as captured, since the
// read-back moves it itself.
func TestExpectedSwaps(t *testing.T) {
	reg, err := protoset.NewRegistry(protoset.FromFiles(eventsv1.File_sdk_events_v1_events_proto))
	if err != nil {
		t.Fatal(err)
	}
	json := http.Header{"Content-Type": {"application/json"}}
	body := `{"events":[{"eventId":"00000000-0000-4000-8000-000000000001","kind":"page_view","distinctId":"run-u1",` +
		`"occurTime":"2026-12-08T10:00:00Z","customProperties":{"viewed":{"stringValue":"hosted-p1"}}}]}`
	c := &capture.Capture{Exchanges: []capture.Exchange{{
		Request:  capture.Request{Method: http.MethodPost, Path: "/sdk.events.v1.EventsService/BatchCreate", Header: json, Body: []byte(body)},
		Response: capture.Response{Status: http.StatusOK, Header: json, Body: []byte(`{"accepted":1}`)},
	}}}
	out, err := expect.FromCapture(c, reg)
	if err != nil {
		t.Fatal(err)
	}
	r := &replay{c: c, reg: reg, out: out, swap: map[string]string{"hosted-p1": "candidate-p1"}}
	got, err := r.expected()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Accepted) != 1 {
		t.Fatalf("expected %d accepted events, want 1", len(got.Accepted))
	}
	sent := protojson.Format(got.Accepted[0].Msg)
	for _, want := range []string{`"candidate-p1"`, `"2026-12-08T10:00:00Z"`} {
		if !strings.Contains(sent, want) {
			t.Errorf("expected event %s, want it holding %s", sent, want)
		}
	}
	if !bytes.Equal(c.Exchanges[0].Request.Body, []byte(body)) {
		t.Errorf("the capture's request changed to %s", c.Exchanges[0].Request.Body)
	}
}

// A Delete names its profile by an ID an earlier answer carried, which the replay sends as the
// candidate's: the erasure the capture asserts stays, though the swapped request names an ID no
// hosted answer did.
func TestExpectedKeepsErasures(t *testing.T) {
	reg, err := protoset.NewRegistry(protoset.FromFiles(eventsv1.File_sdk_events_v1_events_proto, profilesv1.File_shared_profiles_v1_profiles_proto))
	if err != nil {
		t.Fatal(err)
	}
	json := http.Header{"Content-Type": {"application/json"}}
	post := func(path, req, resp string) capture.Exchange {
		return capture.Exchange{
			Request:  capture.Request{Method: http.MethodPost, Path: path, Header: json, Body: []byte(req)},
			Response: capture.Response{Status: http.StatusOK, Header: json, Body: []byte(resp)},
		}
	}
	c := &capture.Capture{Exchanges: []capture.Exchange{
		post("/sdk.events.v1.EventsService/BatchCreate", `{"events":[{"eventId":"00000000-0000-4000-8000-000000000001",`+
			`"kind":"page_view","distinctId":"run-u1","occurTime":"2026-12-08T10:00:00Z"}]}`, `{"accepted":1}`),
		post("/shared.profiles.v1.ProfilesService/GetByExternalId", `{"externalId":"run-u1"}`,
			`{"profile":{"id":"hosted-p1","externalId":"run-u1"}}`),
		post("/shared.profiles.v1.ProfilesService/Delete", `{"id":"hosted-p1"}`, `{}`),
	}}
	out, err := expect.FromCapture(c, reg)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Erased) != 1 {
		t.Fatalf("the capture erased %v, want run-u1", out.Erased)
	}
	r := &replay{c: c, reg: reg, out: out, swap: map[string]string{"hosted-p1": "candidate-p1"}}
	got, err := r.expected()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Erased) != 1 || got.Erased[0].ExternalID != "run-u1" || got.Erased[0].Exchange != 2 {
		t.Errorf("expected erasures %v, want run-u1's at exchange 2", got.Erased)
	}
	if len(got.Accepted) != 1 || got.Accepted[0].Exchange != 0 || got.Accepted[0].Index != 0 {
		t.Errorf("expected accepted %v, want exchange 0's event 0", got.Accepted)
	}
}
