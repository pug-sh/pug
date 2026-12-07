package events

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

// ExplorerSort names what the event explorer orders by. The zero value is
// ExplorerSortTime.
type ExplorerSort string

const (
	// ExplorerSortTime orders by occur_time, then event_id. It is the only
	// order that pages.
	ExplorerSortTime ExplorerSort = ""
	// ExplorerSortKind orders by event name.
	ExplorerSortKind ExplorerSort = "kind"
	// ExplorerSortProperty orders by a property stored in a column of its
	// own, named by ExplorerOrder.Property.
	ExplorerSortProperty ExplorerSort = "property"
)

// sortedOrderSlack is how many rows past the page an order other than time
// reads. A redelivered event has a row per delivery until a merge folds them,
// so a page holding more copies than this comes back short.
const sortedOrderSlack = 16

// toStartOfMinute returns a DateTime, which wraps outside these instants and
// would misplace an event in the time order. A time range binds as a DateTime
// and keeps to them anyway, so a read without one is held to them.
var minuteKeyFrom, minuteKeyTo = time.Unix(0, 0).UTC(), time.Unix(math.MaxUint32, 0).UTC()

// ErrInvalidExplorerOrder is returned for an order the explorer cannot serve.
var ErrInvalidExplorerOrder = errors.New("events: invalid explorer order")

// ExplorerOrder is the event explorer's order. The zero value is newest
// first. Every order but time returns one page, and lists the newest event
// first among equal values.
type ExplorerOrder struct {
	Sort      ExplorerSort
	Ascending bool
	// Property is set exactly when Sort is ExplorerSortProperty.
	Property string
}

// pages reports whether o pages with a cursor. Only the time order does: the
// others rank every event in the range, and a cursor would rank them all
// again for each page.
func (o ExplorerOrder) pages() bool {
	return o.Sort == ExplorerSortTime
}

// direction returns the ORDER BY direction keyword, with its leading space.
func (o ExplorerOrder) direction() string {
	if o.Ascending {
		return " ASC"
	}
	return " DESC"
}

// orderBy returns o's ORDER BY, or ErrInvalidExplorerOrder for an order the
// explorer cannot serve.
func (o ExplorerOrder) orderBy() ([]string, error) {
	if (o.Sort == ExplorerSortProperty) != (o.Property != "") {
		return nil, fmt.Errorf("%w: a property goes with the property sort and no other", ErrInvalidExplorerOrder)
	}
	dir := o.direction()
	switch o.Sort {
	case ExplorerSortTime:
		// Led by the table key's minute column, which keeps occur_time's
		// order, so ClickHouse reads the events in key order and stops at
		// the page. Ordered by occur_time alone, the same page costs a sort
		// of every event in the range.
		return []string{"toStartOfMinute(occur_time)" + dir, "occur_time" + dir, "event_id" + dir}, nil
	case ExplorerSortKind:
		return []string{"lowerUTF8(kind)" + dir, "kind" + dir, "occur_time DESC"}, nil
	case ExplorerSortProperty:
		// The projection is interpolated, and a property kept in a map would
		// read the map of every event in the range, so only a column is let
		// through.
		if !slices.Contains(chq.PromotedAutoProperties(), o.Property) {
			return nil, fmt.Errorf("%w: the property is not stored in a column of its own", ErrInvalidExplorerOrder)
		}
		return propertyOrderBy(chq.AutoPropertyProjectionFor(o.Property, ""), dir), nil
	default:
		return nil, fmt.Errorf("%w: unknown sort %q", ErrInvalidExplorerOrder, o.Sort)
	}
}

// propertyOrderBy returns a property sort's ORDER BY over p, keyed as the
// person list is: an event with no value comes last in both directions, a
// finite number sorts as a number and before text when ascending, and text
// compares case-insensitively, then exactly, so values that differ only in
// case still have one order. A flag has no numeric projection and sorts as
// its text, and a Bool column such as $mobile reads false when unset, so it
// is never empty.
func propertyOrderBy(p chq.AutoPropertyProjection, dir string) []string {
	keys := []string{"(" + p.StringSQL + " != '') DESC"}
	if p.NumericSQL != "" {
		finite := fmt.Sprintf("if(isFinite(%s), %s, NULL)", p.NumericSQL, p.NumericSQL)
		keys = append(keys, "isNull("+finite+")"+dir, "ifNull("+finite+", 0)"+dir)
	}
	return append(keys, "lowerUTF8("+p.StringSQL+")"+dir, p.StringSQL+dir, "occur_time DESC")
}

// distinctEvents returns the first n of evts with distinct event ids, keeping
// the first row of each. A redelivered event has a row per delivery until a
// merge folds them.
func distinctEvents(evts []Event, n int) []Event {
	seen := make(map[string]struct{}, len(evts))
	out := evts[:0]
	for _, e := range evts {
		if len(out) == n {
			break
		}
		if _, ok := seen[e.EventID]; ok {
			continue
		}
		seen[e.EventID] = struct{}{}
		out = append(out, e)
	}
	return out
}
