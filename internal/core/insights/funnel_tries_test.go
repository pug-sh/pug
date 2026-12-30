package insights

import (
	"reflect"
	"testing"
)

// The spread of the tries that were timed stands for all of them, and adds up to exactly those.
func TestScaleToAll(t *testing.T) {
	spread := func(counts ...int64) *StepTiming { return &StepTiming{Distribution: counts} }
	rows := []FunnelRow{
		{Value: 20},                             // the first step has no times
		{Value: 10, Timing: spread(1, 1, 1, 0)}, // 3 of 10 were timed
		{Value: 7, Timing: spread(0, 5, 0, 2)},  // all of them
		{Value: 1, Timing: spread(0, 0, 0, 0)},  // none of them
		{Value: 0, Timing: spread(0, 0, 0, 0)},  // there were none
	}
	scaleToAll(rows)
	want := []*StepTiming{nil, spread(3, 4, 3, 0), spread(0, 5, 0, 2), nil, spread(0, 0, 0, 0)}
	for i, row := range rows {
		if !reflect.DeepEqual(row.Timing, want[i]) {
			t.Errorf("step %d: %v, want %v", i, row.Timing, want[i])
		}
	}
}
