package insights

import (
	"strings"
	"testing"
	"time"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// The rollup predicate renders as `cookieless = ?` (arg 0); its absence means
// the query merges rows across both key values.
const rollupCookielessPred = "cookieless = ?"

func TestCookielessExclusion_RollupBuilders(t *testing.T) {
	uu := insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS

	t.Run("trends_unique_users_filters_flag", func(t *testing.T) {
		req := rollupDayReq(rollupTrendsSpec(uu, "page_view", ""))
		q, err := buildTrendsFromRollup(req, "proj_123")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(q.SQL(), rollupCookielessPred) {
			t.Errorf("rollup UNIQUE_USERS must filter the flag column:\n%s", q.SQL())
		}
	})

	t.Run("trends_total_reads_all_rows", func(t *testing.T) {
		req := rollupDayReq(rollupTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, "page_view", ""))
		q, err := buildTrendsFromRollup(req, "proj_123")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(q.SQL(), "cookieless") {
			t.Errorf("rollup TOTAL must merge both flag values:\n%s", q.SQL())
		}
	})

	t.Run("trends_breakdown_top_vals_ranks_same_population", func(t *testing.T) {
		req := rollupDayReq(rollupTrendsSpec(uu, "page_view", "$country"))
		q, err := buildTrendsFromRollup(req, "proj_123")
		if err != nil {
			t.Fatal(err)
		}
		// Predicate must appear in BOTH the top_vals CTE and the per-event query.
		if got := strings.Count(q.SQL(), rollupCookielessPred); got != 2 {
			t.Errorf("expected flag predicate in top_vals CTE and event query (2), got %d:\n%s", got, q.SQL())
		}
	})

	t.Run("mixed_agg_breakdown_ranks_over_the_first_events_population", func(t *testing.T) {
		// Every branch keeps the values events[0] ranks, so every branch's ranking
		// CTE counts events[0]'s rows over the population events[0]'s metric
		// counts: all traffic for TOTAL, consented only for UNIQUE_USERS. A
		// branch ranking over its own metric's population would name values the
		// first event's series fold into $others.
		pv := rollupEventSpec{"page_view", insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL}
		su := rollupEventSpec{"signup", uu}

		forward, err := buildTrendsFromRollup(rollupDayReq(rollupTrendsSpecFor("$country", pv, su)), "proj_123")
		if err != nil {
			t.Fatal(err)
		}
		reversed, err := buildTrendsFromRollup(rollupDayReq(rollupTrendsSpecFor("$country", su, pv)), "proj_123")
		if err != nil {
			t.Fatal(err)
		}

		// Asserted on top_grain_<i>, which is where the scan (and therefore the
		// population predicate) lives; top_vals_<i> only sums that CTE's output.
		for _, c := range []struct {
			order      string
			sql        string
			restricted bool // events[0] is the UNIQUE_USERS event
		}{
			{"forward", forward.SQL(), false},
			{"reversed", reversed.SQL(), true},
		} {
			for _, name := range []string{"top_grain_0", "top_grain_1"} {
				if got := strings.Contains(cteBody(t, c.sql, name), rollupCookielessPred); got != c.restricted {
					t.Errorf("%s: %s excludes cookieless = %v, want %v:\n%s", c.order, name, got, c.restricted, c.sql)
				}
			}
		}
	})

	t.Run("toggle_keeps_fast_path", func(t *testing.T) {
		spec := rollupTrendsSpec(uu, "page_view", "")
		spec.SetIncludeCookieless(true)
		req := rollupDayReq(spec)
		q, usedRollup, err := trendsQueryForExecution(req, "proj_123", time.Now(), useDailyRollup)
		if err != nil {
			t.Fatal(err)
		}
		if !usedRollup {
			t.Error("include_cookieless=true must NOT force the raw path")
		}
		if strings.Contains(q.SQL(), "cookieless") {
			t.Errorf("included: no flag predicate, states merge:\n%s", q.SQL())
		}
	})

	t.Run("exclusion_keeps_fast_path", func(t *testing.T) {
		req := rollupDayReq(rollupTrendsSpec(uu, "page_view", ""))
		_, usedRollup, err := trendsQueryForExecution(req, "proj_123", time.Now(), useDailyRollup)
		if err != nil {
			t.Fatal(err)
		}
		if !usedRollup {
			t.Error("default exclusion must stay on the rollup fast path (flag is a key column)")
		}
	})

	t.Run("segmentation_unique_users_filters_flag", func(t *testing.T) {
		req := rollupDayReq(rollupSegSpec(uu, "page_view"))
		q, err := buildSegmentationFromRollup(req, "proj_123")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(q.SQL(), rollupCookielessPred) {
			t.Errorf("rollup segmentation UNIQUE_USERS must filter the flag column:\n%s", q.SQL())
		}
	})

	t.Run("topk_unique_users_filters_flag_total_does_not", func(t *testing.T) {
		uuReq := rollupDayReq(rollupTopKSpec(insightsv1.TopKQuery_DIMENSION_PROPERTY, "$pathname", "", uu))
		q, err := buildTopKFromRollup(uuReq, "proj_123")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(q.SQL(), rollupCookielessPred) {
			t.Errorf("rollup topK UNIQUE_USERS must filter the flag column:\n%s", q.SQL())
		}

		totReq := rollupDayReq(rollupTopKSpec(insightsv1.TopKQuery_DIMENSION_PROPERTY, "$pathname", "", insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL))
		q, err = buildTopKFromRollup(totReq, "proj_123")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(q.SQL(), "cookieless") {
			t.Errorf("rollup topK TOTAL must merge both flag values:\n%s", q.SQL())
		}
	})
}
