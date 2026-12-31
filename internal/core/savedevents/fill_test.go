package savedevents

import (
	"errors"
	"maps"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// chartOf is the query of a trend of events.
func chartOf(events ...*commonv1.EventFilter) *insightsv1.InsightQuerySpec {
	spec := insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum()}.Build()
	for _, event := range events {
		spec.SetEvents(append(spec.GetEvents(), insightsv1.EventQuery_builder{Event: event}.Build()))
	}
	return spec
}

// checkMissing fails unless err says that a chart's saved event is missing, for reason and with message.
func checkMissing(t *testing.T, err error, reason commonerrorsv1.ErrorReason, message string) {
	t.Helper()
	missing, ok := errors.AsType[*MissingError](err)
	if !ok || missing.Reason != reason || missing.Message != message {
		t.Errorf("error = %v, want %v: %s", err, reason, message)
	}
}

func TestFill(t *testing.T) {
	const signedUp, demo, old = "d5l0a1b2c3d4e5f6g7h8", "d5l0a1b2c3d4e5f6g7h9", "d5l0a1b2c3d4e5f6g7ha"
	saved := []SavedEvent{
		{ID: demo, DisplayName: "Asked for a demo", Events: []*commonv1.EventFilter{did("demo_requested")}},
		{ID: signedUp, DisplayName: "Signed up", Events: []*commonv1.EventFilter{viewed("/welcome"), did("account_created")}},
		{ID: old, DisplayName: "Old one 👩‍💻", DeleteTime: time.Now()},
	}
	some := viewed("/pricing")
	some.SetKind("@" + signedUp)
	chart := chartOf(some, did("page_view"), did("@"+demo), did("@"+signedUp))
	asked := proto.CloneOf(chart)

	filled, names, err := Fill(chart, saved)
	if err != nil {
		t.Fatal(err)
	}
	want := proto.CloneOf(asked)
	want.GetEvents()[0].SetOneOf(saved[1].Events)
	want.GetEvents()[2].SetOneOf(saved[0].Events)
	want.GetEvents()[3].SetOneOf(saved[1].Events)
	if !proto.Equal(filled, want) {
		t.Errorf("filled in = %v, want %v", filled, want)
	}
	if want := map[string]string{"@" + signedUp: "Signed up", "@" + demo: "Asked for a demo"}; !maps.Equal(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	// It is what gets stored and linked, and what a saved event stands for has no place in either.
	if !proto.Equal(chart, asked) {
		t.Errorf("the query that was asked is now %v, want it as it was, %v", chart, asked)
	}

	_, _, err = Fill(chartOf(did("@"+signedUp), did("@"+old)), saved)
	checkMissing(t, err, commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_DELETED,
		`The saved event "Old one 👩‍💻" was deleted. Pick another event in its place.`)
	_, _, err = Fill(chartOf(did("@d5l0a1b2c3d4e5f6g7hv")), saved)
	checkMissing(t, err, commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_NOT_FOUND,
		"This project has no saved event with the ID d5l0a1b2c3d4e5f6g7hv. Pick another event in its place.")
}

// Most charts have no saved event, and those must not wait for Postgres.
func TestFillWithoutSavedEvents(t *testing.T) {
	chart := chartOf(did("page_view"), did(""))
	chart.SetEvents(append(chart.GetEvents(), &insightsv1.EventQuery{}))
	filled, names, err := (&Service{}).Fill(t.Context(), "acme", chart)
	if filled != chart || len(names) != 0 || err != nil {
		t.Errorf("filled in = %v, %v, %v, want the same chart and no names", filled, names, err)
	}
}

func TestFillAsSavedNow(t *testing.T) {
	s := newStore(t)
	signedUp := s.create(t, "Signed up", did("account_created"))
	s.create(t, "Asked for a demo", did("demo_requested"))
	chart := chartOf(did("@" + signedUp.ID))
	check := func(saved SavedEvent) {
		t.Helper()
		filled, names, err := s.Fill(t.Context(), s.project, chart)
		if err != nil {
			t.Fatal(err)
		}
		want := proto.CloneOf(chart)
		want.GetEvents()[0].SetOneOf(saved.Events)
		if !proto.Equal(filled, want) || !maps.Equal(names, map[string]string{"@" + saved.ID: saved.DisplayName}) {
			t.Errorf("filled in = %v, %v, want %v", filled, names, saved)
		}
	}

	check(signedUp)
	signedUp, err := s.Update(t.Context(), s.project, signedUp.ID, 1, "Joined us", []*commonv1.EventFilter{did("account_created"), viewed("/welcome")})
	if err != nil {
		t.Fatal(err)
	}
	check(signedUp)

	_, _, err = s.Fill(t.Context(), s.other, chart)
	checkMissing(t, err, commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_NOT_FOUND,
		"This project has no saved event with the ID "+signedUp.ID+". Pick another event in its place.")
	s.delete(t, signedUp)
	_, _, err = s.Fill(t.Context(), s.project, chart)
	checkMissing(t, err, commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_DELETED,
		`The saved event "Joined us" was deleted. Pick another event in its place.`)
}
