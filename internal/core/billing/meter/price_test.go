package meter

import (
	"math"
	"slices"
	"testing"
)

func TestPriceTiers(t *testing.T) {
	cases := []struct {
		name      string
		rates     []string
		tiers     []int64
		wantTiers []int64
		wantOK    bool
	}{
		{"exact cents", []string{"0.0011", "0.0009"}, []int64{1_900_000, 100_000}, []int64{2090, 90}, true},
		{"a half rounds up", []string{"0.0011", "0.0009"}, []int64{0, 105_000}, []int64{0, 95}, true},
		{"under a half rounds down", []string{"0.0011"}, []int64{1_000}, []int64{1}, true},
		{"each tier rounds on its own", []string{"0.0005", "0.0005"}, []int64{1_000, 1_000}, []int64{1, 1}, true},
		{"rates for other tiers", []string{"0.0011"}, []int64{1, 2}, nil, false},
		{"a rate that is not a number", []string{"x"}, []int64{1}, nil, false},
		{"a total past int64", []string{"2"}, []int64{math.MaxInt64}, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, ok := priceTiers(900, tc.rates, tc.tiers)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			var sum int64
			for _, c := range tc.wantTiers {
				sum += c
			}
			if !slices.Equal(b.TierCents, tc.wantTiers) || b.FixedFeeCents != 900 || b.TotalCents != 900+sum {
				t.Fatalf("bill = %+v, want tiers %v on a 900 cent fee", b, tc.wantTiers)
			}
		})
	}
}
