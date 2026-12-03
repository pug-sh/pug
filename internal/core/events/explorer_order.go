package events

// ExplorerOrder is the event explorer's order. The zero value is newest
// first.
type ExplorerOrder struct {
	Ascending bool
}

// direction returns the ORDER BY direction keyword, with its leading space.
func (o ExplorerOrder) direction() string {
	if o.Ascending {
		return " ASC"
	}
	return " DESC"
}

// timeOrderBy returns the time order's ORDER BY: occur_time, then event_id,
// in o's direction. It is led by the table key's minute column, which keeps
// occur_time's order, so ClickHouse reads the events in key order and stops
// at the page; ordered by occur_time alone, the same page costs a sort of
// every event in the range.
func timeOrderBy(o ExplorerOrder) []string {
	dir := o.direction()
	return []string{"toStartOfMinute(occur_time)" + dir, "occur_time" + dir, "event_id" + dir}
}
