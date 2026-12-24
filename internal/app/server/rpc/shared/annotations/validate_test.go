package annotations

import (
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	sharedannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
)

// TestRequestRules checks the rules protovalidate enforces, each on a request that is valid but for one change.
func TestRequestRules(t *testing.T) {
	at := func(d time.Duration) *timestamppb.Timestamp { return timestamppb.New(t0.Add(d)) }
	list := func(change func(*sharedannotationsv1.ListRequest)) proto.Message {
		r := sharedannotationsv1.ListRequest_builder{StartTime: at(0), EndTime: at(time.Hour), PageSize: proto.Int32(100)}.Build()
		change(r)
		return r
	}
	create := func(change func(*sharedannotationsv1.CreateRequest)) proto.Message {
		r := sharedannotationsv1.CreateRequest_builder{
			Text: proto.String(strings.Repeat("x", 500)), StartTime: at(0), EndTime: at(time.Minute), Uri: proto.String("https://example.com/releases/1"),
		}.Build()
		change(r)
		return r
	}
	update := func(change func(*sharedannotationsv1.UpdateRequest)) proto.Message {
		r := sharedannotationsv1.UpdateRequest_builder{Id: proto.String(strings.Repeat("0", 20)), Etag: proto.String("1")}.Build()
		change(r)
		return r
	}
	for _, c := range []struct {
		name string
		req  proto.Message
		ok   bool
	}{
		{"a list of 100", list(func(*sharedannotationsv1.ListRequest) {}), true},
		{"a list of 101", list(func(r *sharedannotationsv1.ListRequest) { r.SetPageSize(101) }), false},
		{"a list that ends before it starts", list(func(r *sharedannotationsv1.ListRequest) { r.SetEndTime(at(-time.Hour)) }), false},
		{"a list with no start", list(func(r *sharedannotationsv1.ListRequest) { r.ClearStartTime() }), false},

		{"a note of 500 characters over a minute", create(func(*sharedannotationsv1.CreateRequest) {}), true},
		{"a note of 501 characters", create(func(r *sharedannotationsv1.CreateRequest) { r.SetText(strings.Repeat("x", 501)) }), false},
		{"a note with no text", create(func(r *sharedannotationsv1.CreateRequest) { r.ClearText() }), false},
		{"a note with no start", create(func(r *sharedannotationsv1.CreateRequest) { r.ClearStartTime() }), false},
		{"a note with an http link", create(func(r *sharedannotationsv1.CreateRequest) { r.SetUri("http://example.com") }), false},
		{"a note over 59 seconds", create(func(r *sharedannotationsv1.CreateRequest) { r.SetEndTime(at(59 * time.Second)) }), false},
		{"an ongoing note with an end", create(func(r *sharedannotationsv1.CreateRequest) { r.SetOngoing(true) }), false},

		{"an update that ends a note", update(func(r *sharedannotationsv1.UpdateRequest) { r.SetEndTime(at(0)) }), true},
		{"an update that ends a note and says it isn't ongoing", update(func(r *sharedannotationsv1.UpdateRequest) { r.SetEndTime(at(0)); r.SetOngoing(false) }), true},
		{"an update that says a note isn't ongoing, but not when it ended", update(func(r *sharedannotationsv1.UpdateRequest) { r.SetOngoing(false) }), false},
		{"an update to an ongoing note with an end", update(func(r *sharedannotationsv1.UpdateRequest) { r.SetEndTime(at(0)); r.SetOngoing(true) }), false},
		{"an update to 59 seconds", update(func(r *sharedannotationsv1.UpdateRequest) { r.SetStartTime(at(0)); r.SetEndTime(at(59 * time.Second)) }), false},
		{"an update to no text", update(func(r *sharedannotationsv1.UpdateRequest) { r.SetText("") }), false},
		{"an update with no etag", update(func(r *sharedannotationsv1.UpdateRequest) { r.ClearEtag() }), false},

		{"a deletion", sharedannotationsv1.DeleteRequest_builder{Id: proto.String(strings.Repeat("0", 20)), Etag: proto.String("1")}.Build(), true},
		{"a deletion with no etag", sharedannotationsv1.DeleteRequest_builder{Id: proto.String(strings.Repeat("0", 20))}.Build(), false},
	} {
		if err := protovalidate.Validate(c.req); (err == nil) != c.ok {
			t.Errorf("%s: %v, want valid = %t", c.name, err, c.ok)
		}
	}
}
