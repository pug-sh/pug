package recordings_test

import (
	"context"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/recordings"
)

func TestNewPeriodRefusesAnEmptyOrBackwardsPeriod(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	if p, err := recordings.NewPeriod(start, end); err != nil || !p.Start().Equal(start) || !p.End().Equal(end) {
		t.Fatalf("NewPeriod(%v, %v) = %v, %v", start, end, p, err)
	}
	for _, tc := range []struct {
		name       string
		start, end time.Time
	}{
		{"zero start", time.Time{}, end},
		{"zero end", start, time.Time{}},
		{"empty", start, start},
		{"backwards", end, start},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := recordings.NewPeriod(tc.start, tc.end); err == nil {
				t.Fatal("built the period, want an error")
			}
		})
	}
}

// A Period NewPeriod didn't build would key the counters at year 1, so the limits
// refuse it before reading or writing any.
func TestLimitsRefuseTheZeroPeriod(t *testing.T) {
	l := recordings.NewLimits(nil, nil, nil, time.Now)
	ctx := context.Background()
	if _, _, err := l.Used(ctx, "proj1", "org1", recordings.Period{}); err == nil {
		t.Error("Used: no error for the zero period")
	}
	in := recordings.CountInput{ProjectID: "proj1", OrgID: "org1", SessionID: "s", StreamID: "t",
		Span: time.Minute, MinDuration: time.Second, ProjectCap: new(int64(10))}
	if _, err := l.Reached(ctx, in); err == nil {
		t.Error("Reached: no error for the zero period")
	}
	if _, err := l.Count(ctx, in); err == nil {
		t.Error("Count: no error for the zero period")
	}
}
