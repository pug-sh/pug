package tilecache

import (
	"strconv"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

var now = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

func timeRange(from, to time.Time) *commonv1.TimeRange {
	return commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build()
}

// trends asks for a kind of event by day over the board's last 30 days.
func trends(kind string) *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()}.Build()},
		}.Build(),
		TimeRange:   timeRange(time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC), now),
		Granularity: day.Enum(),
		Timezone:    proto.String("UTC"),
	}.Build()
}

func question(t *testing.T, req *insightsv1.QueryRequest) Question {
	t.Helper()
	q, ok := NewQuestion("proj", req, now)
	if !ok {
		t.Fatalf("%v is never stored", req)
	}
	return q
}

func TestQuestionIsEverythingButTheAgeAndTheMinute(t *testing.T) {
	q := question(t, trends("view"))
	same := trends("view")
	same.SetMaxAge(durationpb.New(time.Hour))
	same.SetTimeRange(timeRange(time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC), now.Add(-time.Minute)))
	if got := question(t, same); got.ID() != q.ID() {
		t.Errorf("ID = %s, want %s", got.ID(), q.ID())
	}
	drawn := trends("view")
	drawn.GetSpec().SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A * 2")}.Build()})
	drawn.GetSpec().GetEvents()[0].SetHidden(true)
	if got := question(t, drawn); got.ID() != q.ID() {
		t.Errorf("with a formula, ID = %s, want %s", got.ID(), q.ID())
	}

	for name, change := range map[string]func(*insightsv1.QueryRequest){
		"granularity": func(r *insightsv1.QueryRequest) { r.SetGranularity(week) },
		"timezone":    func(r *insightsv1.QueryRequest) { r.SetTimezone("Etc/UTC") },
		"window": func(r *insightsv1.QueryRequest) {
			r.SetTimeRange(timeRange(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), now))
		},
		"spec":          func(r *insightsv1.QueryRequest) { r.GetSpec().SetIncludeBots(true) },
		"combine_kinds": func(r *insightsv1.QueryRequest) { r.GetSpec().GetEvents()[0].SetCombineKinds(true) },
		"nesting":       func(r *insightsv1.QueryRequest) { r.GetSpec().SetNestBreakdowns(true) },
		"try":           func(r *insightsv1.QueryRequest) { r.GetSpec().SetSameProperties([]string{"attempt_id"}) },
		"points":        func(r *insightsv1.QueryRequest) { r.GetSpec().SetIncludePoints(true) },
		"usual range":   func(r *insightsv1.QueryRequest) { r.GetSpec().SetIncludeUsualRange(true) },
	} {
		other := trends("view")
		change(other)
		if got := question(t, other); got.ID() == q.ID() {
			t.Errorf("another %s is the same question", name)
		}
	}
}

// The usual range in an answer is that of the formula's line, whatever the line is called.
func TestAUsualRangeMakesTheFormulaPartOfTheQuestion(t *testing.T) {
	ask := func(expression, name string, hidden bool) string {
		req := trends("view")
		req.GetSpec().SetIncludeUsualRange(true)
		req.GetSpec().SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String(expression), Name: proto.String(name)}.Build()})
		req.GetSpec().GetEvents()[0].SetHidden(hidden)
		return question(t, req).ID()
	}
	twice := ask("A * 2", "", true)
	if ask("A * 3", "", true) == twice {
		t.Error("another formula is the same question")
	}
	if ask("A * 2", "Twice the views", false) != twice {
		t.Error("the same formula under a name is another question")
	}
}

func TestWhatIsNeverStored(t *testing.T) {
	for name, change := range map[string]func(*insightsv1.QueryRequest){
		"a chart by minute":  func(r *insightsv1.QueryRequest) { r.SetGranularity(insightsv1.Granularity_GRANULARITY_MINUTE) },
		"no granularity":     func(r *insightsv1.QueryRequest) { r.ClearGranularity() },
		"a short window":     func(r *insightsv1.QueryRequest) { r.SetTimeRange(timeRange(now.Add(-47*time.Hour), now)) },
		"its own comparison": func(r *insightsv1.QueryRequest) { r.SetComparisonTimeRange(r.GetTimeRange()) },
		"a zone the query refuses": func(r *insightsv1.QueryRequest) {
			r.SetTimezone("Not/A/Zone")
		},
	} {
		req := trends("view")
		change(req)
		if q, ok := NewQuestion("proj", req, now); ok {
			t.Errorf("%s is stored as %s", name, q.ID())
		}
	}
}

// now is 15:30 in Kolkata.
func TestMaxAge(t *testing.T) {
	boards := trends("view")
	boards.SetTimezone("Asia/Kolkata")
	boards.SetTimeRange(timeRange(time.Date(2026, 11, 16, 18, 30, 0, 0, time.UTC), now))
	thisMonth := trends("view")
	thisMonth.SetTimeRange(timeRange(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), now))
	for _, tc := range []struct {
		name        string
		req         *insightsv1.QueryRequest
		asked, want time.Duration
	}{
		{"since midnight", boards, time.Hour, time.Hour},
		{"since before midnight", boards, 23 * time.Hour, 15*time.Hour + 30*time.Minute},
		{"any stored answer", boards, 24 * time.Hour, 24 * time.Hour},
		{"a window that stays where it is", thisMonth, 23 * time.Hour, 23 * time.Hour},
	} {
		if got := question(t, tc.req).MaxAge(tc.asked); got != tc.want {
			t.Errorf("%s: MaxAge(%s) = %s, want %s", tc.name, tc.asked, got, tc.want)
		}
	}
}

func TestAKeyStartsWithTheBuilderVersion(t *testing.T) {
	q := Question{projectID: "proj", hash: "hash", window: "30d"}
	if got, want := q.ID(), strconv.Itoa(builderVersion)+":hash:30d"; got != want {
		t.Errorf("ID = %q, want %q: raising the version has to leave old answers behind", got, want)
	}
}

func TestPersonalAnswers(t *testing.T) {
	req := trends("view")
	for _, typ := range []insightsv1.InsightType{
		insightsv1.InsightType_INSIGHT_TYPE_TRENDS, insightsv1.InsightType_INSIGHT_TYPE_RETENTION,
		insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN, insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR,
		insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST,
	} {
		req.GetSpec().SetInsightType(typ)
		if question(t, req).personal {
			t.Errorf("%s without a breakdown names nobody", typ)
		}
	}
	for _, typ := range []insightsv1.InsightType{insightsv1.InsightType_INSIGHT_TYPE_TOP_K, insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW} {
		req.GetSpec().SetInsightType(typ)
		if !question(t, req).personal {
			t.Errorf("%s can name a person", typ)
		}
	}
	req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("email")}.Build()})
	for n, name := range insightsv1.InsightType_name {
		req.GetSpec().SetInsightType(insightsv1.InsightType(n))
		if !question(t, req).personal {
			t.Errorf("%s by email can name a person", name)
		}
	}
}

func TestEntryRoundTrip(t *testing.T) {
	short := trends("view")
	short.SetGranularity(month)
	short.SetTimeRange(timeRange(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), now))
	entries := question(t, short).entries()
	if len(entries) != 2 {
		t.Fatalf("entries = %v, want the 7 days' and the 14 days'", entries)
	}
	for _, e := range entries {
		e.Viewed = now
		if got, ok := parseEntry(e.member(), now); !ok || got != e {
			t.Errorf("parseEntry(%q) = %+v, %t; want %+v", e.member(), got, ok, e)
		}
	}
	for _, s := range []string{"", "a:2", "a:x:7d", "a:2:8d", "a:2:7d:x"} {
		if got, ok := parseEntry(s, now); ok {
			t.Errorf("parseEntry(%q) = %+v", s, got)
		}
	}
}
