package recordings_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/recordings"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

// The shape is a contract: pug-0's release check writes it through UpdateProjectMeta.
func TestEncodeTriggersShape(t *testing.T) {
	got := recordings.EncodeTriggers(commonv1.RecordingTriggers_builder{
		RageClicks: proto.Bool(true),
		EventNames: []string{"checkout_started"},
	}.Build())
	require.JSONEq(t, `{"rage_clicks":true,"dead_clicks":false,"event_names":["checkout_started"]}`, string(got))

	require.JSONEq(t, `{"rage_clicks":false,"dead_clicks":false,"event_names":[]}`, string(recordings.EncodeTriggers(nil)))
}

func TestDecodeTriggersReadsTheColumnDefault(t *testing.T) {
	got, err := recordings.DecodeTriggers([]byte(`{}`))
	require.NoError(t, err)
	require.False(t, got.GetRageClicks())
	require.False(t, got.GetDeadClicks())
	require.Empty(t, got.GetEventNames())

	got, err = recordings.DecodeTriggers([]byte(`{"rage_clicks":false,"dead_clicks":true,"event_names":["signup"]}`))
	require.NoError(t, err)
	require.True(t, got.GetDeadClicks())
	require.Equal(t, []string{"signup"}, got.GetEventNames())

	_, err = recordings.DecodeTriggers([]byte(`not json`))
	require.Error(t, err)
}
