package recordings

import (
	"math"
	"testing"
)

func TestByteBudgets(t *testing.T) {
	const recording = 2 << 20
	for name, tc := range map[string]struct{ got, want ByteBudget }{
		"a project gets four times its cap's share of a day": {ProjectByteBudget("p", 5000), ByteBudget{"p", 664 * recording}},
		"with a small cap, four recordings":                  {ProjectByteBudget("p", 10), ByteBudget{"p", 4 * recording}},
		"an org the same, of its limit":                      {OrgByteBudget("o", 20_000), ByteBudget{"o:o", 2664 * recording}},
		"a small org, its whole month in a day":              {OrgByteBudget("o", 100), ByteBudget{"o:o", 100 * recording}},
		"a number typed to mean no limit":                    {OrgByteBudget("o", math.MaxInt64), ByteBudget{"o:o", math.MaxInt64 / recording * recording}},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: got %+v, want %+v", name, tc.got, tc.want)
		}
	}
}
