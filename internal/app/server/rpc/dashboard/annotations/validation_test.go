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
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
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

func TestRangeValidation(t *testing.T) {
	start := time.Date(2026, 5, 12, 9, 30, 0, 0, time.UTC)
	after := func(d time.Duration) *timestamppb.Timestamp { return timestamppb.New(start.Add(d)) }
	day := 24 * time.Hour
	for _, c := range []struct {
		name    string
		end     *timestamppb.Timestamp
		ongoing *bool
		valid   bool
	}{
		{"a range of 60 s", after(time.Minute), nil, true},
		{"a range of 59 s", after(59 * time.Second), nil, false},
		{"an end before the start", after(-time.Hour), nil, false},
		{"a range of 400 days", after(400 * day), nil, true},
		{"an ongoing note", nil, proto.Bool(true), true},
		{"an ongoing note with an end", after(day), proto.Bool(true), false},
		{"a range, ongoing false", after(day), proto.Bool(false), true},
		// Go reads year 1 as its zero time, which the service stores as no end.
		{"an end in year 1", timestamppb.New(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)), nil, false},
	} {
		for _, msg := range []proto.Message{
			annotationsv1.CreateRequest_builder{
				Text: proto.String("Campaign week"), StartTime: timestamppb.New(start), EndTime: c.end, Ongoing: c.ongoing,
			}.Build(),
			annotationsv1.UpdateRequest_builder{
				Id: proto.String("0123456789abcdefghij"), Text: proto.String("Campaign week"), StartTime: timestamppb.New(start),
				EndTime: c.end, Ongoing: c.ongoing,
			}.Build(),
		} {
			if err := protovalidate.Validate(msg); (err == nil) != c.valid {
				t.Errorf("%T with %s: Validate = %v, want valid %v", msg, c.name, err, c.valid)
			}
		}
	}

	// Past 400 days, Create refuses a range, while Update leaves it to the
	// database, which sees the stored note: ending an ongoing note may run
	// longer, and so may an update that leaves both ends as stored.
	long := after(400*day + time.Second)
	if err := protovalidate.Validate(annotationsv1.CreateRequest_builder{
		Text: proto.String("Campaign week"), StartTime: timestamppb.New(start), EndTime: long,
	}.Build()); err == nil {
		t.Error("CreateRequest with a range of 400 days and 1 s: Validate = nil, want it refused")
	}
	for _, paths := range [][]string{nil, {"*"}, {"start_time", "end_time"}} {
		var mask *fieldmaskpb.FieldMask
		if paths != nil {
			mask = &fieldmaskpb.FieldMask{Paths: paths}
		}
		if err := protovalidate.Validate(annotationsv1.UpdateRequest_builder{
			Id: proto.String("0123456789abcdefghij"), Text: proto.String("Campaign week"), StartTime: timestamppb.New(start),
			EndTime: long, UpdateMask: mask,
		}.Build()); err != nil {
			t.Errorf("UpdateRequest with a range of 400 days and 1 s, mask %v: Validate = %v, want it passed on", paths, err)
		}
	}

	// A mask may leave start_time out. The stored start then decides whether the
	// range is valid, in the database's check, so validation can't refuse it. A
	// field the mask leaves out isn't written, whatever the request holds there
	// (AIP-134), so the rules judge only the fields the update writes.
	mask := func(paths ...string) *fieldmaskpb.FieldMask { return &fieldmaskpb.FieldMask{Paths: paths} }
	for _, c := range []struct {
		name  string
		msg   *annotationsv1.UpdateRequest
		valid bool
	}{
		{"a mask of end_time, with no start_time", annotationsv1.UpdateRequest_builder{
			Id: proto.String("0123456789abcdefghij"), EndTime: after(day), UpdateMask: mask("end_time"),
		}.Build(), true},
		{"a mask of end_time and ongoing, ending an ongoing note", annotationsv1.UpdateRequest_builder{
			Id: proto.String("0123456789abcdefghij"), EndTime: after(day), Ongoing: proto.Bool(false),
			UpdateMask: mask("end_time", "ongoing"),
		}.Build(), true},
		{"a mask of ongoing, with an end it leaves out", annotationsv1.UpdateRequest_builder{
			Id: proto.String("0123456789abcdefghij"), EndTime: after(day), Ongoing: proto.Bool(true),
			UpdateMask: mask("ongoing"),
		}.Build(), true},
		{"a mask of end_time, with a start it leaves out", annotationsv1.UpdateRequest_builder{
			Id: proto.String("0123456789abcdefghij"), StartTime: after(2 * day), EndTime: after(day),
			UpdateMask: mask("end_time"),
		}.Build(), true},
		{"a mask of start_time, with an end it leaves out", annotationsv1.UpdateRequest_builder{
			Id: proto.String("0123456789abcdefghij"), StartTime: after(2 * day), EndTime: after(day),
			UpdateMask: mask("start_time"),
		}.Build(), true},
		{"a mask of start_time and end_time, the end first", annotationsv1.UpdateRequest_builder{
			Id: proto.String("0123456789abcdefghij"), StartTime: after(2 * day), EndTime: after(day),
			UpdateMask: mask("start_time", "end_time"),
		}.Build(), false},
		{"a mask of *, the end first", annotationsv1.UpdateRequest_builder{
			Id: proto.String("0123456789abcdefghij"), Text: proto.String("Campaign week"), StartTime: after(2 * day),
			EndTime: after(day), UpdateMask: mask("*"),
		}.Build(), false},
		{"a mask of ongoing and end_time, with both", annotationsv1.UpdateRequest_builder{
			Id: proto.String("0123456789abcdefghij"), EndTime: after(day), Ongoing: proto.Bool(true),
			UpdateMask: mask("ongoing", "end_time"),
		}.Build(), false},
		{"a mask of *, ongoing with an end", annotationsv1.UpdateRequest_builder{
			Id: proto.String("0123456789abcdefghij"), Text: proto.String("Campaign week"), StartTime: timestamppb.New(start),
			EndTime: after(day), Ongoing: proto.Bool(true), UpdateMask: mask("*"),
		}.Build(), false},
	} {
		if err := protovalidate.Validate(c.msg); (err == nil) != c.valid {
			t.Errorf("%s: Validate = %v, want valid %v", c.name, err, c.valid)
		}
	}
}

func TestChartQueryValidation(t *testing.T) {
	ts := timestamppb.New(time.Date(2026, 5, 12, 9, 30, 0, 0, time.UTC))
	id := proto.String("0123456789abcdefghij")
	trends := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
		}.Build()},
	}.Build()
	for _, c := range []struct {
		name  string
		query *insightsv1.InsightQuerySpec
		valid bool
	}{
		{"a trends chart", trends, true},
		// InsightQuerySpec's own rule, insight_query_spec.funnel_retention_require_events.
		{"a funnel with no events", insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(),
		}.Build(), false},
		{"no insight type", insightsv1.InsightQuerySpec_builder{}.Build(), false},
	} {
		for _, msg := range []proto.Message{
			annotationsv1.CreateRequest_builder{Text: proto.String("Launch"), StartTime: ts, ChartQuery: c.query}.Build(),
			annotationsv1.UpdateRequest_builder{Id: id, Text: proto.String("Launch"), StartTime: ts, ChartQuery: c.query}.Build(),
		} {
			if err := protovalidate.Validate(msg); (err == nil) != c.valid {
				t.Errorf("%T with %s: Validate = %v, want valid %v", msg, c.name, err, c.valid)
			}
		}
	}
	// A mask naming chart_query, with chart_query unset, clears it.
	clearing := annotationsv1.UpdateRequest_builder{Id: id, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"chart_query"}}}.Build()
	if err := protovalidate.Validate(clearing); err != nil {
		t.Errorf("an Update clearing chart_query: Validate = %v, want valid", err)
	}
}

// Compare counts one figure, so it takes a chart that draws one and refuses the rest.
func TestCompareValidation(t *testing.T) {
	id := proto.String("0123456789abcdefghij")
	const (
		trends       = insightsv1.InsightType_INSIGHT_TYPE_TRENDS
		segmentation = insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION
		usualRange   = insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE
	)
	events := func(insight insightsv1.InsightType, kinds ...string) *insightsv1.InsightQuerySpec {
		spec := insightsv1.InsightQuerySpec_builder{InsightType: insight.Enum()}
		for _, kind := range kinds {
			spec.Events = append(spec.Events, insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: &kind}.Build()}.Build())
		}
		return spec.Build()
	}
	session := func(insight insightsv1.InsightType, metric insightsv1.SessionMetric) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{
			InsightType: insight.Enum(), Session: insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build(),
		}.Build()
	}
	by := func(property string, chart *insightsv1.InsightQuerySpec) *insightsv1.InsightQuerySpec {
		chart.SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: &property}.Build()})
		return chart
	}
	revenue := events(trends, "purchase")
	revenue.GetEvents()[0].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_SUM)
	revenue.GetEvents()[0].SetAggregationProperty("amount")
	scaled := events(trends, "purchase")
	scaled.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A * 2")}.Build()})
	for _, c := range []struct {
		name  string
		id    *string
		chart *insightsv1.InsightQuerySpec
		valid bool
	}{
		{"a trends chart of one event", id, events(trends, "sign_up"), true},
		{"its segmentation", id, events(segmentation, "sign_up"), true},
		{"a sum", id, revenue, true},
		{"a breakdown", id, by("$country", events(trends, "sign_up")), true},
		{"sessions", id, session(trends, insightsv1.SessionMetric_SESSION_METRIC_SESSIONS), true},
		{"a bounce rate", id, session(segmentation, insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE), true},
		{"no note", nil, events(trends, "sign_up"), false},
		{"a bad id", proto.String("bad"), events(trends, "sign_up"), false},
		{"no chart", id, nil, false},
		{"two events", id, events(trends, "sign_up", "purchase"), false},
		{"a formula", id, scaled, false},
		{"a chart's usual range", id, events(usualRange, "sign_up"), false},
		{"how often, a figure for each range", id, events(insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN, "sign_up"), false},
		{"weekday and hour, a figure for each hour", id, events(insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR, "sign_up"), false},
		{"entry pages, a figure for each page", id, by("$pathname", session(trends, insightsv1.SessionMetric_SESSION_METRIC_ENTRY)), false},
		{"exit pages", id, by("$pathname", session(trends, insightsv1.SessionMetric_SESSION_METRIC_EXIT)), false},
	} {
		if c.chart != nil {
			if err := protovalidate.Validate(c.chart); err != nil {
				t.Fatalf("%s: the chart breaks a rule of its own: %v", c.name, err)
			}
		}
		msg := annotationsv1.CompareRequest_builder{Id: c.id, ChartQuery: c.chart}.Build()
		if err := protovalidate.Validate(msg); (err == nil) != c.valid {
			t.Errorf("%s: Validate = %v, want valid %v", c.name, err, c.valid)
		}
	}
}

func TestEtagValidation(t *testing.T) {
	id := proto.String("0123456789abcdefghij")
	for _, c := range []struct {
		etag  string
		valid bool
	}{
		{"7", true},
		{"18446744073709551615", true},
		{"abc", false},
		{"", false},
		{"184467440737095516150", false},
	} {
		for _, msg := range []proto.Message{
			annotationsv1.UpdateRequest_builder{
				Id: id, Etag: proto.String(c.etag), UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"uri"}},
			}.Build(),
			annotationsv1.DeleteRequest_builder{Id: id, Etag: proto.String(c.etag)}.Build(),
		} {
			if err := protovalidate.Validate(msg); (err == nil) != c.valid {
				t.Errorf("%T with etag %q: Validate = %v, want valid %v", msg, c.etag, err, c.valid)
			}
		}
	}
}
