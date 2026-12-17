package insights_test

import (
	"context"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// numericAggs are the aggregations the numeric rollup serves.
var numericAggs = []insightsv1.AggregationType{
	insightsv1.AggregationType_AGGREGATION_TYPE_SUM,
	insightsv1.AggregationType_AGGREGATION_TYPE_AVG,
	insightsv1.AggregationType_AGGREGATION_TYPE_MIN,
	insightsv1.AggregationType_AGGREGATION_TYPE_MAX,
}

// fracTolerance is how far apart, relative, the two paths may put a sum of
// fractional values, which they add in different orders (numeric-rollup.md,
// section 5).
const fracTolerance = 1e-9

// typedEvent is an event a numeric test writes: its kind, instant, whether a
// bot sent it, and its custom properties, typed as ingest types them.
type typedEvent struct {
	kind   string
	at     time.Time
	bot    bool
	custom map[string]chcol.Variant
}

// insertTypedEvents writes events to project in one insert.
func insertTypedEvents(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, project string, events ...typedEvent) {
	t.Helper()
	batch, err := ch.Conn.PrepareBatch(ctx, chq.EventsInsertStmt)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	for i, e := range events {
		var auto map[string]chcol.Variant
		if e.bot {
			auto = map[string]chcol.Variant{"$bot": chcol.NewVariantWithType(true, "Bool")}
		}
		if err := batch.Append(chq.PrepareEventInsertArgs(
			uuid.NewString(), project, "u"+strconv.Itoa(i%5), e.kind, auto, e.custom, e.at, uuid.NewString(),
		)...); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}
}

// metric is one event of a numeric spec: its kind, and agg of its property prop.
type metric struct {
	kind string
	agg  insightsv1.AggregationType
	prop string
}

// numericQuerySpec returns a spec of insight's type over ms, counting bots when
// bots is set.
func numericQuerySpec(insight insightsv1.InsightType, bots bool, ms ...metric) *insightsv1.InsightQuerySpec {
	spec := insightsv1.InsightQuerySpec_builder{InsightType: insight.Enum(), IncludeBots: proto.Bool(bots)}.Build()
	for _, m := range ms {
		spec.SetEvents(append(spec.GetEvents(), insightsv1.EventQuery_builder{
			Event:               commonv1.EventFilter_builder{Kind: proto.String(m.kind)}.Build(),
			Aggregation:         m.agg.Enum(),
			AggregationProperty: proto.String(m.prop),
		}.Build()))
	}
	return spec
}

// numericTopK returns a top K by event kind of agg of property, over scope's
// kind when scope isn't empty, keeping limit rows (0 for the default) and an
// $others row unless omitOthers, counting bots when bots is set.
func numericTopK(agg insightsv1.AggregationType, property, scope string, limit int32, omitOthers, bots bool) *insightsv1.InsightQuerySpec {
	tk := insightsv1.TopKQuery_builder{
		Dimension:      insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
		Metric:         agg.Enum(),
		MetricProperty: proto.String(property),
		Limit:          proto.Int32(limit),
		OmitOthers:     proto.Bool(omitOthers),
	}.Build()
	if scope != "" {
		tk.SetScope(commonv1.EventFilter_builder{Kind: proto.String(scope)}.Build())
	}
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(),
		TopK:        tk,
		IncludeBots: proto.Bool(bots),
	}.Build()
}

// topKName names a top K case by its metric and whether it omits $others.
func topKName(agg insightsv1.AggregationType, omitOthers bool) string {
	if omitOthers {
		return "top k " + agg.String() + " omitting others"
	}
	return "top k " + agg.String()
}

// listsAt reports whether top K rows, as numericPaths.result keys them, list
// kind at v.
func listsAt(rows map[string]float64, kind string, v float64) bool {
	for k, got := range rows {
		if strings.HasSuffix(k, "|"+kind+"|false") && got == v {
			return true
		}
	}
	return false
}

// numericReq returns a request for spec over [from, to) in tz.
func numericReq(spec *insightsv1.InsightQuerySpec, tz string, from, to time.Time, g insightsv1.Granularity) *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec:        spec,
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build(),
		Granularity: g.Enum(),
		Timezone:    proto.String(tz),
	}.Build()
}

// numericPaths are the two paths a numeric test compares: raw events, read with
// the event rollup on as a server without the numeric rollup reads them, and
// the numeric rollup.
type numericPaths struct {
	raw, rolled *insights.Executor
	now         time.Time
}

func newNumericPaths(ch *testutil.TestClickHouse) numericPaths {
	return numericPaths{
		raw:    insights.NewExecutor(ch.Conn, insights.WithRollup30m(true)),
		rolled: insights.NewExecutor(ch.Conn, insights.WithRollup30m(true), insights.WithNumericRollup30m(true)),
		now:    time.Now(),
	}
}

// result runs req on ex and returns its numbers: each trends point, keyed as
// flattenTrendsAt keys it, the segmentation total, or each top K row, keyed by
// its rank, its kind and whether it is the $others row.
func (p numericPaths) result(ctx context.Context, t *testing.T, ex *insights.Executor, project string, req *insightsv1.QueryRequest) map[string]float64 {
	t.Helper()
	resp, err := insights.ExecuteQuery(ctx, ex, project, req, p.now)
	if err != nil {
		t.Fatalf("ExecuteQuery: %v", err)
	}
	if insight := req.GetSpec().GetInsightType(); insight == insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION {
		return map[string]float64{"total": resp.GetSegmentation().GetTotal()}
	} else if insight == insightsv1.InsightType_INSIGHT_TYPE_TOP_K {
		out := map[string]float64{}
		for i, r := range resp.GetTopK().GetRows() {
			out[strconv.Itoa(i)+"|"+r.GetDimensionValue()+"|"+strconv.FormatBool(r.GetIsOthers())] = r.GetValue()
		}
		return out
	}
	return flattenTrendsAt(resp.GetTrends().GetSeries())
}

// compare checks that the numeric rollup serves req, then fails unless it and
// raw events give the same numbers, within tol relative. It returns raw's.
func (p numericPaths) compare(ctx context.Context, t *testing.T, project string, req *insightsv1.QueryRequest, tol float64) map[string]float64 {
	t.Helper()
	if !insights.NumericRollup30mServes(req, p.now) {
		t.Fatal("the numeric rollup does not serve this request; it would compare raw with raw")
	}
	got := p.result(ctx, t, p.rolled, project, req)
	want := p.result(ctx, t, p.raw, project, req)
	if len(got) != len(want) {
		t.Errorf("rollup gave %d numbers, raw %d:\nrollup %v\n   raw %v", len(got), len(want), got, want)
		return want
	}
	for k, w := range want {
		if g, ok := got[k]; !ok || !sameNumber(g, w, tol) {
			t.Errorf("%s: rollup %v (present %t), raw %v", k, g, ok, w)
		}
	}
	return want
}

// sameNumber reports whether a and b agree within tol relative, with NaN equal
// to NaN and each infinity equal to itself.
func sameNumber(a, b, tol float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.IsNaN(a) && math.IsNaN(b)
	}
	// Past here, an infinity would be within any tolerance of a finite number.
	if a == b || math.IsInf(a, 0) || math.IsInf(b, 0) {
		return a == b
	}
	return math.Abs(a-b) <= tol*math.Max(math.Abs(a), math.Abs(b))
}

// seedNumericParity writes, at seedParity's instants, a play and a view event
// with numbers and a tap with none, every 7th event a bot's. A play carries dur
// (Int64), frac (Float64, fractional) and load.time-ms; a view carries dur, of
// both signs, and frac. On the window's second day, the plays of the local hour
// from 13:00 carry no number: noDur returns that hour.
func seedNumericParity(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, z parityZone) (noDur time.Time) {
	t.Helper()
	noDur = z.from.AddDate(0, 0, 1).Add(13 * time.Hour)
	var events []typedEvent
	i := 0
	add := func(kind string, at time.Time, custom map[string]chcol.Variant) {
		events = append(events, typedEvent{kind: kind, at: at, bot: i%7 == 3, custom: custom})
		i++
	}
	for d := z.from; !d.After(z.to); d = d.AddDate(0, 0, 1) {
		for _, mark := range []time.Time{d, d.Add(13 * time.Hour), d.Add(13*time.Hour + 30*time.Minute)} {
			for _, at := range []time.Time{mark.Add(-time.Minute), mark.Add(time.Minute)} {
				n := int64(i)
				if !at.Before(noDur) && at.Before(noDur.Add(time.Hour)) {
					add("play", at, map[string]chcol.Variant{"label": tkmText("none")})
				} else {
					add("play", at, map[string]chcol.Variant{
						"dur":          tkmInt(1 + n%40),
						"frac":         tkmFloat(float64(n%13)*0.37 + 0.01),
						"load.time-ms": tkmInt(100 + n),
					})
				}
				add("view", at, map[string]chcol.Variant{"dur": tkmInt(n%17 - 8), "frac": tkmFloat(float64(n%11)*1.13 + 0.07)})
				add("tap", at, map[string]chcol.Variant{"label": tkmText("x")})
			}
		}
	}
	insertTypedEvents(ctx, t, ch, z.project(), events...)
	return noDur
}

// TestIntegration_NumericRollupMatchesRaw runs every query shape the numeric
// rollup serves against raw events, on a server whose zone isn't UTC, in the
// zones of the event rollup's parity test. Each case first checks that the
// numeric rollup serves it, so a fall to raw can't pass unnoticed.
func TestIntegration_NumericRollupMatchesRaw(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	// Migration 022 built the numeric rollup over the harness's empty events
	// table, so every event seeded below reaches it.
	ch := testutil.SetupClickHouseIST(t)
	ctx := context.Background()
	paths := newNumericPaths(ch)
	const (
		trends       = insightsv1.InsightType_INSIGHT_TYPE_TRENDS
		segmentation = insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION
		sum          = insightsv1.AggregationType_AGGREGATION_TYPE_SUM
		hour         = insightsv1.Granularity_GRANULARITY_HOUR
		day          = insightsv1.Granularity_GRANULARITY_DAY
	)
	grans := []insightsv1.Granularity{hour, day, insightsv1.Granularity_GRANULARITY_WEEK, insightsv1.Granularity_GRANULARITY_MONTH}

	zones := parityZones(t)
	for _, z := range zones {
		noDur := seedNumericParity(ctx, t, ch, z)
		t.Run(z.name, func(t *testing.T) {
			for _, g := range grans {
				for _, agg := range numericAggs {
					name := g.String() + " " + agg.String()
					t.Run(name, func(t *testing.T) {
						req := parityReq(z, numericQuerySpec(trends, false, metric{"play", agg, "dur"}), g, z.to)
						if want := paths.compare(ctx, t, z.project(), req, 0); len(want) == 0 {
							t.Fatal("raw returned nothing: the seed misses the window")
						}
					})
					// A kind named twice goes raw (numericRollupFor), so each spec here
					// names a kind once.
					t.Run(name+" two kinds", func(t *testing.T) {
						spec := numericQuerySpec(trends, false, metric{"play", agg, "dur"}, metric{"view", agg, "frac"})
						paths.compare(ctx, t, z.project(), parityReq(z, spec, g, z.to), fracTolerance)
					})
				}
			}
			for _, agg := range numericAggs {
				t.Run("segmentation "+agg.String(), func(t *testing.T) {
					spec := numericQuerySpec(segmentation, false, metric{"play", agg, "dur"}, metric{"view", agg, "dur"})
					if want := paths.compare(ctx, t, z.project(), parityReq(z, spec, day, z.to), 0); want["total"] == 0 {
						t.Error("raw gave 0: the seed misses the window")
					}
				})
				t.Run("day with bots "+agg.String(), func(t *testing.T) {
					spec := numericQuerySpec(trends, true, metric{"play", agg, "dur"}, metric{"view", agg, "frac"})
					paths.compare(ctx, t, z.project(), parityReq(z, spec, day, z.to), fracTolerance)
				})
				t.Run("segmentation with bots "+agg.String(), func(t *testing.T) {
					spec := numericQuerySpec(segmentation, true, metric{"play", agg, "frac"})
					paths.compare(ctx, t, z.project(), parityReq(z, spec, day, z.to), fracTolerance)
				})
				t.Run("day load.time-ms "+agg.String(), func(t *testing.T) {
					spec := numericQuerySpec(trends, false, metric{"play", agg, "load.time-ms"})
					paths.compare(ctx, t, z.project(), parityReq(z, spec, day, z.to), 0)
				})
			}
			for _, agg := range numericAggs {
				for _, omit := range []bool{false, true} {
					t.Run(topKName(agg, omit), func(t *testing.T) {
						req := parityReq(z, numericTopK(agg, "dur", "", 2, omit, false), day, z.to)
						if want := paths.compare(ctx, t, z.project(), req, 0); len(want) == 0 {
							t.Fatal("raw returned nothing: the seed misses the window")
						}
					})
					t.Run(topKName(agg, omit)+" in play", func(t *testing.T) {
						paths.compare(ctx, t, z.project(), parityReq(z, numericTopK(agg, "dur", "play", 2, omit, false), day, z.to), 0)
					})
				}
				t.Run(topKName(agg, false)+" with bots", func(t *testing.T) {
					paths.compare(ctx, t, z.project(), parityReq(z, numericTopK(agg, "frac", "", 0, false, true), day, z.to), fracTolerance)
				})
			}
			// tap holds no dur, so it ranks at 0 on both paths.
			t.Run("top k lists tap", func(t *testing.T) {
				want := paths.compare(ctx, t, z.project(), parityReq(z, numericTopK(sum, "dur", "", 0, false, false), day, z.to), 0)
				if !listsAt(want, "tap", 0) {
					t.Errorf("raw does not list tap at 0: %v", want)
				}
			})
			// A bucket of plays without dur: a 0 on both paths, where the hour's
			// events are, rather than no point.
			t.Run("hour without dur", func(t *testing.T) {
				req := parityReq(z, numericQuerySpec(trends, false, metric{"play", sum, "dur"}), hour, z.to)
				want := paths.compare(ctx, t, z.project(), req, 0)
				key := "play|map[]|" + noDur.UTC().Format(time.RFC3339)
				if v, ok := want[key]; !ok || v != 0 {
					t.Errorf("raw's point at %s = %v (present %t), want a 0: the seed holds no bucket without dur", key, v, ok)
				}
			})
		})
	}

	// The cases below seed their own projects: a query repeated within
	// analyticsCacheTTL is answered from ClickHouse's query cache, which an
	// insert doesn't invalidate.
	kolkata := zones[0]

	// A live window: to is now, off the grid, and rounded up to the next bucket.
	t.Run("live window", func(t *testing.T) {
		now := paths.now
		local := now.In(kolkata.loc)
		from := time.Date(local.Year(), local.Month(), local.Day()-2, 0, 0, 0, 0, kolkata.loc)
		const project = "proj_numeric_live"
		var events []typedEvent
		for i, ago := range []time.Duration{time.Minute, 29 * time.Minute, 31 * time.Minute, 5 * time.Hour, 30 * time.Hour} {
			events = append(events, typedEvent{kind: "play", at: now.Add(-ago), custom: map[string]chcol.Variant{"dur": tkmInt(int64(3 + i))}})
		}
		insertTypedEvents(ctx, t, ch, project, events...)
		for _, agg := range numericAggs {
			t.Run(agg.String(), func(t *testing.T) {
				// The browser's clock: behind the server's now by the request's flight time.
				req := numericReq(numericQuerySpec(trends, false, metric{"play", agg, "dur"}), kolkata.tz, from, now.Add(-300*time.Millisecond), hour)
				if want := paths.compare(ctx, t, project, req, 0); len(want) == 0 {
					t.Fatal("raw returned nothing: the seed misses the window")
				}
			})
		}
	})

	// A closed preset ends at 23:59:59.999 local, and ExecuteQuery moves it to
	// midnight on both paths.
	t.Run("inclusive end", func(t *testing.T) {
		const project = "proj_numeric_inclusive"
		end := kolkata.to.Add(-time.Millisecond)
		// One insert, so one part: see the event rollup's inclusive end case.
		var events []typedEvent
		for i, at := range []time.Time{kolkata.from, kolkata.from.Add(36 * time.Hour), kolkata.to.Add(-time.Minute), end, kolkata.to} {
			events = append(events, typedEvent{kind: "play", at: at, custom: map[string]chcol.Variant{"dur": tkmInt(int64(1) << i)}})
		}
		insertTypedEvents(ctx, t, ch, project, events...)
		seg := numericReq(numericQuerySpec(segmentation, false, metric{"play", sum, "dur"}), kolkata.tz, kolkata.from, end, day)
		// Every event but the one at kolkata.to, the first instant past the window.
		if want := paths.compare(ctx, t, project, seg, 0); want["total"] != 1+2+4+8 {
			t.Errorf("raw sums %v, want 15", want["total"])
		}
		paths.compare(ctx, t, project, numericReq(numericQuerySpec(trends, false, metric{"play", sum, "dur"}), kolkata.tz, kolkata.from, end, day), 0)
	})

	// from and a past to off the grid: the partial buckets at both ends come
	// from events. Events sit on each side of each edge and of the buckets next
	// to it, and only the events inside the edges hold edge_only.
	from, to := kolkata.from.Add(10*time.Minute), kolkata.to.Add(-50*time.Minute)
	t.Run("from and to off the grid", func(t *testing.T) {
		const project = "proj_numeric_edges"
		var events []typedEvent
		for i, at := range []time.Time{
			from.Add(-time.Minute), from.Add(time.Minute), from.Add(19 * time.Minute), from.Add(21 * time.Minute),
			to.Add(-11 * time.Minute), to.Add(-9 * time.Minute), to.Add(-time.Minute), to.Add(time.Minute),
			kolkata.from.Add(36 * time.Hour),
		} {
			n := int64(i)
			custom := map[string]chcol.Variant{"dur": tkmInt(1 + n), "frac": tkmFloat(0.1*float64(n) + 0.05)}
			if i == 1 || i == 2 || i == 5 || i == 6 {
				custom["edge_only"] = tkmInt(10 + n)
			}
			events = append(events,
				typedEvent{kind: "play", at: at, bot: i == 2, custom: custom},
				typedEvent{kind: "view", at: at, custom: map[string]chcol.Variant{"frac": tkmFloat(0.3*float64(n) + 0.02)}})
		}
		insertTypedEvents(ctx, t, ch, project, events...)
		for _, agg := range numericAggs {
			for _, g := range []insightsv1.Granularity{hour, day} {
				t.Run(g.String()+" "+agg.String(), func(t *testing.T) {
					spec := numericQuerySpec(trends, false, metric{"play", agg, "dur"}, metric{"view", agg, "frac"})
					paths.compare(ctx, t, project, numericReq(spec, kolkata.tz, from, to, g), fracTolerance)
				})
			}
			t.Run("segmentation "+agg.String(), func(t *testing.T) {
				spec := numericQuerySpec(segmentation, false, metric{"play", agg, "dur"})
				paths.compare(ctx, t, project, numericReq(spec, kolkata.tz, from, to, day), 0)
			})
			for _, omit := range []bool{false, true} {
				t.Run(topKName(agg, omit), func(t *testing.T) {
					paths.compare(ctx, t, project, numericReq(numericTopK(agg, "dur", "", 2, omit, false), kolkata.tz, from, to, day), 0)
				})
			}
			t.Run("edge_only "+agg.String(), func(t *testing.T) {
				seg := numericQuerySpec(segmentation, false, metric{"play", agg, "edge_only"})
				if want := paths.compare(ctx, t, project, numericReq(seg, kolkata.tz, from, to, day), 0); want["total"] == 0 {
					t.Error("raw gave 0: the edges hold no edge_only")
				}
				trend := numericQuerySpec(trends, true, metric{"play", agg, "edge_only"})
				paths.compare(ctx, t, project, numericReq(trend, kolkata.tz, from, to, hour), 0)
				topK := numericTopK(agg, "edge_only", "", 0, false, true)
				if want := paths.compare(ctx, t, project, numericReq(topK, kolkata.tz, from, to, day), 0); !listsAt(want, "view", 0) {
					t.Errorf("raw does not list view, which holds no edge_only, at 0: %v", want)
				}
			})
		}
	})

	// Two kinds tie at the limit: both paths keep the one whose name sorts
	// first, and put the other in $others.
	t.Run("top k ties at the limit", func(t *testing.T) {
		const project = "proj_numeric_ties"
		at := kolkata.from.Add(36 * time.Hour)
		var events []typedEvent
		for _, k := range []struct {
			kind string
			dur  int64
		}{{"top", 100}, {"tie_b", 50}, {"tie_a", 50}, {"low", 1}} {
			events = append(events, typedEvent{kind: k.kind, at: at, custom: map[string]chcol.Variant{"dur": tkmInt(k.dur)}})
		}
		insertTypedEvents(ctx, t, ch, project, events...)
		for _, agg := range numericAggs {
			for _, omit := range []bool{false, true} {
				t.Run(topKName(agg, omit), func(t *testing.T) {
					req := numericReq(numericTopK(agg, "dur", "", 2, omit, false), kolkata.tz, kolkata.from, kolkata.to, day)
					if want := paths.compare(ctx, t, project, req, 0); want["1|tie_a|false"] != 50 {
						t.Errorf("raw's second row is not tie_a at 50, so the tie misses the limit: %v", want)
					}
				})
			}
		}
	})

	// The edges alone hold rows that decide an answer, and no number: a seek
	// only inside from's partial bucket, and plays without dur only inside
	// to's. Raw lists seek at 0 and gives to's hour a 0, so the rollup has to
	// read the edges' events, not only their values.
	t.Run("edges without a number", func(t *testing.T) {
		const project = "proj_numeric_bare_edges"
		none := map[string]chcol.Variant{"label": tkmText("x")}
		insertTypedEvents(ctx, t, ch, project,
			typedEvent{kind: "play", at: kolkata.from.Add(36 * time.Hour), custom: map[string]chcol.Variant{"dur": tkmInt(5)}},
			typedEvent{kind: "seek", at: from.Add(time.Minute), custom: none},
			typedEvent{kind: "play", at: to.Add(-5 * time.Minute), custom: none},
			typedEvent{kind: "play", at: to.Add(-time.Minute), custom: none})
		toHour := "play|map[]|" + kolkata.to.Add(-time.Hour).UTC().Format(time.RFC3339)
		for _, agg := range numericAggs {
			t.Run(agg.String(), func(t *testing.T) {
				trend := numericReq(numericQuerySpec(trends, false, metric{"play", agg, "dur"}), kolkata.tz, from, to, hour)
				want := paths.compare(ctx, t, project, trend, 0)
				if v, ok := want[toHour]; !ok || v != 0 || len(want) != 2 {
					t.Errorf("raw gave %v, want 5 at the middle's hour and 0 at %s", want, toHour)
				}
				topK := numericReq(numericTopK(agg, "dur", "", 0, false, false), kolkata.tz, from, to, day)
				if want := paths.compare(ctx, t, project, topK, 0); !listsAt(want, "seek", 0) {
					t.Errorf("raw does not list seek at 0: %v", want)
				}
			})
		}
	})

	// Kinds that share no hour on even days: a play's hour holds no view and a
	// view's no play, which raw's single scan gives as a 0 and ExecuteQuery
	// fills on the rollup path. On odd days the two share an hour.
	t.Run("kinds apart", func(t *testing.T) {
		const project = "proj_numeric_apart"
		var events []typedEvent
		for i, d := 0, kolkata.from; d.Before(kolkata.to); i, d = i+1, d.AddDate(0, 0, 1) {
			viewAt := d.Add(9 * time.Hour)
			if i%2 == 0 {
				viewAt = d.Add(11 * time.Hour)
			}
			events = append(events,
				typedEvent{kind: "play", at: d.Add(9 * time.Hour), custom: map[string]chcol.Variant{"dur": tkmInt(int64(2 + i))}},
				typedEvent{kind: "view", at: viewAt, custom: map[string]chcol.Variant{"frac": tkmFloat(0.25*float64(i) + 0.1)}})
		}
		insertTypedEvents(ctx, t, ch, project, events...)
		filled := "view|map[]|" + kolkata.from.Add(9*time.Hour).UTC().Format(time.RFC3339)
		for _, agg := range numericAggs {
			for _, g := range []insightsv1.Granularity{hour, day} {
				t.Run(g.String()+" "+agg.String(), func(t *testing.T) {
					spec := numericQuerySpec(trends, false, metric{"play", agg, "dur"}, metric{"view", agg, "frac"})
					want := paths.compare(ctx, t, project, numericReq(spec, kolkata.tz, kolkata.from, kolkata.to, g), fracTolerance)
					if v, ok := want[filled]; g == hour && (!ok || v != 0) {
						t.Errorf("raw's view at the first play's hour = %v (present %t), want a 0", v, ok)
					}
				})
			}
		}
	})

	// Segmentation reads the first event's aggregation and property over every
	// event's kind, on both paths, even where the events differ.
	t.Run("segmentation of differing events", func(t *testing.T) {
		const project = "proj_numeric_differing"
		at := kolkata.from.Add(36 * time.Hour)
		insertTypedEvents(ctx, t, ch, project,
			typedEvent{kind: "play", at: at, custom: map[string]chcol.Variant{"dur": tkmInt(3), "frac": tkmFloat(0.5)}},
			typedEvent{kind: "view", at: at, custom: map[string]chcol.Variant{"dur": tkmInt(7), "frac": tkmFloat(0.25)}},
			typedEvent{kind: "view", at: at.Add(time.Hour), custom: map[string]chcol.Variant{"dur": tkmInt(11), "frac": tkmFloat(0.75)}},
			typedEvent{kind: "tap", at: at, custom: map[string]chcol.Variant{"dur": tkmInt(100)}})
		spec := numericQuerySpec(segmentation, false, metric{"play", sum, "dur"}, metric{"view", insightsv1.AggregationType_AGGREGATION_TYPE_AVG, "frac"})
		// The sum of dur over plays and views, and not taps.
		if want := paths.compare(ctx, t, project, numericReq(spec, kolkata.tz, kolkata.from, kolkata.to, day), 0); want["total"] != 3+7+11 {
			t.Errorf("raw gave %v, want 21", want["total"])
		}
	})

	// A project with no events: segmentation answers 0, and trends and top K
	// no rows, on and off the grid.
	t.Run("empty project", func(t *testing.T) {
		const project = "proj_numeric_empty"
		for _, w := range []struct {
			name     string
			from, to time.Time
		}{{"on the grid", kolkata.from, kolkata.to}, {"off the grid", from, to}} {
			for _, agg := range numericAggs {
				t.Run(w.name+" "+agg.String(), func(t *testing.T) {
					seg := numericReq(numericQuerySpec(segmentation, false, metric{"play", agg, "dur"}), kolkata.tz, w.from, w.to, day)
					if want := paths.compare(ctx, t, project, seg, 0); want["total"] != 0 {
						t.Errorf("raw gave %v, want 0", want["total"])
					}
					trend := numericReq(numericQuerySpec(trends, false, metric{"play", agg, "dur"}), kolkata.tz, w.from, w.to, day)
					if want := paths.compare(ctx, t, project, trend, 0); len(want) != 0 {
						t.Errorf("raw gave %v, want no points", want)
					}
					topK := numericReq(numericTopK(agg, "dur", "", 2, false, false), kolkata.tz, w.from, w.to, day)
					if want := paths.compare(ctx, t, project, topK, 0); len(want) != 0 {
						t.Errorf("raw gave %v, want no rows", want)
					}
				})
			}
		}
	})
}

// TestIntegration_NumericRollupAloneReadsAClosedEndAsSent queries a closed UTC
// preset, which ends at 23:59:59.999, with only the numeric rollup on: the
// window as sent, so not the value at to. Raw reads it so, and the rollup must
// too, inside the live slack and past it.
func TestIntegration_NumericRollupAloneReadsAClosedEndAsSent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const project = "proj_numeric_closed_end"
	from := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	end := from.Add(24*time.Hour - time.Millisecond)
	var events []typedEvent
	for at, dur := range map[time.Time]int64{from.Add(12 * time.Hour): 1, end.Add(-15 * time.Minute): 2, end: 8} {
		events = append(events, typedEvent{kind: "play", at: at, custom: map[string]chcol.Variant{"dur": tkmInt(dur)}})
	}
	insertTypedEvents(ctx, t, ch, project, events...)
	spec := numericQuerySpec(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, false, metric{"play", insightsv1.AggregationType_AGGREGATION_TYPE_SUM, "dur"})
	req := numericReq(spec, "UTC", from, end, insightsv1.Granularity_GRANULARITY_DAY)
	if !insights.NumericRollupAloneServes(req, end.Add(time.Minute)) {
		t.Fatal("the numeric rollup alone does not serve this request")
	}
	numeric := insights.NewExecutor(ch.Conn, insights.WithNumericRollup30m(true))
	for name, run := range map[string]struct {
		ex  *insights.Executor
		now time.Time
	}{
		"raw":                      {insights.NewExecutor(ch.Conn), end.Add(time.Minute)},
		"numeric inside the slack": {numeric, end.Add(time.Minute)},
		"numeric past the slack":   {numeric, end.Add(2*time.Minute + time.Second)},
	} {
		resp, err := insights.ExecuteQuery(ctx, run.ex, project, req, run.now)
		if err != nil {
			t.Fatalf("%s: ExecuteQuery: %v", name, err)
		}
		if got := resp.GetSegmentation().GetTotal(); got != 1+2 {
			t.Errorf("%s: SUM = %v, want 3, leaving out the value at to", name, got)
		}
	}
}

// TestIntegration_NumericRollupReadsValuesAsRaw gives each row of the table in
// numeric-rollup.md, section 1, its own project, beside an absent key and the
// copied screenName, and checks that the numeric rollup reads each value as raw
// events do: the same SUM, AVG, MIN and MAX, exactly, with NaN equal to NaN.
func TestIntegration_NumericRollupReadsValuesAsRaw(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	paths := newNumericPaths(ch)
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	texts := func(vs ...string) []chcol.Variant {
		out := make([]chcol.Variant, len(vs))
		for i, v := range vs {
			out[i] = tkmText(v)
		}
		return out
	}
	date := chcol.NewVariantWithType(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), "DateTime64(3)")
	rows := []struct {
		name, prop string
		values     []chcol.Variant
	}{
		{"int64", "v", []chcol.Variant{tkmInt(42), tkmInt(-7), tkmInt(0)}},
		{"int64 past 2^53", "v", []chcol.Variant{tkmInt(9007199254740993)}},
		{"float64", "v", []chcol.Variant{tkmFloat(0.1), tkmFloat(12.5)}},
		{"float64 1.7091", "v", []chcol.Variant{tkmFloat(1.7091)}},
		{"float64 5e-324", "v", []chcol.Variant{tkmFloat(5e-324)}},
		{"float64 nan and inf", "v", []chcol.Variant{tkmFloat(math.NaN()), tkmFloat(math.Inf(1))}},
		{"numeric text", "v", texts("12.5", "1e3", "+5", "0012", ".5", "5.", "98765")},
		{"nan and inf text", "v", texts("nan", "NaN", "inf", "Infinity", "-inf", "1e400")},
		{"not numbers", "v", texts("", "abc", " 42", "42 ", "0x1A", "1,5", "1_000")},
		{"bool and date", "v", []chcol.Variant{chcol.NewVariantWithType(true, "Bool"), date}},
		{"absent", "v", nil},
		{"screenName", "screenName", []chcol.Variant{tkmInt(42), tkmText("7.5"), tkmFloat(1.5)}},
	}
	for i, r := range rows {
		project := "proj_numeric_values_" + strconv.Itoa(i)
		// Each value on its own event, hours apart over two days, beside an event
		// without the key.
		events := []typedEvent{{kind: "play", at: from.Add(time.Hour), custom: map[string]chcol.Variant{"other": tkmInt(5)}}}
		for j, v := range r.values {
			events = append(events, typedEvent{kind: "play", at: from.Add(time.Duration(2+7*j) * time.Hour), custom: map[string]chcol.Variant{r.prop: v}})
		}
		insertTypedEvents(ctx, t, ch, project, events...)
		t.Run(r.name, func(t *testing.T) {
			for _, agg := range numericAggs {
				for _, insight := range []insightsv1.InsightType{insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, insightsv1.InsightType_INSIGHT_TYPE_TRENDS} {
					t.Run(insight.String()+" "+agg.String(), func(t *testing.T) {
						req := numericReq(numericQuerySpec(insight, false, metric{"play", agg, r.prop}), "", from, from.AddDate(0, 0, 2), insightsv1.Granularity_GRANULARITY_DAY)
						paths.compare(ctx, t, project, req, 0)
					})
				}
			}
		})
	}
}

// TestIntegration_NumericRollupDuplicateOvercountDocumented pins the numeric
// rollup's accepted tradeoff, as rollup_duplicate_overcount_documented pins the
// event rollup's: an event delivered twice adds its value to the rollup twice,
// while raw events drop the copy when parts merge. SUM doubles; MIN and MAX
// can't change.
func TestIntegration_NumericRollupDuplicateOvercountDocumented(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	paths := newNumericPaths(ch)
	const project = "proj_numeric_dup"
	occur := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	eventID, sessionID := uuid.NewString(), uuid.NewString()
	// The same event twice, with an identical dedup key: an at-least-once
	// redelivery or a client's retry. Each insert fires the view.
	for range 2 {
		batch, err := ch.Conn.PrepareBatch(ctx, chq.EventsInsertStmt)
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if err := batch.Append(chq.PrepareEventInsertArgs(eventID, project, "alice", "play", nil,
			map[string]chcol.Variant{"dur": tkmInt(7)}, occur, sessionID)...); err != nil {
			t.Fatalf("append: %v", err)
		}
		if err := batch.Send(); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	// Merge the raw table's parts, so raw reads the deduplicated truth, as it does
	// in production once ClickHouse merges them.
	if err := ch.Conn.Exec(ctx, "OPTIMIZE TABLE events FINAL"); err != nil {
		t.Fatalf("optimize events: %v", err)
	}

	total := func(agg insightsv1.AggregationType) (rolled, raw float64) {
		t.Helper()
		req := numericReq(numericQuerySpec(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, false, metric{"play", agg, "dur"}),
			"", occur.Truncate(24*time.Hour), occur.Truncate(24*time.Hour).AddDate(0, 0, 1), insightsv1.Granularity_GRANULARITY_DAY)
		if !insights.NumericRollup30mServes(req, paths.now) {
			t.Fatal("the numeric rollup does not serve this request")
		}
		return paths.result(ctx, t, paths.rolled, project, req)["total"], paths.result(ctx, t, paths.raw, project, req)["total"]
	}
	if rolled, raw := total(insightsv1.AggregationType_AGGREGATION_TYPE_SUM); raw != 7 || rolled != 2*raw {
		t.Errorf("SUM: rollup %v, raw %v; want raw 7 and the rollup twice it", rolled, raw)
	}
	for _, agg := range []insightsv1.AggregationType{insightsv1.AggregationType_AGGREGATION_TYPE_MIN, insightsv1.AggregationType_AGGREGATION_TYPE_MAX} {
		if rolled, raw := total(agg); rolled != 7 || raw != 7 {
			t.Errorf("%s: rollup %v, raw %v, want 7 each", agg, rolled, raw)
		}
	}
}
