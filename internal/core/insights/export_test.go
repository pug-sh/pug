package insights

import (
	"time"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// Rollup30mServes reports whether ExecuteQuery, with the 30-minute rollup on,
// serves req from it, for the external tests' routing assertions.
func Rollup30mServes(req *insightsv1.QueryRequest, now time.Time) bool {
	if canUseTopKRollup(req.GetSpec()) {
		return rollup30mWindowAligned(req.GetTimeRange(), now)
	}
	return canUseEventRollup30m(req, now)
}
