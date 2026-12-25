// Package compare judges a replayed answer against the one hosted gave the same SDK request, by
// what the SDK does with it. The rule runs one way: a change that makes the SDK do worse fails,
// and a change toward success passes, because an old SDK always meant its requests to succeed.
package compare

import (
	"fmt"
	"net/http"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/checkcompat"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

// Class is what an SDK does with an answer's Connect code.
type Class int

const (
	Success Class = iota
	Drop          // the SDK gives the request up
	Retry         // the SDK sends the request again
)

func (c Class) String() string {
	switch c {
	case Success:
		return "Success"
	case Drop:
		return "Drop"
	case Retry:
		return "Retry"
	}
	return fmt.Sprintf("Class(%d)", int(c))
}

// dropCodes are the codes SDKs give a request up on. They retry on every other failure.
var dropCodes = map[string]bool{
	"invalid_argument":    true,
	"not_found":           true,
	"already_exists":      true,
	"permission_denied":   true,
	"failed_precondition": true,
	"unimplemented":       true,
	"unauthenticated":     true,
}

// ClassOf is what an SDK does with a Connect code, "" being a success.
func ClassOf(code string) Class {
	switch {
	case code == "":
		return Success
	case dropCodes[code]:
		return Drop
	default:
		return Retry
	}
}

// Run is what one replay of a capture has sent so far.
type Run struct {
	ID string // the capture's run ID, which everything the run wrote carries
	// Sent holds the strings and string map keys of every request the replay has sent so far,
	// as it sent them: a value a server minted is the candidate's, so the captured one in
	// hosted's answer never passes for something the run wrote.
	Sent         map[string]bool
	PropertyKeys map[Prop]bool // the properties events and identifies sent that a read holds as sent
	Shift        time.Duration // how far the replay moved every Timestamp it sent
	// Shifted holds, for each property sent as a Timestamp, the instants, in Unix milliseconds,
	// of the Timestamps the replay moved under it, as the capture sent them. Only a string a read
	// answers under that property at one of them may come back moved.
	Shifted map[Prop]map[int64]bool
	// Swap maps each value hosted minted that the replay sent back to the candidate's in its
	// place, so hosted's answer reads as the candidate's should. It holds outside a Struct and in
	// an event's properties, which the replay patched, never in a profile's traits, which an
	// identify sends as a Struct and the replay as captured.
	Swap map[string]string
}

// Prop names a property as a read answers it: the Struct field it sits in and its key. An
// event's properties sit in auto_properties and custom_properties, as the event sent them, and
// a profile's traits in properties.
type Prop struct{ Field, Key string }

// Traits is the Struct field a read answers a profile's traits in.
const Traits = "properties"

const (
	batchCreate   = "/sdk.events.v1.EventsService/BatchCreate"
	batchIdentify = "/sdk.profiles.v1.ProfilesSDKService/BatchIdentify"
)

// Exchange compares got, the candidate's answer to a replayed request, with the answer hosted
// gave it, and returns each way got makes the SDK do worse, each starting "hosted answered ...;
// the candidate answered ...". m is the request's procedure in the capture's own protos, which
// decode the messages; a preflight or a refusal needs none.
func Exchange(m protoreflect.MethodDescriptor, r *protoset.Registry, captured capture.Exchange, got capture.Response, run Run) []string {
	hosted := captured.Response
	if captured.Request.Method == http.MethodOptions {
		return preflight(hosted, got)
	}
	problems := allowed(hosted, got)
	hostedCode := capture.Code(hosted.Status, hosted.Header, hosted.Body)
	gotCode := capture.Code(got.Status, got.Header, got.Body)
	answered := fmt.Sprintf("hosted answered %s; the candidate answered %s", outcome(hosted.Status, hostedCode), outcome(got.Status, gotCode))
	if !codesAgree(hosted.Status, hostedCode, got.Status, gotCode) {
		return append(problems, answered)
	}
	if hostedCode != "" || gotCode != "" {
		return problems // a refusal became a success, or a failure SDKs treat alike
	}

	path := captured.Request.Path
	if m == nil {
		return append(problems, answered+": the capture's protos don't describe "+path)
	}
	hostedMsgs, err := r.Response(m, hosted)
	if err != nil {
		return append(problems, fmt.Sprintf("%s: hosted's answer doesn't decode: %v", answered, err))
	}
	gotMsgs, err := r.Response(m, got)
	if err != nil {
		return append(problems, fmt.Sprintf("hosted answered %s; the candidate answered a body the capture's protos can't read: %v", outcome(hosted.Status, ""), err))
	}
	h, g := merge(m.Output(), hostedMsgs), merge(m.Output(), gotMsgs)
	switch path {
	case checkcompat.Path:
		held, err := compatibility(m, r, captured.Request, h, g)
		if err != nil {
			return append(problems, fmt.Sprintf("%s: %v", answered, err))
		}
		return append(problems, held...)
	case batchCreate:
		return append(problems, writes(h, g, "event", "invalid_events")...)
	case batchIdentify:
		return append(problems, writes(h, g, "identify", "invalid_identifies")...)
	default:
		return append(problems, reads(h, g, run)...)
	}
}

// codesAgree applies the rule for codes: a success must stay a success with the same HTTP
// status, and a refusal may become a success or another refusal SDKs treat alike.
func codesAgree(hostedStatus int, hostedCode string, gotStatus int, gotCode string) bool {
	h, g := ClassOf(hostedCode), ClassOf(gotCode)
	if h == Success {
		return g == Success && gotStatus == hostedStatus
	}
	return g == Success || g == h
}

func outcome(status int, code string) string {
	switch ClassOf(code) {
	case Success:
		return fmt.Sprintf("success (HTTP %d)", status)
	case Drop:
		return fmt.Sprintf("%s (HTTP %d), which SDKs drop", code, status)
	case Retry:
		return fmt.Sprintf("%s (HTTP %d), which SDKs retry", code, status)
	}
	return code
}

// merge makes one message of an answer's messages, as proto.Merge does, so a stream's frames
// read as one answer whose lists hold every frame's items.
func merge(md protoreflect.MessageDescriptor, msgs []*dynamicpb.Message) protoreflect.Message {
	out := dynamicpb.NewMessage(md)
	for _, m := range msgs {
		proto.Merge(out, m)
	}
	return out
}
