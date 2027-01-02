package ideas

import (
	"math"
	"slices"
	"testing"
)

const (
	second = 1000
	minute = 60 * second
)

// walked is somebody who took these steps before until. The first two ideas are some events of the first kind.
func walked(until uint32, steps ...step) arrival {
	var a arrival
	a.walk(steps, until, []uint64{1<<0 | 1<<1})
	return a
}

// click is a step that is what the ideas say.
func click(ms uint32, ideas ...int) step {
	s := step{ms: ms}
	for _, i := range ideas {
		s.matches |= 1 << i
	}
	return s
}

// page is a page view that is what the ideas say.
func page(ms uint32, ideas ...int) step {
	s := click(ms, ideas...)
	s.matches |= opened
	return s
}

// ofKind is the step as one of the first kind.
func (s step) ofKind() step {
	s.matches |= 1 << kindBit
	return s
}

// passive is the step as something that came while they were away.
func (s step) passive() step {
	s.matches |= passive
	return s
}

func TestWalk(t *testing.T) {
	// after is the chance that comes with a step after so many others, in the nth stretch.
	after := func(steps, stretch int) phase { return phase{at: stateOf(steps, stretch), chances: 1} }
	landing := phase{at: stateOf(0, 1)} // which is none
	many := []step{page(0)}
	for i := range uint32(14) {
		many = append(many, click(second*(i+1)))
	}
	many[13].matches = 1
	var late []step
	for i := range uint32(11) {
		late = append(late, click(second*i))
	}
	late = append(late, page(11*second), click(12*second, 0))
	pushed := slices.Clone(many)
	pushed[13] = click(40*minute, 0).passive()
	tests := []struct {
		name  string
		until uint32
		steps []step
		want  arrival
	}{
		{"nothing", math.MaxUint32, nil, arrival{}},
		{"the first time counts", math.MaxUint32, []step{page(0), click(second, 0), click(2*second, 0)},
			arrival{path: []phase{landing, after(1, 1), after(2, 1)}, deeds: []deed{{idea: 0, at: 1, rest: 1}}, day: 1}},
		{"whoever only landed had no chance", math.MaxUint32, []step{page(0)}, arrival{path: []phase{landing}, day: 1}},
		{"landing on a page isn't opening it, coming back to it isn't either", math.MaxUint32, []step{page(0, 0), page(second), page(2*second, 0)},
			arrival{path: []phase{landing, after(1, 1), after(2, 1)}, landed: 1, day: 1}},
		{"an app opens before its first screen", math.MaxUint32, []step{click(0), page(second, 0), page(2*second, 1)},
			arrival{path: []phase{after(0, 1), {at: stateOf(1, 1)}, after(2, 1)}, landed: 1, deeds: []deed{{idea: 1, at: 2, rest: 1}}, day: 1}},
		{"only what comes before the outcome", 2 * second, []step{page(0), click(second), click(2*second, 0), click(3 * second)},
			arrival{path: []phase{landing, after(1, 1)}, day: 1}},
		{"a stretch with nothing else in it isn't the rest of the day", math.MaxUint32, []step{page(0), click(11*minute, 0), click(12*minute, 0), click(25*minute, 0), click(26 * minute)},
			arrival{path: []phase{landing, after(1, 2), after(2, 2), after(3, 3), after(4, 3)}, deeds: []deed{{idea: 0, at: 1, rest: 2}}, day: 3}},
		{"two ideas at once", math.MaxUint32, []step{page(0), click(second, 0, 1)},
			arrival{path: []phase{landing, after(1, 1)}, deeds: []deed{{idea: 0, at: 1, rest: 1}, {idea: 1, at: 1, rest: 1}}, day: 1}},
		{"other pages before it, without the landing", math.MaxUint32,
			[]step{page(0).ofKind(), page(second).ofKind(), page(2 * second).ofKind(), page(3*second, 0).ofKind(), page(4 * second).ofKind(), click(5 * second)},
			arrival{path: []phase{landing, after(1, 1), after(2, 1), after(3, 1), after(4, 1), after(5, 1)}, deeds: []deed{{idea: 0, at: 3, rest: 1}}, besides: []uint16{2, 4}, day: 1}},
		{"whoever landed on it isn't beside it", math.MaxUint32, []step{page(0, 0).ofKind(), page(second).ofKind()},
			arrival{path: []phase{landing, after(1, 1)}, landed: 1, besides: []uint16{0, 1}, day: 1}},
		{"from the tenth step on, some are alike", math.MaxUint32, many[:13],
			arrival{path: []phase{landing, after(1, 1), after(2, 1), after(3, 1), after(4, 1), after(5, 1), after(6, 1), after(7, 1), after(8, 1), after(9, 1), {at: stateOf(10, 1), chances: 3}}, day: 1}},
		{"how many of those came before it", math.MaxUint32, many,
			arrival{path: []phase{landing, after(1, 1), after(2, 1), after(3, 1), after(4, 1), after(5, 1), after(6, 1), after(7, 1), after(8, 1), after(9, 1), {at: stateOf(10, 1), chances: 5}}, deeds: []deed{{idea: 0, at: 10, before: 3, rest: 1}}, day: 1}},
		{"landing is none of them", math.MaxUint32, late,
			arrival{path: []phase{after(0, 1), after(1, 1), after(2, 1), after(3, 1), after(4, 1), after(5, 1), after(6, 1), after(7, 1), after(8, 1), after(9, 1), {at: stateOf(10, 1), chances: 2}}, deeds: []deed{{idea: 0, at: 10, before: 1, rest: 1}}, day: 1}},
		{"what comes while they are away makes nobody more active", math.MaxUint32, []step{page(0), click(second), click(20*minute, 0).passive(), click(40*minute, 1)},
			arrival{path: []phase{landing, after(1, 1), after(2, 2)}, deeds: []deed{{idea: 0, at: 1, before: 1, rest: 2, came: true}, {idea: 1, at: 2, rest: 1}}, day: 2}},
		{"it comes after all their chances until then", math.MaxUint32, pushed[:14],
			arrival{path: []phase{landing, after(1, 1), after(2, 1), after(3, 1), after(4, 1), after(5, 1), after(6, 1), after(7, 1), after(8, 1), after(9, 1), {at: stateOf(10, 1), chances: 3}}, deeds: []deed{{idea: 0, at: 10, before: 3, rest: 1, came: true}}, day: 1}},
		{"it comes to somebody who only landed", math.MaxUint32, []step{page(0), click(20*minute, 0).passive()},
			arrival{path: []phase{landing}, deeds: []deed{{idea: 0, at: 0, rest: 1, came: true}}, day: 1}},
		{"others of its kind come too", math.MaxUint32, []step{click(0), click(second).ofKind().passive(), click(2*second, 0).ofKind().passive()},
			arrival{path: []phase{after(0, 1)}, deeds: []deed{{idea: 0, at: 0, before: 1, rest: 1, came: true}}, besides: []uint16{1, 2}, day: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := walked(tt.until, tt.steps...)
			for i := range got.path {
				got.path[i].waited = 0 // TestHowLongTheyWaited
			}
			for i := range got.deeds {
				got.deeds[i].waited = 0
			}
			if !slices.Equal(got.path, tt.want.path) || !slices.Equal(got.deeds, tt.want.deeds) || !slices.Equal(got.besides, tt.want.besides) ||
				got.landed != tt.want.landed || got.day != tt.want.day {
				t.Errorf("walk = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// Until their next step, or until the end when they take none. What comes by itself ends no wait.
func TestHowLongTheyWaited(t *testing.T) {
	const hour = 60 * minute
	then := func(until uint32) []step { // twelve, of which two come after ten others, and one more
		var out []step
		for i := range uint32(12) {
			out = append(out, click(i*second))
		}
		return append(out, click(until))
	}
	after := func(last uint32) []uint32 { return append(slices.Repeat([]uint32{second}, 10), last) }
	var many []step
	for i := range uint32(mostSteps) {
		many = append(many, click(i*second))
	}
	many = slices.Clip(many)
	tests := []struct {
		name  string
		until uint32
		steps []step
		want  []uint32 // in each state
		deeds []uint32 // and until each thing they did or got
	}{
		{"who only landed", hour, []step{page(0)}, []uint32{hour}, nil},
		{"until the next step", hour, []step{page(0), click(3*minute, 0), click(5 * minute)}, []uint32{3 * minute, 2 * minute, 55 * minute}, []uint32{0}},
		{"a push is none", hour, []step{page(0), click(3*minute, 0).passive(), click(5 * minute)}, []uint32{5 * minute, 55 * minute}, []uint32{3 * minute}},
		{"since the last step, not the last push", hour, []step{click(0), click(minute).passive(), click(9*minute, 0).passive()}, []uint32{hour}, []uint32{9 * minute}},
		{"the longest of several in one state", 5*minute + second, then(5 * minute), after(5*minute - 11*second), nil},
		{"also when it is the last", hour, then(5 * minute), after(55 * minute), nil},
		{"until the end, when as many are read as they took", hour, many, append(slices.Repeat([]uint32{second}, 15), hour-(mostSteps-1)*second), nil},
		{"not until the end when they took more, which don't count", hour, append(many, click((mostSteps-1)*second+300, 1).passive(),
			click(mostSteps*second, 0), click(mostSteps*second+minute, 0).passive()), slices.Repeat([]uint32{second}, 16), []uint32{300}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := walked(tt.until, tt.steps...)
			var path, deeds []uint32
			for _, s := range got.path {
				path = append(path, s.waited)
			}
			for _, d := range got.deeds {
				deeds = append(deeds, d.waited)
			}
			if !slices.Equal(path, tt.want) || !slices.Equal(deeds, tt.deeds) {
				t.Errorf("they waited %d, and %d until what they did or got, want %d and %d", path, deeds, tt.want, tt.deeds)
			}
		})
	}
}

// Everybody lands on some page, so an idea about any page is about the next one.
func TestLandingOnAnyPage(t *testing.T) {
	var a arrival
	a.walk([]step{page(0, 0, 1), page(second, 0, 1)}, math.MaxUint32, []uint64{1 << 1})
	if want := []deed{{idea: 0, at: 1, rest: 1}}; !slices.Equal(a.deeds, want) || a.landed != 1<<1 {
		t.Errorf("did %+v and landed on %b, want %+v and only the second idea's page", a.deeds, a.landed, want)
	}
}

func TestStateOf(t *testing.T) {
	// Each row is one state, and no two rows are the same one.
	rows := [][][2]int{
		{{0, 1}}, {{1, 1}}, {{9, 1}}, {{10, 1}, {14, 1}}, {{15, 1}, {19, 1}}, {{20, 1}, {29, 1}}, {{30, 1}, {49, 1}}, {{50, 1}, {99, 1}}, {{100, 1}, {299, 1}},
		{{0, 2}}, {{9, 2}}, {{5, 3}, {5, 4}}, {{5, 5}, {5, 7}}, {{5, 8}, {5, 144}},
	}
	seen := map[state]int{}
	for i, row := range rows {
		for _, r := range row {
			s := stateOf(r[0], r[1])
			if j, ok := seen[s]; ok && j != i {
				t.Errorf("stateOf(%d, %d) is that of %v", r[0], r[1], rows[j])
			}
			seen[s] = i
		}
	}
	if len(seen) != len(rows) {
		t.Errorf("%d rows are %d states", len(rows), len(seen))
	}
}
