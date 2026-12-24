package annotations

import (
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
	for _, c := range []struct {
		name string
		req  proto.Message
		ok   bool
	}{
		{"a list of 100", list(func(*sharedannotationsv1.ListRequest) {}), true},
		{"a list of 101", list(func(r *sharedannotationsv1.ListRequest) { r.SetPageSize(101) }), false},
		{"a list that ends before it starts", list(func(r *sharedannotationsv1.ListRequest) { r.SetEndTime(at(-time.Hour)) }), false},
		{"a list with no start", list(func(r *sharedannotationsv1.ListRequest) { r.ClearStartTime() }), false},
	} {
		if err := protovalidate.Validate(c.req); (err == nil) != c.ok {
			t.Errorf("%s: %v, want valid = %t", c.name, err, c.ok)
		}
	}
}
