package recordings

import commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"

// The names recording_chunks stores for a platform and a trigger.
var (
	platformNames = map[commonv1.RecordingPlatform]string{
		commonv1.RecordingPlatform_RECORDING_PLATFORM_WEB: "web",
		commonv1.RecordingPlatform_RECORDING_PLATFORM_APP: "app",
	}
	triggerNames = map[commonv1.RecordingTrigger]string{
		commonv1.RecordingTrigger_RECORDING_TRIGGER_SHARE:      "share",
		commonv1.RecordingTrigger_RECORDING_TRIGGER_RAGE_CLICK: "rage_click",
		commonv1.RecordingTrigger_RECORDING_TRIGGER_DEAD_CLICK: "dead_click",
		commonv1.RecordingTrigger_RECORDING_TRIGGER_EVENT:      "event",
	}
)

// PlatformName is how recording_chunks stores p; "" for an unknown one.
func PlatformName(p commonv1.RecordingPlatform) string { return platformNames[p] }

// TriggerName is how recording_chunks stores t; "" for an unknown one.
func TriggerName(t commonv1.RecordingTrigger) string { return triggerNames[t] }
