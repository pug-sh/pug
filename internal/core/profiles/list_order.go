package profiles

import (
	"errors"
	"fmt"
	"strings"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

// ListSort names the column the person list is ordered by. The zero value
// orders by create time.
type ListSort string

const (
	ListSortCreateTime ListSort = "create_time"
	ListSortFirstSeen  ListSort = "first_seen"
	ListSortLastSeen   ListSort = "last_seen"
	// ListSortLastPassiveEvent orders by ProfileActivitySummary.LastPassiveEvent, and
	// ListSortLastEvent by the later of that and LastSeen.
	ListSortLastPassiveEvent ListSort = "last_passive_event"
	ListSortLastEvent        ListSort = "last_event"

	ListSortPageviews   ListSort = "pageviews"
	ListSortTotalEvents ListSort = "total_events"
	ListSortSessions    ListSort = "sessions"
	ListSortProperty    ListSort = "property"
	// ListSortEventCount and ListSortEventValue order by EventSummary, so they
	// need a ListParams.Event.
	ListSortEventCount ListSort = "event_count"
	ListSortEventValue ListSort = "event_value"
)

// PropertySource says where a ListSortProperty order reads its value.
type PropertySource string

const (
	// PropertySourceProfile reads a profile trait from the properties JSON.
	PropertySourceProfile PropertySource = "profile"
	// PropertySourceAuto reads one of the activity summary's latest values,
	// such as $browser or $country.
	PropertySourceAuto PropertySource = "auto"
)

// ListProperty names the property a ListSortProperty order reads.
type ListProperty struct {
	Name   string
	Source PropertySource
}

// ListOrder is the person list's order: a column, its direction and, for
// ListSortProperty, the property. A person with no value in the column comes
// last in both directions, and the person id breaks ties in the order's
// direction. It is comparable, so a page token can be checked against the
// order it is replayed under.
type ListOrder struct {
	Sort      ListSort
	Ascending bool
	// Property is set exactly when Sort is ListSortProperty.
	Property ListProperty
}

// ErrInvalidListOrder is returned for an order List cannot serve.
var ErrInvalidListOrder = errors.New("profiles: invalid list order")

// Validate reports whether List can serve o. It runs the same checks List
// does before it builds the query, where a property name is interpolated.
func (o ListOrder) Validate() error {
	_, err := listKeyExprsFor(o)
	return err
}

// AutoPropertySummaryExpr returns the expression for an auto property a person
// carries: one of the activity summary's latest values, over personsQuery's
// p alias. An identified person with no activity row reads it as NULL, so it
// is coalesced to the empty string. Filters and the property sort share this
// list.
func AutoPropertySummaryExpr(name string) (string, error) {
	switch name {
	case "$browser":
		return "coalesce(p.latest_browser, '')", nil
	case "$browserVersion":
		return "coalesce(p.latest_browser_version, '')", nil
	case "$os":
		return "coalesce(p.latest_os, '')", nil
	case "$osVersion":
		return "coalesce(p.latest_os_version, '')", nil
	case "$device":
		return "coalesce(p.latest_device, '')", nil
	case "$country":
		return "coalesce(p.latest_country, '')", nil
	case "$region":
		return "coalesce(p.latest_region, '')", nil
	case "$city":
		return "coalesce(p.latest_city, '')", nil
	default:
		return "", fmt.Errorf("unsupported auto property %q for profile list", name)
	}
}

// listKeyTextChars is how many characters of a property value the order
// compares. A page token carries the value, and a trait can be longer than a
// query may be, so values that agree on these characters tie and their ids
// order them.
const listKeyTextChars = 128

// MaxListKeyTextBytes bounds ListKey.Text: listKeyTextChars characters of at
// most 4 bytes of UTF-8 each.
const MaxListKeyTextBytes = 4 * listKeyTextChars

// ListKey is a listed person's place in a ListOrder, which the next page seeks
// past. HasValue is false for a person with no value in the column, whom only
// the id orders. Int is the key of the time sorts (epoch milliseconds) and the
// count sorts, and Number of ListSortEventValue. A property key is IsText (the
// value does not read as a finite number), Number (the value, when it does) and
// Text (its first listKeyTextChars characters).
type ListKey struct {
	ID       string
	HasValue bool
	Int      int64
	IsText   bool
	Number   float64
	Text     string
}

// listKeyExprs are the expressions an order sorts and seeks on, over
// personsQuery's p alias and withListEvent's ep. has is a UInt8 that is 1 when
// the person has a value in the column, or empty when everyone does. A time or
// count order keys on intKey alone, an Int64, and an order by a measure on
// number alone, a Float64. A property order keys on isText (a UInt8), number (0
// for text) and text (the value's first listKeyTextChars characters). The
// expressions an order doesn't key on are empty.
type listKeyExprs struct {
	has    string
	intKey string
	isText string
	number string
	text   string
}

// listKeyExprsFor returns the order's key expressions, or ErrInvalidListOrder
// for an order List cannot serve. A time keys on epoch milliseconds: an Int64
// binds exactly, while a time.Time bound to a ? placeholder is formatted to
// whole seconds and would seek from the start of the cursor's second. A person
// with no activity row reads the epoch for every time of an event (the LEFT
// JOIN's default for a missing row, which the coalesce repeats) and has no
// value there, while their counts read 0, a value. So does a person whose
// events are all of the other kind, in the last time of one kind.
func listKeyExprsFor(o ListOrder) (listKeyExprs, error) {
	if o.Sort != ListSortProperty && o.Property != (ListProperty{}) {
		return listKeyExprs{}, fmt.Errorf("%w: sort %q takes no property", ErrInvalidListOrder, o.Sort)
	}
	const (
		hasActivity = "coalesce(p.total_events, 0) > 0"
		lastSeen    = "coalesce(p.last_seen, toDateTime64(0, 3))"
		lastPassive = "coalesce(p.last_passive, toDateTime64(0, 3))"
	)
	switch o.Sort {
	case "", ListSortCreateTime:
		return listKeyExprs{intKey: "toUnixTimestamp64Milli(p.create_time)"}, nil
	case ListSortFirstSeen:
		return listKeyExprs{has: hasActivity, intKey: "toUnixTimestamp64Milli(coalesce(p.first_seen, toDateTime64(0, 3)))"}, nil
	case ListSortLastSeen:
		return lastTimeKeyExprs(lastSeen), nil
	case ListSortLastPassiveEvent:
		return lastTimeKeyExprs(lastPassive), nil
	case ListSortLastEvent:
		return listKeyExprs{has: hasActivity, intKey: "toUnixTimestamp64Milli(greatest(" + lastSeen + ", " + lastPassive + "))"}, nil
	case ListSortPageviews:
		return listKeyExprs{intKey: "toInt64(coalesce(p.pageviews, 0))"}, nil
	case ListSortTotalEvents:
		return listKeyExprs{intKey: "toInt64(coalesce(p.total_events, 0))"}, nil
	case ListSortSessions:
		return listKeyExprs{intKey: "toInt64(coalesce(p.sessions, 0))"}, nil
	case ListSortProperty:
		return propertyKeyExprs(o.Property)
	case ListSortEventCount:
		return listKeyExprs{intKey: "toInt64(ep.times)"}, nil
	case ListSortEventValue:
		return listKeyExprs{has: "isNotNull(ep.value)", number: "ifNull(ep.value, 0)"}, nil
	default:
		return listKeyExprs{}, fmt.Errorf("%w: unknown sort %q", ErrInvalidListOrder, o.Sort)
	}
}

// lastTimeKeyExprs keys on the last time of one kind of event, which is the epoch
// for a person who has none.
func lastTimeKeyExprs(at string) listKeyExprs {
	ms := "toUnixTimestamp64Milli(" + at + ")"
	return listKeyExprs{has: ms + " != 0", intKey: ms}
}

// propertyKeyExprs returns a property order's key expressions. The value reads
// as a number the way filters' numeric operators read it: a trait stored as a
// number or as numeric text, or an auto value that parses as one. Only a
// finite number keys as a number; anything else, nan and inf included, keys as
// text. An empty value is no value.
func propertyKeyExprs(p ListProperty) (listKeyExprs, error) {
	var text, raw string
	switch p.Source {
	case PropertySourceProfile:
		// The name is interpolated into the path, so it is checked first.
		if err := chq.ValidateProfilePropertyName(p.Name); err != nil {
			return listKeyExprs{}, fmt.Errorf("%w: %w", ErrInvalidListOrder, err)
		}
		text, raw = chq.ProfilePropertyExpr(p.Name), chq.ProfilePropertyNumericExpr(p.Name)
	case PropertySourceAuto:
		expr, err := AutoPropertySummaryExpr(p.Name)
		if err != nil {
			return listKeyExprs{}, fmt.Errorf("%w: %w", ErrInvalidListOrder, err)
		}
		text, raw = expr, "toFloat64OrNull("+expr+")"
	default:
		return listKeyExprs{}, fmt.Errorf("%w: unknown property source %q", ErrInvalidListOrder, p.Source)
	}
	finite := fmt.Sprintf("if(isFinite(%s), %s, NULL)", raw, raw)
	return listKeyExprs{
		has:    text + " != ''",
		isText: "isNull(" + finite + ")",
		number: "ifNull(" + finite + ", 0)",
		text:   fmt.Sprintf("substringUTF8(%s, 1, %d)", text, listKeyTextChars),
	}, nil
}

// columns returns the key columns in sort order, before the id. Text compares
// case-insensitively first, then exactly, so values that differ only in case
// still have one order.
func (e listKeyExprs) columns() []string {
	switch {
	case e.intKey != "":
		return []string{e.intKey}
	case e.text == "":
		return []string{e.number}
	default:
		return []string{e.isText, e.number, "lowerUTF8(" + e.text + ")", e.text}
	}
}

// bound returns the cursor's side of the seek tuple, in columns' order with
// the id last, and the values it binds. The cursor's text is lowered in SQL by
// the same function as its column, and its number is cast so it compares as a
// Float64 however it was formatted.
func (e listKeyExprs) bound(after ListKey) (string, []any) {
	switch {
	case e.intKey != "":
		return "(?, ?)", []any{after.Int, after.ID}
	case e.text == "":
		return "(toFloat64(?), ?)", []any{after.Number, after.ID}
	}
	var isText uint8
	if after.IsText {
		isText = 1
	}
	return "(?, toFloat64(?), lowerUTF8(?), ?, ?)", []any{isText, after.Number, after.Text, after.Text, after.ID}
}

// selects returns the key columns List selects after profileSelectColumns,
// in the order dests scans them.
func (e listKeyExprs) selects() []string {
	has := e.has
	if has == "" {
		has = "toUInt8(1)"
	}
	switch {
	case e.intKey != "":
		return []string{has + " AS list_key_has", e.intKey + " AS list_key_int"}
	case e.text == "":
		return []string{has + " AS list_key_has", e.number + " AS list_key_number"}
	}
	return []string{
		has + " AS list_key_has",
		e.isText + " AS list_key_is_text",
		e.number + " AS list_key_number",
		e.text + " AS list_key_text",
	}
}

// dests returns the scan destinations of selects' columns, in order. has and
// isText receive the UInt8 columns, which the caller reads into key's bools.
func (e listKeyExprs) dests(key *ListKey, has, isText *uint8) []any {
	switch {
	case e.intKey != "":
		return []any{has, &key.Int}
	case e.text == "":
		return []any{has, &key.Number}
	}
	return []any{has, isText, &key.Number, &key.Text}
}

// orderBy returns the ORDER BY: the people with a value first, then the key
// columns and the id in the order's direction. A constant has stays out of
// it, since ClickHouse reads a bare integer there as a column position.
func (e listKeyExprs) orderBy(asc bool) []string {
	dir := " DESC"
	if asc {
		dir = " ASC"
	}
	var out []string
	if e.has != "" {
		out = append(out, e.has+" DESC")
	}
	for _, c := range e.columns() {
		out = append(out, c+dir)
	}
	return append(out, "p.id"+dir)
}

// seek returns the condition for the rows after the key. One tuple compare
// can only mirror an ORDER BY whose columns all run one way, and the people
// with no value come last in both directions, so the seek splits on where
// the cursor's own row sits. Past a person with a value, the next rows are
// every person without one and those whose key and id are beyond the cursor.
// Past a person without, they are the people without a value whose id is.
func (e listKeyExprs) seek(asc bool, after ListKey) chq.Condition {
	op := " < "
	if asc {
		op = " > "
	}
	if e.has != "" && !after.HasValue {
		return chq.RawCond("("+e.has+" = 0 AND p.id"+op+"?)", after.ID)
	}
	bound, args := e.bound(after)
	cond := "(" + strings.Join(append(e.columns(), "p.id"), ", ") + ")" + op + bound
	if e.has == "" {
		return chq.RawCond(cond, args...)
	}
	return chq.RawCond("("+e.has+" = 0 OR "+cond+")", args...)
}
