package annotations

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

func TestRequestValidation(t *testing.T) {
	ts := timestamppb.New(time.Date(2026, 5, 12, 9, 30, 0, 0, time.UTC))
	later := timestamppb.New(ts.AsTime().Add(time.Hour))
	hindi := strings.Repeat(string(rune(0x0939)), 500) // 500 characters, 1500 bytes
	id := "0123456789abcdefghij"
	create := func(text string, at *timestamppb.Timestamp) proto.Message {
		return annotationsv1.CreateRequest_builder{Text: proto.String(text), StartTime: at}.Build()
	}
	cases := []struct {
		name  string
		msg   proto.Message
		valid bool
	}{
		{"create", create("Launch", ts), true},
		{"create 500 non-Latin characters", create(hindi, ts), true},
		{"create 501 characters", create(strings.Repeat("a", 501), ts), false},
		{"create with NUL", create("a\x00b", ts), false},
		{"create empty", &annotationsv1.CreateRequest{}, false},
		{"create before 2000", create("x", timestamppb.New(time.Date(1999, 12, 31, 0, 0, 0, 0, time.UTC))), false},
		{"list", annotationsv1.ListRequest_builder{StartTime: ts, EndTime: later, PageSize: proto.Int32(500)}.Build(), true},
		{"list empty window", annotationsv1.ListRequest_builder{StartTime: ts, EndTime: ts}.Build(), false},
		{"list page 501", annotationsv1.ListRequest_builder{StartTime: ts, EndTime: later, PageSize: proto.Int32(501)}.Build(), false},
		{"list token", annotationsv1.ListRequest_builder{StartTime: ts, EndTime: later, PageToken: proto.String(fmt.Sprintf("%d_%s", ts.AsTime().UnixMicro(), id))}.Build(), true},
		{"list bad token", annotationsv1.ListRequest_builder{StartTime: ts, EndTime: later, PageToken: proto.String("x")}.Build(), false},
		{"update", annotationsv1.UpdateRequest_builder{Id: proto.String(id), Text: proto.String("x"), StartTime: ts}.Build(), true},
		{"update bad id", annotationsv1.UpdateRequest_builder{Id: proto.String("bad"), Text: proto.String("x"), StartTime: ts}.Build(), false},
		{"update with NUL", annotationsv1.UpdateRequest_builder{Id: proto.String(id), Text: proto.String("a\x00b"), StartTime: ts}.Build(), false},
		{"delete empty", &annotationsv1.DeleteRequest{}, false},
	}
	for _, tc := range cases {
		if err := protovalidate.Validate(tc.msg); (err == nil) != tc.valid {
			t.Errorf("%s: Validate = %v, want valid %v", tc.name, err, tc.valid)
		}
	}
}
