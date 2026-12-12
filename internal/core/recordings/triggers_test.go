package recordings_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/recordings"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

// The shape is a contract: pug-0's release check writes it through UpdateProjectMeta.
func TestEncodeTriggersShape(t *testing.T) {
	got := recordings.EncodeTriggers(commonv1.RecordingTriggers_builder{
		RageClicked: proto.Bool(true),
		EventNames:  []string{"checkout_started"},
	}.Build())
	jsonEq(t, `{"rage_clicks":true,"dead_clicks":false,"event_names":["checkout_started"]}`, string(got))

	jsonEq(t, `{"rage_clicks":false,"dead_clicks":false,"event_names":[]}`, string(recordings.EncodeTriggers(nil)))
}

func TestDecodeTriggersReadsTheColumnDefault(t *testing.T) {
	got, err := recordings.DecodeTriggers([]byte(`{}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.GetRageClicked() {
		t.Fatalf("want false: got.GetRageClicked()")
	}
	if got.GetDeadClicked() {
		t.Fatalf("want false: got.GetDeadClicked()")
	}
	if names := got.GetEventNames(); len(names) != 0 {
		t.Fatalf("event names = %v, want none", names)
	}

	got, err = recordings.DecodeTriggers([]byte(`{"rage_clicks":false,"dead_clicks":true,"event_names":["signup"]}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got.GetDeadClicked() {
		t.Fatalf("want true: got.GetDeadClicked()")
	}
	if got, want := got.GetEventNames(), []string{"signup"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	_, err = recordings.DecodeTriggers([]byte(`not json`))
	if err == nil {
		t.Fatalf("expected an error, got nil")
	}
}

// jsonEq fails t unless want and got hold the same JSON value.
func jsonEq(t *testing.T, want, got string) {
	t.Helper()
	var w, g any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want is not JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("got is not JSON: %v: %s", err, got)
	}
	if !reflect.DeepEqual(w, g) {
		t.Fatalf("got %s, want %s", got, want)
	}
}
