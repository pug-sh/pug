package seed

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
)

// The demo is "Pug & Pals", a fictional direct-to-consumer dog supply store
// (food, treats, toys, grooming, gear, home) with a web storefront, iOS/Android
// apps, and a paid "Pug Club" membership. A Script tells who comes to it and
// what happens there.
//
// Realism rules that every session follows:
//   - Sessions are stateful: a checkout funnel carries one cart through
//     product_viewed, add_to_cart, checkout_started and purchase with
//     consistent product ids and amounts.
//   - Event names and property shapes follow the well-known event catalog
//     in proto/common/events/v1 (purchase, screen_view, signin, ...).
//   - Device/OS/browser combinations are coherent (Safari only on Apple
//     platforms, $device absent on Windows/Linux desktops like a real UA
//     parse, $mobile true for phones and apps).
//   - A small share of traffic is crawler/bot sessions carrying low
//     $bot_score and $verified_bot, so bot filters have data.

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// weightedIndex draws an index of weights, each as often as its weight says.
func weightedIndex(r *rand.Rand, weights []int) int {
	total := 0
	for _, w := range weights {
		total += w
	}
	if total <= 0 {
		// All-zero or empty weights have no valid weighted pick; return the
		// first index rather than panicking in IntN(0). Every caller passes a
		// non-empty, positive-weight table today, so this only guards a future
		// degenerate one.
		return 0
	}
	n := r.IntN(total)
	for i, w := range weights {
		n -= w
		if n < 0 {
			return i
		}
	}
	return len(weights) - 1
}

func shortID(r *rand.Rand) string {
	return fmt.Sprintf("%08x", r.Uint32())
}

func round2(x float64) float64 {
	return math.Round(x*100) / 100
}

func round5(x float64) float64 {
	return math.Round(x*100000) / 100000
}

func copyProps(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src)+4)
	maps.Copy(dst, src)
	return dst
}
