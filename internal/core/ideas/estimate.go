package ideas

import "math"

// firstAnswer is how many have to come until a search can say of the first of these things whether it holds up, going by who came
// so far. It is infinite when nobody can say.
//
// A test has its answer once the whole range of what it can't rule out is a quarter of the others' share, or of those who didn't
// reach the outcome when those are fewer. How wide that is follows from how many did the thing and how many reached the outcome.
// By how much the range is wider than these alone would make it, and which of all things is the first to have an answer, is
// measured: with these two factors 9 in 10 answers came by the day that was named, with 8, 30 and 100 things alike, and also
// where most people go no further than the page they land on. Coming back is tested in two ways of which either can say no, so
// its first answer comes with fewer people than a goal's. None comes before fewestTry people have done the thing, as no search
// tries it until then.
func firstAnswer(came side, things []candidate, comesBack bool) float64 {
	wider := 4.5
	if comesBack {
		wider = 2.7
	}
	least := math.Inf(1)
	if min(came.reached, came.not) < fewestReached {
		return least
	}
	p := came.reached / came.n()
	for _, c := range things {
		s := c.did.n() / came.n()
		least = min(least, max(wider*wider*16*p*(1-p)/(min(p, 1-p)*min(p, 1-p)*s*(1-s)), came.n()*fewestTry/c.people))
	}
	return least
}
