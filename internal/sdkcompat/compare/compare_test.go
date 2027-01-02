package compare_test

import (
	"bytes"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"google.golang.org/protobuf/reflect/protoreflect"

	protocolv1 "github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/compare"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

const (
	batchCreate   = "/sdk.events.v1.EventsService/BatchCreate"
	batchIdentify = "/sdk.profiles.v1.ProfilesSDKService/BatchIdentify"
	identify      = "/sdk.profiles.v1.ProfilesSDKService/Identify"
	explorer      = "/shared.activity.v1.ActivityService/GetEventExplorer"
	getProfile    = "/shared.profiles.v1.ProfilesService/Get"
	listProfiles  = "/shared.profiles.v1.ProfilesService/List"
	getDeletion   = "/shared.profiles.v1.ProfilesService/GetDeletionRequest"
	checkCompat   = "/public.protocol.v1.ProtocolService/CheckCompatibility"
)

func registry(t *testing.T) *protoset.Registry {
	t.Helper()
	r, err := protoset.NewRegistry(protoset.FromFiles(
		eventsv1.File_sdk_events_v1_events_proto,
		sdkprofilesv1.File_sdk_profiles_v1_profiles_proto,
		profilesv1.File_shared_profiles_v1_profiles_proto,
		activityv1.File_shared_activity_v1_activity_proto,
		protocolv1.File_public_protocol_v1_protocol_proto,
	))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// answer is a unary JSON answer.
func answer(status int, body string) capture.Response {
	return capture.Response{Status: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body)}
}

func refused(status int, code string) capture.Response {
	return answer(status, `{"code":"`+code+`","message":"no"}`)
}

// frames is a streaming JSON answer that succeeded.
func frames(msgs ...string) capture.Response {
	es := make([]capture.Envelope, 0, len(msgs)+1)
	for _, m := range msgs {
		es = append(es, capture.Envelope{Data: []byte(m)})
	}
	es = append(es, capture.Envelope{Flags: capture.FlagEndStream, Data: []byte(`{}`)})
	return capture.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/connect+json"}}, Body: capture.JoinEnvelopes(es)}
}

// check compares got with hosted's answer to a POST to path, and holds every problem to the
// message shape.
func check(t *testing.T, r *protoset.Registry, path string, hosted, got capture.Response, run compare.Run) []string {
	t.Helper()
	return checkRequest(t, r, capture.Request{Method: http.MethodPost, Path: path, Header: http.Header{}}, hosted, got, run)
}

// checkRequest is check for a request whose own message the comparison reads.
func checkRequest(t *testing.T, r *protoset.Registry, req capture.Request, hosted, got capture.Response, run compare.Run) []string {
	t.Helper()
	var m protoreflect.MethodDescriptor
	if md, err := r.Method(req.Path); err == nil {
		m = md
	}
	problems := compare.Exchange(m, r, capture.Exchange{Request: req, Response: hosted}, got, run)
	for _, p := range problems {
		if !strings.HasPrefix(p, "hosted answered ") || !strings.Contains(p, "; the candidate answered ") {
			t.Errorf("problem %q doesn't start \"hosted answered ...; the candidate answered ...\"", p)
		}
	}
	return problems
}

func TestCodes(t *testing.T) {
	for _, code := range []string{"invalid_argument", "not_found", "already_exists", "permission_denied", "failed_precondition", "unimplemented", "unauthenticated"} {
		if got := compare.ClassOf(code); got != compare.Drop {
			t.Errorf("ClassOf(%q) = %v, want Drop", code, got)
		}
	}
	for _, code := range []string{"unavailable", "internal", "unknown", "resource_exhausted", "deadline_exceeded", "aborted", "canceled"} {
		if got := compare.ClassOf(code); got != compare.Retry {
			t.Errorf("ClassOf(%q) = %v, want Retry", code, got)
		}
	}
	if got := compare.ClassOf(""); got != compare.Success {
		t.Errorf("ClassOf(\"\") = %v, want Success", got)
	}

	ok := answer(http.StatusOK, `{}`)
	cases := []struct {
		name        string
		hosted, got capture.Response
		want        []string
	}{
		{"a success stays one", ok, ok, nil},
		{"another HTTP status", ok, answer(http.StatusAccepted, `{}`),
			[]string{"hosted answered success (HTTP 200); the candidate answered success (HTTP 202)"}},
		{"a drop becomes a success", refused(400, "invalid_argument"), ok, nil},
		{"a drop becomes another drop", refused(400, "invalid_argument"), refused(400, "failed_precondition"), nil},
		{"a drop becomes a retry", refused(400, "invalid_argument"), refused(503, "unavailable"),
			[]string{"hosted answered invalid_argument (HTTP 400), which SDKs drop; the candidate answered unavailable (HTTP 503), which SDKs retry"}},
		{"a retry becomes a drop", refused(503, "unavailable"), refused(404, "not_found"),
			[]string{"hosted answered unavailable (HTTP 503), which SDKs retry; the candidate answered not_found (HTTP 404), which SDKs drop"}},
		{"a retry becomes another retry", refused(503, "unavailable"), refused(500, "internal"), nil},
		{"a retry becomes a success", refused(503, "unavailable"), ok, nil},
		{"a success becomes a drop", ok, refused(400, "invalid_argument"),
			[]string{"the candidate answered invalid_argument (HTTP 400), which SDKs drop"}},
		{"a success becomes a retry", ok, refused(503, "unavailable"),
			[]string{"the candidate answered unavailable (HTTP 503), which SDKs retry"}},
		{"a proxy's error page", ok, capture.Response{Status: 502, Header: http.Header{"Content-Type": {"text/html"}}, Body: []byte("<html>")},
			[]string{"the candidate answered unavailable (HTTP 502), which SDKs retry"}},
	}
	r := registry(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want(t, check(t, r, identify, tc.hosted, tc.got, compare.Run{}), tc.want)
		})
	}
}

// want holds problems to one part of each wanted problem, in order.
func want(t *testing.T, problems, parts []string) {
	t.Helper()
	if len(problems) != len(parts) {
		t.Errorf("problems = %q, want %d: %q", problems, len(parts), parts)
		return
	}
	for i, p := range parts {
		if !strings.Contains(problems[i], p) {
			t.Errorf("problem %d = %q, want it to contain %q", i, problems[i], p)
		}
	}
}

func TestBatchCreate(t *testing.T) {
	const secondInvalid = `{"accepted":2,"dropped":1,"droppedByReason":{"invalid_event":1},"invalidEvents":[{"index":1}]}`
	cases := []struct {
		name        string
		hosted, got string
		want        []string
	}{
		{"the same", `{"accepted":2}`, `{"accepted":2}`, nil},
		// The invalid_event count rises too, but the event's own problem names it.
		{"an accepted event becomes invalid", `{"accepted":2}`,
			`{"accepted":1,"dropped":1,"droppedByReason":{"invalid_event":1},"invalidEvents":[{"index":1,"violations":["event.kind: bad"]}]}`,
			[]string{"hosted answered event 1 as valid; the candidate answered it invalid: event.kind: bad",
				"hosted answered 2 accepted; the candidate answered 1"}},
		{"another event becomes invalid", secondInvalid,
			`{"accepted":2,"dropped":1,"droppedByReason":{"invalid_event":1},"invalidEvents":[{"index":2}]}`,
			[]string{"hosted answered event 2 as valid; the candidate answered it invalid"}},
		{"an invalid event becomes accepted", secondInvalid, `{"accepted":3}`, nil},
		{"more invalid events than listed", secondInvalid,
			`{"accepted":2,"dropped":2,"droppedByReason":{"invalid_event":2},"invalidEvents":[{"index":1}]}`,
			[]string{"hosted answered 1 dropped as invalid_event; the candidate answered 2"}},
		{"an invalid event is dropped for another reason", secondInvalid,
			`{"accepted":2,"dropped":1,"droppedByReason":{"salt_unavailable":1}}`,
			[]string{"hosted answered 0 dropped as salt_unavailable; the candidate answered 1"}},
		{"more dropped for a reason", `{"accepted":1,"dropped":1,"droppedByReason":{"day_out_of_range":1}}`,
			`{"dropped":2,"droppedByReason":{"day_out_of_range":2}}`,
			[]string{"hosted answered 1 dropped as day_out_of_range; the candidate answered 2",
				"hosted answered 1 accepted; the candidate answered 0"}},
		{"fewer dropped for a reason", `{"accepted":1,"dropped":1,"droppedByReason":{"day_out_of_range":1}}`, `{"accepted":2}`, nil},
		{"fewer accepted", `{"accepted":2}`, `{"accepted":1}`, []string{"hosted answered 2 accepted; the candidate answered 1"}},
	}
	r := registry(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want(t, check(t, r, batchCreate, answer(200, tc.hosted), answer(200, tc.got), compare.Run{}), tc.want)
		})
	}
}

func TestBatchIdentify(t *testing.T) {
	cases := []struct {
		name        string
		hosted, got string
		want        []string
	}{
		{"the same", `{"accepted":2}`, `{"accepted":2}`, nil},
		{"an accepted identify becomes invalid", `{"accepted":2}`, `{"accepted":1,"invalidIdentifies":[{"index":0,"violations":["external_id: bad"]}]}`,
			[]string{"hosted answered identify 0 as valid; the candidate answered it invalid: external_id: bad",
				"hosted answered 2 accepted; the candidate answered 1"}},
		{"another identify becomes invalid", `{"accepted":1,"invalidIdentifies":[{"index":1}]}`, `{"accepted":1,"invalidIdentifies":[{"index":0}]}`,
			[]string{"hosted answered identify 0 as valid; the candidate answered it invalid"}},
		{"an invalid identify becomes accepted", `{"accepted":1,"invalidIdentifies":[{"index":0}]}`, `{"accepted":2}`, nil},
		{"fewer accepted", `{"accepted":2}`, `{"accepted":1}`, []string{"hosted answered 2 accepted; the candidate answered 1"}},
	}
	r := registry(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want(t, check(t, r, batchIdentify, answer(200, tc.hosted), answer(200, tc.got), compare.Run{}), tc.want)
		})
	}
}

// props adds to m, or a new set for nil, the properties of field under keys.
func props(m map[compare.Prop]bool, field string, keys ...string) map[compare.Prop]bool {
	if m == nil {
		m = map[compare.Prop]bool{}
	}
	for _, k := range keys {
		m[compare.Prop{Field: field, Key: k}] = true
	}
	return m
}

func set(keys ...string) map[string]bool {
	m := map[string]bool{}
	for _, k := range keys {
		m[k] = true
	}
	return m
}

func TestReads(t *testing.T) {
	run := compare.Run{
		ID:   "run7f3a",
		Sent: set("e1", "$pageview", "u1", "run7f3a-profile-1", "pro", "2026-12-07T10:00:00Z", "candidate-p1"),
		PropertyKeys: props(props(nil, "custom_properties", "sdkcheck_run", "plan", "seats", "at", "label", "viewed"),
			compare.Traits, "plan", "viewed", "$city"),
		Shift: 49 * time.Hour,
		Shifted: map[compare.Prop]map[int64]bool{
			{Field: "custom_properties", Key: "at"}: instants(t, "2026-12-07T10:00:00.123Z", "2026-12-07T10:00:00Z"),
		},
		Swap: map[string]string{"hosted-p1": "candidate-p1"},
	}
	other := `{"eventId":"o1","kind":"$pageview","customProperties":{"sdkcheck_run":"run0000"}}`
	event := func(custom string) string {
		return `{"eventId":"e1","kind":"$pageview","distinctId":"u1","occurTime":"2026-12-07T10:00:00Z",` +
			`"autoProperties":{"$browser":"Chrome","$geo_country":"US"},"customProperties":{"sdkcheck_run":"run7f3a"` + custom + `}}`
	}
	events := func(items ...string) capture.Response {
		return answer(200, `{"events":[`+strings.Join(items, ",")+`]}`)
	}
	profile := func(fields string) capture.Response {
		return answer(200, `{"profile":{"externalId":"run7f3a-profile-1"`+fields+`}}`)
	}
	cases := []struct {
		name        string
		path        string
		hosted, got capture.Response
		fails       string // a part of the one problem wanted, "" for none
	}{
		{name: "another run's item, missing", path: explorer,
			hosted: events(other, event("")), got: events(event(""))},
		{name: "this run's item, missing", path: explorer,
			hosted: events(other, event("")), got: events(other),
			fails: `hosted answered events[1] with custom_properties["sdkcheck_run"]="run7f3a", distinct_id="u1", event_id="e1", kind="$pageview"`},
		{name: "this run's items, reordered", path: explorer,
			hosted: events(event(""), other), got: events(other, `{"brandNewField":"x",`+event("")[1:])},
		{name: "derived values differ", path: explorer,
			hosted: events(event("")),
			got: events(`{"eventId":"e1","kind":"$pageview","distinctId":"u1","occurTime":"2026-12-09T11:00:00Z",` +
				`"autoProperties":{"$browser":"Firefox"},"customProperties":{"sdkcheck_run":"run7f3a"}}`)},
		// The server derived $pathname from a URL the run sent: it carries the run ID, but the
		// key $pathname is the server's, so a candidate may derive it differently.
		{name: "a derived value with the run ID in it differs", path: explorer,
			hosted: events(`{"eventId":"e1","autoProperties":{"$pathname":"/run7f3a"},"customProperties":{"sdkcheck_run":"run7f3a"}}`),
			got:    events(`{"eventId":"e1","autoProperties":{"$pathname":"/run7f3a/"},"customProperties":{"sdkcheck_run":"run7f3a"}}`)},
		{name: "derived profile values differ", path: getProfile,
			hosted: profile(`,"id":"p1","projectId":"j1","createTime":"2026-12-07T10:00:00Z","activity":{"country":"US","browser":"Chrome"},"properties":{"$browser":"Chrome","plan":"pro"}`),
			got:    profile(`,"id":"p9","projectId":"j9","createTime":"2026-12-09T11:00:00Z","activity":{"browser":"Firefox"},"properties":{"plan":"pro"}`)},
		{name: "a string the run wrote, changed", path: getDeletion,
			hosted: answer(200, `{"requestId":"d1","externalId":"run7f3a-profile-1","profileId":"p1","status":"COMPLIANCE_REQUEST_STATUS_COMPLETED"}`),
			got:    answer(200, `{"requestId":"d9","externalId":"run7f3a-profile-2","profileId":"p9","status":"COMPLIANCE_REQUEST_STATUS_COMPLETED"}`),
			fails:  `hosted answered external_id "run7f3a-profile-1"; the candidate answered "run7f3a-profile-2"`},
		{name: "a trait the run wrote, changed", path: getProfile,
			hosted: profile(`,"properties":{"plan":"pro"}`), got: profile(`,"properties":{"plan":"free"}`),
			fails: `hosted answered profile.properties["plan"] "pro"; the candidate answered "free"`},
		{name: "a trait the run wrote, gone", path: getProfile,
			hosted: profile(`,"properties":{"plan":"pro"}`), got: profile(``),
			fails: `hosted answered profile.properties["plan"] "pro"; the candidate answered none`},
		{name: "this run's profile, gone", path: getProfile,
			hosted: profile(``), got: answer(200, `{}`),
			fails: `hosted answered profile with external_id="run7f3a-profile-1"; the candidate answered none`},
		{name: "a number changed", path: explorer,
			hosted: events(event(`,"seats":3`)), got: events(event(`,"seats":4`)),
			fails: `hosted answered events[0].custom_properties["seats"] 3; the candidate answered 4`},
		{name: "a number became a string", path: explorer,
			hosted: events(event(`,"seats":3`)), got: events(event(`,"seats":"3"`)),
			fails: `hosted answered events[0].custom_properties["seats"] 3; the candidate answered "3"`},
		{name: "a timestamp moved by the shift", path: explorer,
			hosted: events(event(`,"at":"2026-12-07T10:00:00.123Z"`)), got: events(event(`,"at":"2026-12-09T11:00:00.123Z"`))},
		{name: "a timestamp moved by more", path: explorer,
			hosted: events(event(`,"at":"2026-12-07T10:00:00.123Z"`)), got: events(event(`,"at":"2026-12-09T11:00:01.123Z"`)),
			fails: `hosted answered events[0].custom_properties["at"] "2026-12-07T10:00:00.123Z"; the candidate answered "2026-12-09T11:00:01.123Z"`},
		{name: "a timestamp the run sent as a string, unmoved", path: explorer,
			hosted: events(event(`,"label":"2026-12-07T10:00:00Z"`)), got: events(event(`,"label":"2026-12-07T10:00:00Z"`))},
		// The run sent back a profile ID hosted minted, which the replay sent as the candidate's.
		{name: "a value the replay swapped, as swapped", path: explorer,
			hosted: events(event(`,"viewed":"hosted-p1"`)), got: events(event(`,"viewed":"candidate-p1"`))},
		{name: "a value the replay swapped, as hosted minted it", path: explorer,
			hosted: events(event(`,"viewed":"hosted-p1"`)), got: events(event(`,"viewed":"hosted-p1"`)),
			fails: `hosted answered events[0] with custom_properties["sdkcheck_run"]="run7f3a", custom_properties["viewed"]="hosted-p1"`},
		// The run sent a Timestamp at this instant, but under another property.
		{name: "a string at an instant moved under another property, moved", path: explorer,
			hosted: events(event(`,"label":"2026-12-07T10:00:00.123Z"`)), got: events(event(`,"label":"2026-12-09T11:00:00.123Z"`)),
			fails: `hosted answered events[0].custom_properties["label"] "2026-12-07T10:00:00.123Z"; the candidate answered "2026-12-09T11:00:00.123Z"`},
		{name: "a string the run sent at an instant moved under another property names no item moved", path: explorer,
			hosted: events(event(`,"label":"2026-12-07T10:00:00Z"`)), got: events(event(`,"label":"2026-12-09T11:00:00Z"`)),
			fails: `hosted answered events[0] with custom_properties["label"]="2026-12-07T10:00:00Z"`},
		// The run sent $city as a trait, never as an event's: the event's is the server's.
		{name: "an event's server property under a key the run sent as a trait", path: explorer,
			hosted: events(`{"eventId":"e1","autoProperties":{"$city":"Lyon"},"customProperties":{"sdkcheck_run":"run7f3a"}}`),
			got:    events(`{"eventId":"e1","autoProperties":{"$city":"Paris"},"customProperties":{"sdkcheck_run":"run7f3a"}}`)},
		{name: "a trait under a key an event's server property shares, changed", path: getProfile,
			hosted: profile(`,"properties":{"$city":"Lyon"}`), got: profile(`,"properties":{"$city":"Paris"}`),
			fails: `hosted answered profile.properties["$city"] "Lyon"; the candidate answered "Paris"`},
		// An identify sends traits as a Struct, which the replay sends as captured.
		{name: "a trait holding a value the replay swapped elsewhere, as sent", path: getProfile,
			hosted: profile(`,"properties":{"viewed":"hosted-p1"}`), got: profile(`,"properties":{"viewed":"hosted-p1"}`)},
		{name: "a trait holding a value the replay swapped elsewhere, swapped", path: getProfile,
			hosted: profile(`,"properties":{"viewed":"hosted-p1"}`), got: profile(`,"properties":{"viewed":"candidate-p1"}`),
			fails: `hosted answered profile.properties["viewed"] "hosted-p1"; the candidate answered "candidate-p1"`},
		// The run sent this instant as a string alone, which the replay sends again unmoved.
		{name: "a string the run sent, moved as a timestamp would be", path: explorer,
			hosted: events(event(`,"label":"2026-12-07T11:00:00Z"`)), got: events(event(`,"label":"2026-12-09T12:00:00Z"`)),
			fails: `hosted answered events[0].custom_properties["label"] "2026-12-07T11:00:00Z"; the candidate answered "2026-12-09T12:00:00Z"`},
		// The run sent this instant twice: as a string, which makes it one the run wrote and so
		// part of what names the item, and as a Timestamp property, which the replay moved.
		{name: "a timestamp the shift moved names this run's item", path: explorer,
			hosted: events(event(`,"at":"2026-12-07T10:00:00Z"`)), got: events(event(`,"at":"2026-12-09T11:00:00Z"`))},
		{name: "a timestamp moved by more names no item", path: explorer,
			hosted: events(event(`,"at":"2026-12-07T10:00:00Z"`)), got: events(event(`,"at":"2026-12-09T11:00:01Z"`)),
			fails: `hosted answered events[0] with custom_properties["at"]="2026-12-07T10:00:00Z", custom_properties["sdkcheck_run"]="run7f3a"`},
		{name: "a nested value changed", path: explorer,
			hosted: events(event(`,"plan":{"tier":"pro","seats":[1,2]}`)), got: events(event(`,"plan":{"tier":"pro","seats":[1]}`)),
			fails: `hosted answered events[0].custom_properties["plan"]["seats"] [1,2]; the candidate answered [1]`},
		{name: "a stream's frames are one answer", path: listProfiles,
			hosted: frames(`{"profiles":[{"id":"a","externalId":"run7f3a-profile-1"}]}`, `{"profiles":[{"id":"b","externalId":"run7f3a-profile-2"}]}`),
			got:    frames(`{"profiles":[{"id":"y","externalId":"run7f3a-profile-2"},{"id":"x","externalId":"run7f3a-profile-1"}]}`)},
		{name: "a stream's item, missing", path: listProfiles,
			hosted: frames(`{"profiles":[{"id":"a","externalId":"run7f3a-profile-1"}]}`, `{"profiles":[{"id":"b","externalId":"run7f3a-profile-2"}]}`),
			got:    frames(`{"profiles":[{"id":"x","externalId":"run7f3a-profile-1"}]}`),
			fails:  `hosted answered profiles[1] with external_id="run7f3a-profile-2"`},
		{name: "an empty answer", path: identify, hosted: answer(200, `{}`), got: answer(200, `{}`)},
	}
	r := registry(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want(t, check(t, r, tc.path, tc.hosted, tc.got, run), one(tc.fails))
		})
	}
}

// one wants the problem part, or no problem for "".
func one(part string) []string {
	if part == "" {
		return nil
	}
	return []string{part}
}

func TestCORS(t *testing.T) {
	const origin = "https://app.example.com"
	allow := func(status int, kv ...string) capture.Response {
		h := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return capture.Response{Status: status, Header: h}
	}
	hosted := allow(204, "Access-Control-Allow-Origin", origin, "Access-Control-Allow-Methods", "POST, GET",
		"Access-Control-Allow-Headers", "content-type, x-api-key")
	credentialed := allow(204, "Access-Control-Allow-Origin", origin, "Access-Control-Allow-Credentials", "true",
		"Access-Control-Allow-Methods", "POST", "Access-Control-Allow-Headers", "content-type")
	cases := []struct {
		name        string
		hosted, got capture.Response
		fails       string
	}{
		{"the same", hosted, hosted, ""},
		{"a wildcard covers the origin", hosted, allow(204, "Access-Control-Allow-Origin", "*", "Access-Control-Allow-Methods", "POST, GET",
			"Access-Control-Allow-Headers", "content-type, x-api-key"), ""},
		{"more allowed, in other case", hosted, allow(200, "Access-Control-Allow-Origin", origin, "Access-Control-Allow-Methods", "GET, POST, OPTIONS",
			"Access-Control-Allow-Headers", "Content-Type, X-Api-Key, Connect-Protocol-Version"), ""},
		{"a header dropped", hosted, allow(204, "Access-Control-Allow-Origin", origin, "Access-Control-Allow-Methods", "POST, GET",
			"Access-Control-Allow-Headers", "content-type"),
			"hosted answered Access-Control-Allow-Headers: content-type, x-api-key; the candidate answered content-type, without x-api-key"},
		{"a method dropped", hosted, allow(204, "Access-Control-Allow-Origin", origin, "Access-Control-Allow-Methods", "POST",
			"Access-Control-Allow-Headers", "content-type, x-api-key"),
			"hosted answered Access-Control-Allow-Methods: POST, GET; the candidate answered POST, without GET"},
		{"the origin dropped", hosted, allow(204, "Access-Control-Allow-Methods", "POST, GET", "Access-Control-Allow-Headers", "content-type, x-api-key"),
			"hosted answered Access-Control-Allow-Origin: https://app.example.com; the candidate answered none"},
		{"a wildcard with credentials", credentialed, allow(204, "Access-Control-Allow-Origin", "*", "Access-Control-Allow-Credentials", "true",
			"Access-Control-Allow-Methods", "POST", "Access-Control-Allow-Headers", "content-type"),
			"hosted answered Access-Control-Allow-Origin: https://app.example.com; the candidate answered *"},
		{"the preflight refused", hosted, allow(403), "hosted answered the preflight with HTTP 204; the candidate answered HTTP 403"},
	}
	r := registry(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := capture.Exchange{Request: capture.Request{Method: http.MethodOptions, Path: batchCreate, Header: http.Header{}}, Response: tc.hosted}
			want(t, compare.Exchange(nil, r, ex, tc.got, compare.Run{}), one(tc.fails))
		})
	}

	// A normal answer must still let the browser read it.
	withOrigin := answer(200, `{}`)
	withOrigin.Header.Set("Access-Control-Allow-Origin", origin)
	withOrigin.Header.Set("Access-Control-Expose-Headers", "Connect-Content-Encoding")
	want(t, check(t, r, identify, withOrigin, answer(200, `{}`), compare.Run{}),
		[]string{"hosted answered Access-Control-Allow-Origin: " + origin + "; the candidate answered none",
			"hosted answered Access-Control-Expose-Headers: Connect-Content-Encoding; the candidate answered none, without Connect-Content-Encoding"})
}

func TestBrotliAnswer(t *testing.T) {
	var buf bytes.Buffer
	w := brotli.NewWriter(&buf)
	if _, err := w.Write([]byte(`{"accepted":2}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	hosted := capture.Response{Status: 200, Header: http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"br"}}, Body: buf.Bytes()}
	want(t, check(t, registry(t), batchCreate, hosted, answer(200, `{"accepted":2}`), compare.Run{}), nil)
	// And the answer is read, not passed for being undecodable: fewer accepted still fails.
	want(t, check(t, registry(t), batchCreate, hosted, answer(200, `{"accepted":1}`), compare.Run{}),
		[]string{"hosted answered 2 accepted; the candidate answered 1"})
}

// The SDK here needs sdk.events.v1 at minor 3 and sdk.profiles.v1 at minor 1, and asks by GET.
func TestCheckCompatibility(t *testing.T) {
	const profiles = `{"name":"sdk.profiles.v1","minor":1,"status":"PACKAGE_STATUS_SERVED"}`
	events := func(rest string) string { return `{"name":"sdk.events.v1",` + rest + `}` }
	packages := func(pkgs ...string) capture.Response {
		return answer(200, `{"packages":[`+strings.Join(pkgs, ",")+`]}`)
	}
	hosted := answer(200, `{"packages":[`+events(`"minor":4,"status":"PACKAGE_STATUS_SERVED"`)+`,`+profiles+
		`,{"name":"shared.goals.v1","minor":1,"status":"PACKAGE_STATUS_SERVED"}],"serverVersion":"0.0.103"}`)
	const needed = "hosted answered sdk.events.v1 at minor 4, which the SDK needs at minor 3 or later; the candidate answered "
	cases := []struct {
		name string
		got  capture.Response
		want []string
	}{
		{"the same", hosted, nil},
		// It lists no shared.goals.v1 and no version either: the SDK asked for neither.
		{"an earlier minor the SDK still runs on", packages(profiles, events(`"minor":3,"status":"PACKAGE_STATUS_SERVED"`)), nil},
		{"deprecated", packages(profiles, events(`"minor":4,"status":"PACKAGE_STATUS_DEPRECATED","sunsetDate":"2027-06-01"`)), nil},
		{"too early a minor", packages(profiles, events(`"minor":2,"status":"PACKAGE_STATUS_SERVED"`)), []string{needed + "sdk.events.v1 at minor 2"}},
		{"unlisted", packages(profiles), []string{needed + "no sdk.events.v1"}},
		{"turned off", packages(profiles, events(`"minor":4,"status":"PACKAGE_STATUS_DISABLED"`)), []string{needed + "sdk.events.v1 turned off"}},
		{"removed", packages(profiles, events(`"minor":4,"status":"PACKAGE_STATUS_REMOVED"`)), []string{needed + "sdk.events.v1 removed"}},
		{"a status from a later pug", packages(profiles, events(`"minor":4,"status":5`)),
			[]string{needed + "sdk.events.v1 with status 5, which the SDK doesn't know"}},
		{"a status name from a later pug", packages(profiles, events(`"minor":4,"status":"PACKAGE_STATUS_PAUSED"`)),
			[]string{needed + "sdk.events.v1 with status 0, which the SDK doesn't know"}},
		{"every package gone", packages(), []string{needed + "no sdk.events.v1",
			"hosted answered sdk.profiles.v1 at minor 1, which the SDK needs at minor 1 or later; the candidate answered no sdk.profiles.v1"}},
	}
	r := registry(t)
	req := capture.Request{Method: http.MethodGet, Path: checkCompat, Header: http.Header{}, Query: "connect=v1&encoding=json&message=" +
		url.QueryEscape(`{"sdk":"sdk-go","sdkVersion":"1.2.3","requiredMinors":{"sdk.events.v1":3,"sdk.profiles.v1":1}}`)}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want(t, checkRequest(t, r, req, hosted, tc.got, compare.Run{}), tc.want)
		})
	}
	// A request that can't be read says nothing the candidate can be held to, so it doesn't pass.
	req.Query = "connect=v1"
	want(t, checkRequest(t, r, req, hosted, hosted, compare.Run{}), []string{"unsupported query encoding"})
}

// instants is the set of Timestamps a replay moved, as compare.Run.Shifted keeps them.
func instants(t *testing.T, values ...string) map[int64]bool {
	t.Helper()
	out := map[int64]bool{}
	for _, v := range values {
		at, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			t.Fatal(err)
		}
		out[at.UnixMilli()] = true
	}
	return out
}
