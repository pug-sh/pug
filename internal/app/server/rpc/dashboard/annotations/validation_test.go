package annotations

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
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
	mask := func(paths ...string) *fieldmaskpb.FieldMask { return &fieldmaskpb.FieldMask{Paths: paths} }
	update := func(text *string, at *timestamppb.Timestamp, m *fieldmaskpb.FieldMask) proto.Message {
		return annotationsv1.UpdateRequest_builder{Id: proto.String(id), Text: text, StartTime: at, UpdateMask: m}.Build()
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
		{"update", update(proto.String("x"), ts, nil), true},
		{"update bad id", annotationsv1.UpdateRequest_builder{Id: proto.String("bad"), Text: proto.String("x"), StartTime: ts}.Build(), false},
		{"update with NUL", update(proto.String("a\x00b"), ts, nil), false},
		{"update without text", update(nil, ts, nil), false},
		{"update without a start time", update(proto.String("x"), nil, nil), false},
		{"update masking emoji, without text or a start time", update(nil, nil, mask("emoji")), true},
		{"update masking text, without text", update(nil, ts, mask("text")), false},
		{"update masking start_time, without a start time", update(proto.String("x"), nil, mask("start_time")), false},
		{"update masking *", update(proto.String("x"), ts, mask("*")), true},
		{"update masking *, without text", update(nil, ts, mask("*")), false},
		{"update with an empty mask", update(nil, nil, mask()), true},
		{"update masking origin", update(proto.String("x"), ts, mask("origin")), false},
		{"update masking a path below emoji", update(proto.String("x"), ts, mask("emoji.x")), false},
		{"delete empty", &annotationsv1.DeleteRequest{}, false},
	}
	for _, tc := range cases {
		if err := protovalidate.Validate(tc.msg); (err == nil) != tc.valid {
			t.Errorf("%s: Validate = %v, want valid %v", tc.name, err, tc.valid)
		}
	}
}

// TestNoteFieldValidation checks the rules on a note's emoji, category and
// link, on Create and on Update alike.
func TestNoteFieldValidation(t *testing.T) {
	ts := timestamppb.New(time.Date(2026, 5, 12, 9, 30, 0, 0, time.UTC))
	// A kiss between two people with skin tones: 10 code points, 35 bytes.
	kiss := string([]rune{0x1F9D1, 0x1F3FF, 0x200D, 0x2764, 0xFE0F, 0x200D, 0x1F48B, 0x200D, 0x1F9D1, 0x1F3FE})
	host := "https://example.com/"
	for _, c := range []struct {
		name     string
		emoji    *string
		category *commonannotationsv1.Category
		uri      *string
		valid    bool
	}{
		{"a 35-byte emoji", proto.String(kiss), nil, nil, true},
		{"a 64-byte emoji", proto.String(strings.Repeat(string(rune(0x1F680)), 16)), nil, nil, true},
		{"a 65-byte emoji", proto.String(strings.Repeat(string(rune(0x1F680)), 16) + "a"), nil, nil, false},
		{"a category", nil, commonannotationsv1.Category_CATEGORY_RELEASE.Enum(), nil, true},
		{"category 9", nil, commonannotationsv1.Category(9).Enum(), nil, false},
		{"an https link", nil, nil, proto.String("https://example.com/releases/1"), true},
		// Set but empty: no link, which is how an Update with no mask clears one.
		{"an empty link", nil, nil, proto.String(""), true},
		{"an http link", nil, nil, proto.String("http://example.com"), false},
		{"a 2,048-character link", nil, nil, proto.String(host + strings.Repeat("a", 2048-len(host))), true},
		{"a 2,049-character link", nil, nil, proto.String(host + strings.Repeat("a", 2049-len(host))), false},
	} {
		for _, msg := range []proto.Message{
			annotationsv1.CreateRequest_builder{
				Text: proto.String("Launch"), StartTime: ts, Emoji: c.emoji, Category: c.category, Uri: c.uri,
			}.Build(),
			annotationsv1.UpdateRequest_builder{
				Id: proto.String("0123456789abcdefghij"), Text: proto.String("Launch"), StartTime: ts,
				Emoji: c.emoji, Category: c.category, Uri: c.uri,
			}.Build(),
		} {
			if err := protovalidate.Validate(msg); (err == nil) != c.valid {
				t.Errorf("%T with %s: Validate = %v, want valid %v", msg, c.name, err, c.valid)
			}
		}
	}
}
