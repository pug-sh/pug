package insights

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// each is one person at every amount.
func each(amounts ...float64) []peopleAt {
	var rows []peopleAt
	for _, amount := range amounts {
		rows = append(rows, peopleAt{amount, 1})
	}
	return rows
}

// drawn writes ranges as text: "10 to 20: 3" is 3 people there, and an end that a range doesn't have is "...".
func drawn(ranges []*insightsv1.HowOftenRange) string {
	end := func(has bool, v float64) string {
		if !has {
			return "..."
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	parts := make([]string, len(ranges))
	for i, r := range ranges {
		parts[i] = fmt.Sprintf("%s to %s: %d", end(r.HasFrom(), r.GetFrom()), end(r.HasTo(), r.GetTo()), r.GetPersonCount())
	}
	return strings.Join(parts, ", ")
}

func TestTimesRanges(t *testing.T) {
	const upTo100 = "1 to 1: 0, 2 to 2: 0, 3 to 3: 0, 4 to 5: 0, 6 to 10: 0, 11 to 20: 0, 21 to 50: 0, 51 to 100: "
	for _, tc := range []struct {
		name string
		rows []peopleAt
		want string
	}{
		{"once and twice", []peopleAt{{1, 40}, {2, 7}}, "1 to 1: 40, 2 to 2: 7"},
		{"nobody at some", each(2, 7), "1 to 1: 0, 2 to 2: 1, 3 to 3: 0, 4 to 5: 0, 6 to 10: 1"},
		{
			"both ends of every range up to 100",
			each(1, 2, 3, 4, 5, 6, 10, 11, 20, 21, 50, 51, 100),
			"1 to 1: 1, 2 to 2: 1, 3 to 3: 1, 4 to 5: 2, 6 to 10: 2, 11 to 20: 2, 21 to 50: 2, 51 to 100: 2",
		},
		{
			"both ends of every range past 100",
			each(101, 200, 201, 500, 501, 1000, 1001, 2000, 2001, 5000, 5001, 10000, 10001, 70000),
			upTo100 + "0, 101 to 200: 2, 201 to 500: 2, 501 to 1000: 2, 1001 to 2000: 2, 2001 to 5000: 2, 5001 to 10000: 2, 10001 to ...: 2",
		},
		{"one person at 60", []peopleAt{{1, 40}, {60, 1}}, "1 to 1: 40, 2 to 2: 0, 3 to 3: 0, 4 to 5: 0, 6 to 10: 0, 11 to 20: 0, 21 to 50: 0, 51 to 100: 1"},
		{"nobody past a range", []peopleAt{{100, 30}, {101, 10}}, upTo100 + "30, 101 to 200: 10"},
		{"a twentieth past 100", []peopleAt{{100, 95}, {101, 2}, {300, 2}, {3000, 1}}, upTo100 + "95, 101 to ...: 5"},
		{"more than a twentieth past 100", []peopleAt{{100, 113}, {101, 1}, {300, 4}, {3000, 1}}, upTo100 + "113, 101 to 200: 1, 201 to ...: 5"},
		{"a twentieth past 200", []peopleAt{{100, 50}, {200, 45}, {600, 3}, {3000, 2}}, upTo100 + "50, 101 to 200: 45, 201 to ...: 5"},
		{"one person of five past 100", []peopleAt{{100, 4}, {70000, 1}}, upTo100 + "4, 101 to ...: 1"},
		{"everybody past 10,000", []peopleAt{{10001, 3}, {70000, 40}}, upTo100 + "0, 101 to 200: 0, 201 to 500: 0, 501 to 1000: 0, 1001 to 2000: 0, 2001 to 5000: 0, 5001 to 10000: 0, 10001 to ...: 43"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := drawn(timesRanges(tc.rows)); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestSumRanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []peopleAt
		want string
	}{
		{"one price, bought up to three times", each(9.99, 19.98, 29.97), "0 to 10: 1, 10 to 20: 1, 20 to 30: 1"},
		{"round sums", each(10, 20, 30, 40, 50), "10 to 20: 1, 20 to 30: 1, 30 to 40: 1, 40 to 50: 1, 50 to 60: 1"},
		{"whole numbers", each(1, 2, 3, 4, 5), "1 to 2: 1, 2 to 3: 1, 3 to 4: 1, 4 to 5: 1, 5 to 6: 1"},
		{"some who paid nothing", each(0, 9.99, 19.98), "0 to 5: 1, 5 to 10: 1, 10 to 15: 0, 15 to 20: 1"},
		{"a gap", each(9.99, 19.98, 29.97, 69.93), "0 to 10: 1, 10 to 20: 1, 20 to 30: 1, 30 to 40: 0, 40 to 50: 0, 50 to 60: 0, 60 to 70: 1"},
		{"close to each other, far from 0", each(999, 1001), "990 to 1000: 1, 1000 to 1010: 1"},
		{"on both sides of a power of ten", []peopleAt{{99.95, 40}, {99.97, 30}, {99.99, 28}, {100, 2}}, "99.9 to 100: 98, 100 to 100.1: 2"},
		{"cents", each(0.001, 0.002, 0.003), "0.001 to 0.002: 1, 0.002 to 0.003: 1, 0.003 to 0.004: 1"},
		{"a hair under a round number", each(0.7999999999999999, 0.9, 1), "0.8 to 0.9: 1, 0.9 to 1: 1, 1 to 1.1: 1"},
		{"tenths", each(0.3, 0.6, 0.7), "0.3 to 0.4: 1, 0.4 to 0.5: 0, 0.5 to 0.6: 0, 0.6 to 0.7: 1, 0.7 to 0.8: 1"},
		{"millions of millions", each(1e12, 2e12), "1000000000000 to 2000000000000: 1, 2000000000000 to 3000000000000: 1"},

		{"everybody the same", []peopleAt{{25, 7}}, "20 to 40: 7"},
		{"everybody one price", []peopleAt{{9.99, 7}}, "5 to 10: 7"},
		{"everybody a round one", []peopleAt{{10, 7}}, "10 to 20: 7"},
		{"everybody a hair under a round one", []peopleAt{{0.19999999999999998, 7}}, "0.2 to 0.4: 7"},
		{"everybody a thousand", []peopleAt{{1000, 7}}, "1000 to 2000: 7"},
		{"everybody nothing", []peopleAt{{0, 7}}, "0 to 1: 7"},
		{"everybody the same refund", []peopleAt{{-25, 7}}, "-40 to -20: 7"},

		{"refunds", []peopleAt{{-19.99, 3}, {0, 5}, {19.99, 40}, {39.98, 20}},
			"-20 to -10: 3, -10 to 0: 0, 0 to 10: 5, 10 to 20: 40, 20 to 30: 0, 30 to 40: 20"},
		{"a few far above", []peopleAt{{10, 40}, {20, 30}, {30, 28}, {5000, 2}},
			"10 to 20: 40, 20 to 30: 30, 30 to 40: 28, 40 to ...: 2"},
		{"a few far below", []peopleAt{{-5000, 2}, {10, 40}, {20, 30}, {30, 28}},
			"... to 10: 2, 10 to 20: 40, 20 to 30: 30, 30 to 40: 28"},
		{"a few at both ends", []peopleAt{{-5000, 2}, {10, 40}, {20, 30}, {30, 26}, {5000, 2}},
			"... to 10: 2, 10 to 20: 40, 20 to 30: 30, 30 to 40: 26, 40 to ...: 2"},
		{"more than a few far above", []peopleAt{{10, 40}, {20, 30}, {30, 24}, {5000, 6}},
			"0 to 5000: 94, 5000 to 10000: 6"},
		{"one of eleven far above", append(each(5, 8, 12, 17, 23, 31, 38, 44, 47, 50), peopleAt{5000, 1}),
			"0 to 10: 2, 10 to 20: 2, 20 to 30: 1, 30 to 40: 2, 40 to 50: 2, 50 to 60: 1, 60 to ...: 1"},
		{"fewer and fewer", []peopleAt{{10, 500}, {30, 250}, {50, 125}, {70, 62}, {90, 31}, {110, 16}, {130, 8}, {150, 4}, {170, 2}, {190, 1}, {2000, 1}},
			"0 to 20: 500, 20 to 40: 250, 40 to 60: 125, 60 to 80: 62, 80 to 100: 31, 100 to ...: 32"},
		{"nearly all nothing", []peopleAt{{0, 96}, {10, 1}, {20, 1}, {35, 1}, {50, 1}},
			"0 to 10: 96, 10 to 20: 1, 20 to 30: 1, 30 to 40: 1, 40 to 50: 0, 50 to 60: 1"},
		{"nearly all nothing, a few far above", []peopleAt{{0, 96}, {10, 2}, {10000, 2}}, "0 to 100: 98, 100 to ...: 2"},
		{"nearly all one price, a few far above", []peopleAt{{9.99, 95}, {19.98, 2}, {500, 3}}, "5 to 10: 95, 10 to ...: 5"},
		{"nearly all one price, a few more than one", []peopleAt{{9.99, 95}, {19.98, 3}, {29.97, 2}}, "0 to 10: 95, 10 to 20: 3, 20 to 30: 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := drawn(sumRanges(tc.rows)); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// Whatever the sums, their ranges hold everybody, are at most ten of one round width without a gap, and
// have few people past an end that is missing.
func TestSumRangesHoldEverybody(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	shapes := map[string]func() float64{
		"even":       func() float64 { return random.Float64() * 300 },
		"skewed":     func() float64 { return math.Exp(random.NormFloat64()*1.5 + 3) },
		"both signs": func() float64 { return random.NormFloat64() * 1e6 },
		"far from 0": func() float64 { return 5000 + random.Float64()*30 },
		"one price":  func() float64 { return 4.99 * float64(1+random.IntN(40)) },
		"tiny":       func() float64 { return random.ExpFloat64() / 1e4 },
		"mostly 0":   func() float64 { return max(0, random.NormFloat64()-1.8) * 1000 },
	}
	for name, sum := range shapes {
		for run := range 300 {
			counts := map[float64]int64{}
			people := int64(1 + random.IntN(400))
			for range people {
				counts[downToFourDigits(sum())]++
			}
			var rows []peopleAt
			for amount, n := range counts {
				rows = append(rows, peopleAt{amount, n})
			}
			slices.SortFunc(rows, func(a, b peopleAt) int { return int(math.Copysign(1, a.amount-b.amount)) })

			ranges := sumRanges(rows)
			fail := func(format string, args ...any) {
				t.Helper()
				t.Fatalf("%s, run %d: %s\n%s\nof %v", name, run, fmt.Sprintf(format, args...), drawn(ranges), rows)
			}
			if len(ranges) == 0 || len(ranges) > 10 {
				fail("%d ranges", len(ranges))
			}
			few := people / 20
			if people >= 10 {
				few = max(few, 1)
			}
			width := 0.0
			for i, r := range ranges {
				if !r.HasFrom() && i > 0 || !r.HasTo() && i < len(ranges)-1 {
					fail("range %d lacks an end", i)
				}
				if (!r.HasFrom() || !r.HasTo()) && (r.GetPersonCount() == 0 || r.GetPersonCount() > few) {
					fail("%d of %d people past an end", r.GetPersonCount(), people)
				}
				if i > 0 && r.GetFrom() != ranges[i-1].GetTo() {
					fail("a gap before range %d", i)
				}
				if r.HasFrom() && r.HasTo() {
					w := r.GetTo() - r.GetFrom()
					if width != 0 && math.Abs(w-width) > 1e-9*max(math.Abs(r.GetTo()), math.Abs(r.GetFrom())) {
						fail("range %d is %v wide, another %v", i, w, width)
					}
					width = w
				}
				var inside int64
				for _, row := range rows {
					// A sum is only as exact as its four digits.
					slack := math.Abs(row.amount) * 1e-9
					if (!r.HasFrom() || row.amount >= r.GetFrom()-slack) && (!r.HasTo() || row.amount < r.GetTo()-slack) {
						inside += row.people
					}
				}
				if inside != r.GetPersonCount() {
					fail("range %d has %d people, want %d", i, r.GetPersonCount(), inside)
				}
			}
			if width > 0 {
				digits := strconv.FormatFloat(width, 'e', 6, 64)
				if !slices.Contains([]string{"1.000000", "2.000000", "5.000000"}, strings.Split(digits, "e")[0]) {
					fail("ranges %v wide", width)
				}
			}
		}
	}
}

// downToFourDigits is what the query groups a sum by.
func downToFourDigits(sum float64) float64 {
	if sum == 0 {
		return 0
	}
	digit := math.Pow10(int(math.Floor(math.Log10(math.Abs(sum)))) - 3)
	return math.Floor(sum/digit+1e-6) * digit
}
