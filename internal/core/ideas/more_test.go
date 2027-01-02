package ideas

import (
	"math"
	"testing"
)

// daily are so many days on which as many people came each, from one source, and so many of them did something, in turns.
func daily(source string, days int, came float64, did ...float64) []showed {
	var out []showed
	for d := range days {
		out = append(out, showed{day: d, source: source, came: came, did: did[d%len(did)]})
	}
	return out
}

// showed is who came on a day from one source.
type showed struct {
	day    int
	source string
	headcount
}

// turnouts are those of the days and of the sources.
func turnouts(before, since []showed) (days, sources []turnout) {
	dayAt, sourceAt := map[int]int{}, map[string]int{}
	add := func(s showed, day int, t turnout) {
		if _, known := dayAt[day]; !known {
			dayAt[day], days = len(days), append(days, turnout{})
		}
		if _, known := sourceAt[s.source]; !known {
			sourceAt[s.source], sources = len(sources), append(sources, turnout{})
		}
		days[dayAt[day]] = days[dayAt[day]].and(t)
		sources[sourceAt[s.source]] = sources[sourceAt[s.source]].and(t)
	}
	for _, s := range before {
		add(s, s.day, turnout{before: s.headcount})
	}
	for _, s := range since {
		add(s, 1000+s.day, turnout{since: s.headcount})
	}
	return days, sources
}

func TestWhetherMoreDoIt(t *testing.T) {
	// A tenth of 100 a day did it in the four weeks before.
	before := daily("Direct", 28, 100, 10)
	for _, c := range []struct {
		name          string
		before, since []showed
		people        float64 // who did it since, unless each came once
		was, want     bool
	}{
		{name: "half as many more", before: before, since: daily("Direct", 7, 100, 15), want: true},
		{name: "as many", before: before, since: daily("Direct", 7, 100, 10)},
		{name: "fewer", before: before, since: daily("Direct", 7, 100, 5)},
		{name: "nobody came since", before: before},
		{name: "nobody came before", since: daily("Direct", 7, 100, 15)},
		{name: "nobody did it before", before: daily("Direct", 28, 100, 0), since: daily("Direct", 7, 100, 2), want: true},
		{name: "nobody did it at all", before: daily("Direct", 28, 100, 0), since: daily("Direct", 7, 100, 0)},
		{name: "what chance can do", before: before, since: daily("Direct", 7, 100, 13)},
		{name: "the same share of more people", before: before, since: daily("Direct", 28, 100, 13), want: true},
		{name: "a fifth more, for certain", before: daily("Direct", 28, 10_000, 1000), since: daily("Direct", 28, 10_000, 1200)},
		{name: "a quarter more, for certain", before: daily("Direct", 28, 10_000, 1000), since: daily("Direct", 28, 10_000, 1250), want: true},
		{name: "only nine people", before: daily("Direct", 28, 100, 0), since: daily("Direct", 9, 10, 1)},
		{name: "ten people", before: daily("Direct", 28, 100, 0), since: daily("Direct", 10, 10, 1), want: true},
		{
			name: "nine from where they came before, and nine others", before: daily("Direct", 28, 100, 0),
			since: append(daily("Direct", 9, 10, 1), daily("Email", 9, 5, 1)...),
		},
		{
			name: "ten from where they came before, and ten others", before: daily("Direct", 28, 100, 0),
			since: append(daily("Direct", 10, 10, 1), daily("Email", 10, 5, 1)...), want: true,
		},
		{name: "nine people in many visits", before: before, since: daily("Direct", 7, 100, 15), people: 9},
		{name: "ten people in many visits", before: before, since: daily("Direct", 7, 100, 15), people: 10, want: true},
		{
			name:   "an ad that brings those who do it anyway",
			before: append(daily("Direct", 28, 90, 9), daily("Paid Search", 28, 10, 5)...),
			since:  append(daily("Direct", 7, 90, 9), daily("Paid Search", 7, 900, 450)...),
		},
		{name: "days that were as uneven before", before: daily("Direct", 28, 100, 2, 18), since: daily("Direct", 7, 100, 18, 12)},
		{name: "one day that is out of the ordinary", before: before, since: daily("Direct", 7, 100, 10, 10, 10, 10, 10, 10, 60)},
		{
			name:   "mostly people from where only four came before",
			before: append(daily("Direct", 28, 100, 10), daily("Email", 1, 4, 0)...),
			since:  append(daily("Direct", 7, 100, 15), daily("Email", 7, 110, 99)...),
		},
		{
			name:   "mostly people from where five came before",
			before: append(daily("Direct", 28, 100, 10), daily("Email", 1, 5, 0)...),
			since:  append(daily("Direct", 7, 100, 15), daily("Email", 7, 110, 99)...), want: true,
		},
		{
			name: "half of them from where nobody came before", before: before,
			since: append(daily("Direct", 7, 100, 15), daily("Email", 7, 100, 0)...), want: true,
		},
		{name: "once it was so, a little is enough", before: before, since: daily("Direct", 28, 100, 11), was: true, want: true},
		{name: "until no more do it than before", before: before, since: daily("Direct", 28, 100, 10), was: true},
		{name: "or nobody comes from where they came before", before: before, since: daily("Email", 28, 100, 50), was: true},
	} {
		days, sources := turnouts(c.before, c.since)
		if c.people == 0 {
			c.people = total(days).since.did
		}
		if got := moreDoIt(days, sources, c.people, c.was); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Only days on which somebody came say anything, and two of them say too little.
func TestHowUnevenDaysAre(t *testing.T) {
	day := func(did float64) headcount { return headcount{100, did} }
	nobody := headcount{}
	for _, c := range []struct {
		name string
		days []headcount
		want float64
	}{
		{"no day", nil, 1},
		{"days alike", []headcount{day(20), day(20), day(20)}, 1},
		{"days as far apart as chance puts them, or less", []headcount{day(18), day(20), day(22)}, 1},
		{"one day that stands out", []headcount{day(10), day(10), day(40)}, 18.75},
		{"and a day on which nobody came", []headcount{day(10), nobody, day(10), day(40)}, 18.75},
		{"two days", []headcount{day(10), day(40)}, 1},
		{"two days and one on which nobody came", []headcount{day(10), nobody, day(40)}, 1},
		{"nobody did it", []headcount{day(0), day(0), day(0)}, 1},
		{"everybody did", []headcount{day(100), day(100), day(100)}, 1},
	} {
		if got := unevenness(c.days); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s: they lie %v times as far apart, want %v", c.name, got, c.want)
		}
	}
}
