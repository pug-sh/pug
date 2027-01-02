package ideas

import (
	"cmp"
	"math"
	"testing"
)

// It takes as many as it takes for the thing that tells most, which is the one that is nearest to half of them doing it.
func TestFirstAnswer(t *testing.T) {
	never := math.Inf(1)
	for _, c := range []struct {
		name      string
		came      side
		did       []float64
		by        float64 // how many people did each, as many as came to do it when unset
		comesBack bool
		want      float64
	}{
		{name: "a fifth reaches a goal and half do something", came: side{reached: 40, not: 160}, did: []float64{100}, want: 5184},
		{name: "a fifth comes back", came: side{reached: 40, not: 160}, did: []float64{100}, comesBack: true, want: 1866},
		{name: "four fifths do, which tells as little as a fifth", came: side{reached: 160, not: 40}, did: []float64{100}, want: 5184},
		{name: "one in ten does something", came: side{reached: 40, not: 160}, did: []float64{20}, want: 14400},
		{name: "the one nearest to half of them counts", came: side{reached: 40, not: 160}, did: []float64{20, 150, 120, 12}, want: 5400},
		{name: "one in a hundred does something, of whom a hundred have to", came: side{reached: 100, not: 100}, did: []float64{2}, comesBack: true, want: 11782},
		{name: "two people do something again and again, and a hundred have to", came: side{reached: 40, not: 160}, did: []float64{100}, by: 2, want: 10000},
		{name: "fifty do it, twice each", came: side{reached: 40, not: 160}, did: []float64{100}, by: 50, want: 5184},
		{name: "nobody does anything", came: side{reached: 40, not: 160}, want: never},
		{name: "nobody came", want: never},
		{name: "ten reached it", came: side{reached: 10, not: 190}, did: []float64{100}, want: 24624},
		{name: "nine reached it", came: side{reached: 9, not: 191}, did: []float64{100}, want: never},
		{name: "everybody did", came: side{reached: 200}, did: []float64{100}, want: never},
		{name: "all but nine did", came: side{reached: 191, not: 9}, did: []float64{100}, want: never},
	} {
		var things []candidate
		for _, n := range c.did {
			things = append(things, candidate{did: side{not: n}, people: cmp.Or(c.by, n)})
		}
		if got := firstAnswer(c.came, things, c.comesBack); math.Round(got) != c.want {
			t.Errorf("%s: the first answer takes %v, want %v", c.name, got, c.want)
		}
	}
}
