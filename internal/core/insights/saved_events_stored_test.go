package insights

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	"github.com/pug-sh/pug/internal/core/savedevents"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

const joinedKind = "@d5l0a1b2c3d4e5f6g7h8"

// savedNow is the project's one saved event, as the test has it at the moment.
type savedNow struct{ savedevents.SavedEvent }

func (s *savedNow) Fill(
	_ context.Context, projectID string, chart *insightsv1.InsightQuerySpec,
) (*insightsv1.InsightQuerySpec, map[string]string, error) {
	if projectID != "proj" {
		return nil, nil, errors.New("asked for another project's saved events")
	}
	return savedevents.Fill(chart, []savedevents.SavedEvent{s.SavedEvent})
}

func pageView(path string) *commonv1.EventFilter {
	return commonv1.EventFilter_builder{Kind: proto.String("page_view"), Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
		Property: proto.String("$pathname"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(path),
	}.Build()}}.Build()
}

func TestStoredAnswerOfASavedEvent(t *testing.T) {
	skipWithoutRedis(t)
	client := testutil.SetupRedis(t).Client
	s := newStored(t, client)
	saved := &savedNow{savedevents.SavedEvent{ID: joinedKind[1:], DisplayName: "Signed up", Events: []*commonv1.EventFilter{pageView("/welcome")}}}
	WithSavedEvents(saved)(s.Service)
	s.pace = slowRuns

	ask := func(now time.Time, maxAge time.Duration) *asking {
		req := total(now, maxAge)
		req.GetSpec().GetEvents()[0].GetEvent().SetKind(joinedKind)
		before := proto.CloneOf(req)
		a := s.askFor(t.Context(), now, req)
		t.Cleanup(func() {
			if !proto.Equal(req, before) {
				t.Errorf("the request is now %v, want it as it came, %v", req, before)
			}
		})
		return a
	}
	wantName := func(a *asking, name string) {
		t.Helper()
		if want := map[string]string{joinedKind: name}; !maps.Equal(a.resp.GetEventNames(), want) {
			t.Errorf("event names = %v, want %v", a.resp.GetEventNames(), want)
		}
	}

	first := ask(storedNow, time.Hour)
	s.runs()
	s.conn.ends <- heldResult{value: 1}
	first.want(1, storedNow)
	wantName(first, "Signed up")

	// Everybody who asks gets the name of now, whenever the answer was made.
	saved.DisplayName = "Joined us"
	second := ask(storedNow.Add(time.Minute), time.Hour)
	second.want(1, storedNow)
	s.wantNoQuery()
	wantName(second, "Joined us")

	// Other events are another question, however young the last answer is.
	saved.Events = append(saved.Events, commonv1.EventFilter_builder{Kind: proto.String("account_created")}.Build())
	later := storedNow.Add(2 * time.Minute)
	third := ask(later, time.Hour)
	s.runs()
	s.conn.ends <- heldResult{value: 2}
	third.want(2, later)
	wantName(third, "Joined us")

	keys, err := client.Keys(t.Context(), "*").Result()
	if err != nil || len(keys) == 0 {
		t.Fatalf("keys = %v, %v, want the stored answers", keys, err)
	}
	asked := total(later, time.Hour)
	asked.GetSpec().GetEvents()[0].GetEvent().SetKind(joinedKind)
	filled, _, err := saved.Fill(t.Context(), "proj", asked.GetSpec())
	if err != nil {
		t.Fatal(err)
	}
	asked.SetSpec(filled)
	question, _ := tilecache.NewQuestion("proj", asked, later)
	st, err := s.tiles.Look(t.Context(), question, time.Time{})
	if err != nil || st.Answer.GetSegmentation().GetTotal() != 2 || len(st.Answer.GetEventNames()) != 0 {
		t.Errorf("stored answer = %v, %v, want 2 and no names", st.Answer, err)
	}

	saved.DeleteTime = storedNow
	gone := ask(later, 24*time.Hour)
	gone.wait()
	if _, ok := errors.AsType[*savedevents.MissingError](gone.err); !ok || gone.resp != nil {
		t.Errorf("a deleted one = %v, %v, want a MissingError", gone.resp, gone.err)
	}
	s.wantNoQuery()
}

// A chart is as large as what is in it once it is filled in.
func TestChartOfASavedEventIsTooLarge(t *testing.T) {
	skipWithoutRedis(t)
	s := newStored(t, testutil.SetupRedis(t).Client)
	saved := &savedNow{savedevents.SavedEvent{
		ID: joinedKind[1:], DisplayName: "Signed up", Events: []*commonv1.EventFilter{pageView(strings.Repeat("a", MaxSpecBytes))},
	}}
	WithSavedEvents(saved)(s.Service)
	req := total(storedNow, -1)
	req.GetSpec().GetEvents()[0].GetEvent().SetKind(joinedKind)
	a := s.askFor(t.Context(), storedNow, req)
	a.wait()
	if invalid, ok := errors.AsType[*InvalidQueryError](a.err); !ok || !strings.Contains(invalid.Message, "larger than 256 KiB") {
		t.Errorf("error = %v, want one of the query's size", a.err)
	}
	s.wantNoQuery()
}
