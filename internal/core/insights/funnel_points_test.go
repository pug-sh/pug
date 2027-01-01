package insights_test

import (
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
)

// A funnel with points always has a limit, and the answer says which: the one asked for, or one that fits the dates.
func TestFunnelPointsGoByALimit(t *testing.T) {
	const day = 24 * time.Hour
	e, to := insights.NewExecutor(insightstest.Empty{}), utc(3, 16, 0, 0)
	for _, tc := range []struct {
		dates, limit, want time.Duration
	}{
		{time.Hour, 0, time.Hour},
		{2 * day, 0, time.Hour},
		{2*day + time.Hour, 0, time.Hour}, // two days, and the clocks went back
		{3*day - time.Hour, 0, day},       // three, and they went forward
		{13*day + time.Hour, 0, day},
		{14*day - time.Hour, 0, 7 * day},
		{365 * day, 0, 7 * day},
		{day, 30 * day, 30 * day},
		{365 * day, time.Minute, time.Minute},
	} {
		req := overTime(funnelReq(tc.limit, funnelStep("app_open"), funnelStep("purchase")))
		req.SetTimeRange(statsRange(to.Add(-tc.dates), to))
		result := askFunnel(t, e, "acme", req)
		if got := result.GetConversionWindow().AsDuration(); got != tc.want {
			t.Errorf("over %s with a limit of %s, the answer goes by %s, want %s", tc.dates, tc.limit, got, tc.want)
		}
		req.GetSpec().SetIncludePoints(false)
		if result := askFunnel(t, e, "acme", req); result.HasConversionWindow() {
			t.Errorf("over %s without points, the answer has the limit %s", tc.dates, result.GetConversionWindow().AsDuration())
		}
	}
}
