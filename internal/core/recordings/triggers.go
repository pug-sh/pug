package recordings

import (
	"encoding/json"
	"fmt"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

// triggersJSON is projects.recording_triggers. The shape is shared with pug-0's
// release check, which writes it through UpdateProjectMeta, so it only grows.
type triggersJSON struct {
	RageClicks bool     `json:"rage_clicks"`
	DeadClicks bool     `json:"dead_clicks"`
	EventNames []string `json:"event_names"`
}

// EncodeTriggers is what projects.recording_triggers stores for t. A nil t is no
// triggers.
func EncodeTriggers(t *commonv1.RecordingTriggers) []byte {
	v := triggersJSON{
		RageClicks: t.GetRageClicked(),
		DeadClicks: t.GetDeadClicked(),
		EventNames: append([]string{}, t.GetEventNames()...),
	}
	data, err := json.Marshal(v)
	if err != nil {
		// A struct of bools and strings always marshals.
		panic(fmt.Sprintf("recordings: encode triggers: %v", err))
	}
	return data
}

// DecodeTriggers reads projects.recording_triggers. The column's default, {}, is
// no triggers.
func DecodeTriggers(data []byte) (*commonv1.RecordingTriggers, error) {
	var v triggersJSON
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, fmt.Errorf("recordings: decode triggers: %w", err)
	}
	return commonv1.RecordingTriggers_builder{
		RageClicked: proto.Bool(v.RageClicks),
		DeadClicked: proto.Bool(v.DeadClicks),
		EventNames:  v.EventNames,
	}.Build(), nil
}
