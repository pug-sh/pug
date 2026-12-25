package templates

import (
	"slices"
	"testing"
	"time"
)

func TestSourceChartColumns(t *testing.T) {
	for _, tc := range []struct {
		name             string
		visitors, others []int64
		want             []stack
	}{
		{"to one scale", []int64{0, 5, 10}, []int64{10, 5, 0}, []stack{{0, 92}, {46, 45}, {92, 0}}},
		{"an empty column", []int64{0, 10}, []int64{0, 0}, []stack{{0, 2}, {92, 0}}},
		// One visitor among hundreds still shows, and with the line between its parts no column is higher than the chart.
		{"one from the source", []int64{1, 0, 0, 1}, []int64{400, 1, 400, 1}, []stack{{2, 89}, {0, 2}, {0, 92}, {2, 2}}},
		{"one from elsewhere", []int64{400, 1}, []int64{1, 0}, []stack{{89, 2}, {2, 0}}},
		{"nobody", []int64{0, 0}, []int64{0, 0}, []stack{{0, 2}, {0, 2}}},
	} {
		if got := (SourceChart{Visitors: tc.visitors, Others: tc.others}).stacks(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSourceChartWords(t *testing.T) {
	asOf := time.Date(2026, 12, 24, 16, 35, 0, 0, time.UTC)
	for _, tc := range []struct {
		column time.Duration
		title  string
		times  [3]string // the start, the middle and the end
	}{
		{30 * time.Minute, "Visitors every half hour", [3]string{"10:35 AM", "1:35 PM", "4:35 PM"}},
		{time.Hour, "Visitors every hour", [3]string{"4:35 AM", "10:35 AM", "4:35 PM"}},
		{2 * time.Hour, "Visitors every 2 hours", [3]string{"Wed 4:35 PM", "4:35 AM", "4:35 PM"}},
		{4 * time.Hour, "Visitors every 4 hours", [3]string{"Tue 4:35 PM", "Wed 4:35 PM", "4:35 PM"}},
	} {
		a := TrafficSourceAlert{AsOf: asOf, Chart: SourceChart{ColumnLength: tc.column, Visitors: make([]int64, 12), Others: make([]int64, 12)}}
		if got := a.Chart.Title(); got != tc.title {
			t.Errorf("columns of %s: title %q, want %q", tc.column, got, tc.title)
		}
		start, middle, end := a.ChartTimes()
		if got := [3]string{start, middle, end}; got != tc.times {
			t.Errorf("columns of %s: times %q, want %q", tc.column, got, tc.times)
		}
	}
}
