package ideas

import "math"

const (
	// fewestDo is how many people have to have done it since, and in how many arrivals that had others like them before.
	fewestDo = 10
	// aQuarter is how much higher the share has to be than it was. Shares also move by themselves.
	aQuarter = 0.25
)

// headcount is how many came, and how many of them did something.
type headcount struct{ came, did float64 }

func (h headcount) and(o headcount) headcount { return headcount{h.came + o.came, h.did + o.did} }

// turnout is who came on one day, or on one system and from one source: in the weeks before a try, and since it began.
type turnout struct{ before, since headcount }

func (t turnout) and(o turnout) turnout { return turnout{t.before.and(o.before), t.since.and(o.since)} }

// total puts turnouts together.
func total(of []turnout) turnout {
	var all turnout
	for _, t := range of {
		all = all.and(t)
	}
	return all
}

// moreDoIt reports whether clearly more of those who came since a try began do it than of those who came before, by the days and
// by the systems and sources they came on. people is how many did it since: one person can do it in many visits. was is what it said
// the last time: a yes stays until no more of them do it than before.
//
// An ad can bring people who do it anyway, so it sets those who came since beside people on the same system and from the same
// source. And a share goes up and down from day to day by more than chance, so it takes as much more as the days lie further
// apart than chance puts them.
func moreDoIt(days, sources []turnout, people float64, was bool) bool {
	var alike headcount // who came since, and like whom some came before. Only they count
	var expected, variance float64
	for _, s := range sources {
		then, now := s.before, s.since
		if then.came < enoughOthers || now.came == 0 {
			continue
		}
		alike = alike.and(now)
		expected += now.came * then.did / then.came
		p := (then.did + now.did + 0.5) / (then.came + now.came + 1)
		variance += now.came * now.came * p * (1 - p) * (1/then.came + 1/now.came)
	}
	if was {
		return alike.did > expected
	}
	var before, since []headcount
	for _, d := range days {
		before, since = append(before, d.before), append(since, d.since)
	}
	variance *= max(unevenness(before), unevenness(since))
	return people >= fewestDo && alike.did >= fewestDo && alike.came >= total(days).since.came/2 && alike.did >= (1+aQuarter)*expected &&
		alike.did-expected > wider*width(1)*math.Sqrt(variance)
}

// unevenness is how many times as far the shares of days lie apart as chance alone puts them, in variance, and at least 1.
func unevenness(days []headcount) float64 {
	var all headcount
	n := 0 // on how many days somebody came
	for _, d := range days {
		all = all.and(d)
		if d.came > 0 {
			n++
		}
	}
	if n < 3 || all.did == 0 || all.did == all.came {
		return 1
	}
	share, sum := all.did/all.came, 0.0
	for _, d := range days {
		if d.came > 0 {
			sum += (d.did - share*d.came) * (d.did - share*d.came) / (d.came * share * (1 - share))
		}
	}
	return max(1, sum/float64(n-1))
}
