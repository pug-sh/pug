package expect_test

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/expect"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

const (
	batchCreate       = "/sdk.events.v1.EventsService/BatchCreate"
	identify          = "/sdk.profiles.v1.ProfilesSDKService/Identify"
	batchIdentify     = "/sdk.profiles.v1.ProfilesSDKService/BatchIdentify"
	getByExternalID   = "/shared.profiles.v1.ProfilesService/GetByExternalId"
	listProfiles      = "/shared.profiles.v1.ProfilesService/List"
	deleteProfile     = "/shared.profiles.v1.ProfilesService/Delete"
	deleteDataSubject = "/shared.profiles.v1.ProfilesService/DeleteDataSubject"
)

func registry(t *testing.T) *protoset.Registry {
	t.Helper()
	r, err := protoset.NewRegistry(protoset.FromFiles(
		eventsv1.File_sdk_events_v1_events_proto,
		sdkprofilesv1.File_sdk_profiles_v1_profiles_proto,
		profilesv1.File_shared_profiles_v1_profiles_proto,
	))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// post is a unary JSON request to path and the answer it got.
func post(path, body string, resp capture.Response) capture.Exchange {
	return capture.Exchange{
		Request: capture.Request{Method: http.MethodPost, Path: path,
			Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body)},
		Response: resp,
	}
}

// answer is a unary JSON answer that succeeded.
func answer(body string) capture.Response {
	return capture.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body)}
}

func refused(status int, code string) capture.Response {
	return capture.Response{Status: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: []byte(`{"code":"` + code + `","message":"no"}`)}
}

// frames is a streaming JSON answer that succeeded.
func frames(msgs ...string) capture.Response {
	es := make([]capture.Envelope, 0, len(msgs)+1)
	for _, m := range msgs {
		es = append(es, capture.Envelope{Data: []byte(m)})
	}
	es = append(es, capture.Envelope{Flags: capture.FlagEndStream, Data: []byte(`{}`)})
	return capture.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/connect+json"}},
		Body: capture.JoinEnvelopes(es)}
}

// batch is a BatchCreate body of n page_view events. The events at the indexes in marked carry
// the marker that says the check sent them to be refused.
func batch(n int, marked ...int) string {
	evs := make([]string, n)
	for i := range evs {
		props := ""
		if slices.Contains(marked, i) {
			props = `,"customProperties":{"sdkcheck_expect":{"stringValue":"refused"}}`
		}
		evs[i] = fmt.Sprintf(`{"eventId":"00000000-0000-4000-8000-%012d","kind":"page_view","distinctId":"run-u1",`+
			`"occurTime":"2026-12-08T10:00:00Z"%s}`, i, props)
	}
	return `{"events":[` + strings.Join(evs, ",") + `]}`
}

func outcome(t *testing.T, exchanges ...capture.Exchange) expect.Outcome {
	t.Helper()
	o, err := expect.FromCapture(&capture.Capture{Exchanges: exchanges}, registry(t))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// indexes lists each event's place in its batch, and checks every event names its exchange.
func indexes(t *testing.T, es []expect.Event, exchange int) []int {
	t.Helper()
	out := []int{}
	for _, e := range es {
		if e.Exchange != exchange {
			t.Errorf("event %d names exchange %d, want %d", e.Index, e.Exchange, exchange)
		}
		if got := e.Msg.Descriptor().FullName(); got != "sdk.events.v1.Event" {
			t.Errorf("event %d is a %s", e.Index, got)
		}
		out = append(out, e.Index)
	}
	return out
}

func wantProblems(t *testing.T, got, want []string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got == nil {
		got = []string{}
	}
	if !slices.Equal(got, want) {
		t.Errorf("problems:\n got %q\nwant %q", got, want)
	}
}

func TestRefusedAccounting(t *testing.T) {
	where := "exchange 0 (POST " + batchCreate + "): "
	for _, tc := range []struct {
		name, answer string
		marked       []int // the batch's refused events; event 2 when nil
		accepted     []int
		problems     []string
	}{
		{
			name: "refused as invalid",
			answer: `{"accepted":2,"dropped":1,"droppedByReason":{"invalid_event":1},` +
				`"invalidEvents":[{"index":2,"violations":["event.kind: value length must be at most 256 characters"]}]}`,
			accepted: []int{0, 1},
		},
		{
			// The server lists an event that breaks a rule before anything else can drop it, so
			// this drop wasn't the refusal, and the refused event went unchecked.
			name:     "a drop the answer doesn't list beside the refused event",
			answer:   `{"accepted":2,"dropped":1,"droppedByReason":{"salt_unavailable":1}}`,
			accepted: []int{0, 1},
			problems: []string{
				where + "the refused event wasn't listed invalid (event 2)",
				where + "1 event dropped without being listed invalid (dropped_by_reason: salt_unavailable=1)",
			},
		},
		{
			name:     "several refused events accepted",
			answer:   `{"accepted":3}`,
			marked:   []int{0, 2},
			accepted: []int{1},
			problems: []string{where + "2 of the refused events were accepted (events 0, 2)"},
		},
		{
			name:     "several refused events beside a drop the answer doesn't list",
			answer:   `{"accepted":2,"dropped":1,"droppedByReason":{"salt_unavailable":1}}`,
			marked:   []int{0, 2},
			accepted: []int{1},
			problems: []string{
				where + "2 of the refused events weren't listed invalid (events 0, 2)",
				where + "1 event dropped without being listed invalid (dropped_by_reason: salt_unavailable=1)",
			},
		},
		{
			name: "an unmarked event invalid",
			answer: `{"accepted":1,"dropped":2,"droppedByReason":{"invalid_event":2},"invalidEvents":[` +
				`{"index":0,"violations":["event.kind: does not match regex pattern","event.occur_time: value is required"]},` +
				`{"index":2,"violations":["event.kind: too long"]}]}`,
			accepted: []int{1},
			problems: []string{where + "event 0 refused: event.kind: does not match regex pattern; event.occur_time: value is required"},
		},
		{
			name:     "the refused event accepted",
			answer:   `{"accepted":3}`,
			accepted: []int{0, 1},
			problems: []string{where + "the refused event was accepted (event 2)"},
		},
		{
			name: "an unmarked event dropped",
			answer: `{"accepted":1,"dropped":2,"droppedByReason":{"invalid_event":1,"salt_unavailable":1},` +
				`"invalidEvents":[{"index":2,"violations":["event.kind: too long"]}]}`,
			accepted: []int{0, 1},
			problems: []string{where + "1 event dropped without being listed invalid (dropped_by_reason: invalid_event=1, salt_unavailable=1)"},
		},
		{
			name: "counts that don't add up",
			answer: `{"accepted":1,"dropped":1,"droppedByReason":{"invalid_event":1},` +
				`"invalidEvents":[{"index":2,"violations":["event.kind: too long"]}]}`,
			accepted: []int{0, 1},
			problems: []string{where + "the answer counts 1 accepted and 1 dropped of 3 events"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marked := tc.marked
			if marked == nil {
				marked = []int{2}
			}
			o := outcome(t, post(batchCreate, batch(3, marked...), answer(tc.answer)))
			if got := indexes(t, o.Accepted, 0); !slices.Equal(got, tc.accepted) {
				t.Errorf("accepted events %v, want %v", got, tc.accepted)
			}
			if got := indexes(t, o.Refused, 0); !slices.Equal(got, marked) {
				t.Errorf("refused events %v, want %v", got, marked)
			}
			wantProblems(t, o.Problems, tc.problems)
		})
	}
}

func TestRequestFailures(t *testing.T) {
	challenge := capture.Response{Status: http.StatusForbidden,
		Header: http.Header{"Content-Type": {"text/html"}, "Cf-Mitigated": {"challenge"}}, Body: []byte("<html>")}
	preflight := capture.Exchange{
		Request:  capture.Request{Method: http.MethodOptions, Path: batchCreate, Header: http.Header{"Origin": {"http://localhost:8080"}}},
		Response: capture.Response{Status: http.StatusNoContent, Header: http.Header{"Access-Control-Allow-Origin": {"*"}}},
	}
	o := outcome(t,
		preflight,
		post(batchCreate, batch(2), refused(http.StatusBadRequest, "invalid_argument")),
		post(batchCreate, batch(2), challenge),
		post(identify, `{"externalId":"run-a"}`, refused(http.StatusServiceUnavailable, "unavailable")),
	)
	wantProblems(t, o.Problems, []string{
		"exchange 1 (POST " + batchCreate + "): answered invalid_argument (HTTP 400)",
		"exchange 2 (POST " + batchCreate + "): Cloudflare challenged the runner (HTTP 403, cf-mitigated: challenge)",
		"exchange 3 (POST " + identify + "): answered unavailable (HTTP 503)",
	})
	if len(o.Accepted)+len(o.Refused)+len(o.Identified) != 0 {
		t.Errorf("a failed request yielded events or identifies: %+v", o)
	}
}

func TestIdentified(t *testing.T) {
	o := outcome(t,
		post(identify, `{"externalId":"run-a","anonymousId":"anon-1","traits":{"plan":"pro"}}`, answer(`{}`)),
		post(batchIdentify, `{"identifies":[{"externalId":"run-b","traits":{"n":2}},{"externalId":"cookieless-x"}]}`,
			answer(`{"accepted":1,"invalidIdentifies":[{"index":1,"violations":["external_id: must not start with the reserved 'cookieless-' prefix"]}]}`)),
		post(batchIdentify, `{"identifies":[{"externalId":"run-c"}]}`, answer(`{}`)),
	)
	wantProblems(t, o.Problems, []string{
		"exchange 1 (POST " + batchIdentify + "): identify 1 refused: external_id: must not start with the reserved 'cookieless-' prefix",
		"exchange 2 (POST " + batchIdentify + "): the answer counts 0 accepted and 0 invalid of 1 identifies",
	})
	if len(o.Identified) != 3 {
		t.Fatalf("identified %+v, want run-a, run-b and run-c", o.Identified)
	}
	a, b := o.Identified[0], o.Identified[1]
	if a.Exchange != 0 || a.ExternalID != "run-a" || a.AnonymousID != "anon-1" || a.Traits.GetFields()["plan"].GetStringValue() != "pro" {
		t.Errorf("first identify %+v", a)
	}
	if b.Exchange != 1 || b.ExternalID != "run-b" || b.AnonymousID != "" || b.Traits.GetFields()["n"].GetNumberValue() != 2 {
		t.Errorf("second identify %+v", b)
	}
}

// accepted is an erasure's answer, carrying the request id the server gave it.
func accepted(requestID string) capture.Response {
	return answer(`{"requestId":"` + requestID + `","status":"COMPLIANCE_REQUEST_STATUS_PENDING"}`)
}

func TestErasedByID(t *testing.T) {
	o := outcome(t,
		post(identify, `{"externalId":"run-erase","anonymousId":"anon-9"}`, answer(`{}`)),
		post(deleteProfile, `{"id":"p-listed"}`, accepted("r1")), // before any answer carried p-listed
		post(getByExternalID, `{"externalId":"run-erase"}`, answer(`{"profile":{"id":"p-erase","externalId":"run-erase"}}`)),
		post(listProfiles, `{}`, frames(`{"profiles":[{"id":"p-listed","externalId":"run-listed"},{"id":"anon-3"}]}`)),
		post(deleteProfile, `{"id":"p-erase"}`, accepted("r4")),
		post(deleteProfile, `{"id":"p-listed"}`, accepted("r5")),
		post(deleteDataSubject, `{"externalId":"run-gone"}`, accepted("r6")),
		post(deleteProfile, `{"id":"p-unknown"}`, accepted("r7")),
		post(deleteDataSubject, `{"externalId":"run-kept"}`, refused(http.StatusServiceUnavailable, "unavailable")),
		post(deleteProfile, `{"id":"anon-3"}`, accepted("r9")),
		post(identify, `{"externalId":"run-kept","anonymousId":"anon-2"}`, answer(`{}`)),
	)
	want := []expect.Erasure{
		{Exchange: 4, ExternalID: "run-erase", RequestID: "r4"},
		{Exchange: 5, ExternalID: "run-listed", RequestID: "r5"},
		{Exchange: 6, ExternalID: "run-gone", RequestID: "r6"},
	}
	if !slices.Equal(o.Erased, want) {
		t.Errorf("erased %+v, want %+v", o.Erased, want)
	}
	wantProblems(t, o.Problems, []string{
		"exchange 1 (POST " + deleteProfile + "): Delete names profile \"p-listed\", which no earlier answer carried, so its erasure can't be checked",
		"exchange 7 (POST " + deleteProfile + "): Delete names profile \"p-unknown\", which no earlier answer carried, so its erasure can't be checked",
		"exchange 8 (POST " + deleteDataSubject + "): answered unavailable (HTTP 503)",
		"exchange 9 (POST " + deleteProfile + "): Delete names profile \"anon-3\", which has no external ID, so its erasure can't be checked",
	})
	// Erasure follows an identify's merge, so the anonymous ID's events go with the profile; a
	// profile nobody erased keeps its anonymous ID's.
	if got, want := slices.Sorted(maps.Keys(o.ErasedIDs())), []string{"anon-9", "run-erase", "run-gone", "run-listed"}; !slices.Equal(got, want) {
		t.Errorf("erased IDs %q, want %q", got, want)
	}
}

// An answer without a request id leaves verify nothing to ask when the erasure finished. The
// erasure still counts, so the profile's events aren't expected back.
func TestErasureWithoutRequestID(t *testing.T) {
	pending := answer(`{"status":"COMPLIANCE_REQUEST_STATUS_PENDING"}`)
	o := outcome(t,
		post(deleteDataSubject, `{"externalId":"run-x"}`, pending),
		post(getByExternalID, `{"externalId":"run-y"}`, answer(`{"profile":{"id":"p-y","externalId":"run-y"}}`)),
		post(deleteProfile, `{"id":"p-y"}`, pending),
	)
	want := []expect.Erasure{
		{Exchange: 0, ExternalID: "run-x"},
		{Exchange: 2, ExternalID: "run-y"},
	}
	if !slices.Equal(o.Erased, want) {
		t.Errorf("erased %+v, want %+v", o.Erased, want)
	}
	wantProblems(t, o.Problems, []string{
		"exchange 0 (POST " + deleteDataSubject + "): the erasure's answer carries no request id, so its completion can't be checked",
		"exchange 2 (POST " + deleteProfile + "): the erasure's answer carries no request id, so its completion can't be checked",
	})
	if got, want := slices.Sorted(maps.Keys(o.ErasedIDs())), []string{"run-x", "run-y"}; !slices.Equal(got, want) {
		t.Errorf("erased IDs %q, want %q", got, want)
	}
}

func TestUnreadableCapture(t *testing.T) {
	c := &capture.Capture{Exchanges: []capture.Exchange{post(batchCreate, batch(1), answer(`{"accepted":1}`))}}
	noEvents, err := protoset.NewRegistry(protoset.FromFiles(profilesv1.File_shared_profiles_v1_profiles_proto))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := expect.FromCapture(c, noEvents); err == nil || !strings.Contains(err.Error(), "exchange 0 (POST "+batchCreate+")") {
		t.Errorf("descriptors without the events service: err = %v, want one naming exchange 0", err)
	}
	c.Exchanges[0].Request.Body = []byte(`{"events":"not a list"}`)
	if _, err := expect.FromCapture(c, registry(t)); err == nil || !strings.Contains(err.Error(), "decode the request") {
		t.Errorf("a request that doesn't decode: err = %v", err)
	}
}
