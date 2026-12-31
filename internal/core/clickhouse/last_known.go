package clickhouse

import (
	"slices"
	"strconv"
	"strings"
)

// lastKnown is a group of events columns that together say one thing about a
// person. pug shows the group as the latest event that says any of it has it: an
// event from a server says nothing about a browser, and mustn't hide the one of
// the last visit. The whole group comes from that one event, so a city never
// stands beside another event's country.
type lastKnown struct {
	// state is the group's column in distinct_id_activity_states, which the
	// table's view fills as LastKnownStates has it.
	state string
	// columns are in the order of the tuple that state stores.
	columns []string
}

// Migration 022 holds a copy of both groups, and what it stored has their order.
// So a change here needs a migration of its own.
var (
	lastPlace  = lastKnown{"last_place_state", []string{"country", "region", "city"}}
	lastClient = lastKnown{"last_client_state", []string{"browser", "browser_version", "os", "os_version", "device"}}
)

// LastKnown is one column of a person's last known place or client.
type LastKnown struct {
	group  *lastKnown
	column string
}

// The columns of a person's last known place and client.
var (
	LastCountry        = LastKnown{&lastPlace, "country"}
	LastRegion         = LastKnown{&lastPlace, "region"}
	LastCity           = LastKnown{&lastPlace, "city"}
	LastBrowser        = LastKnown{&lastClient, "browser"}
	LastBrowserVersion = LastKnown{&lastClient, "browser_version"}
	LastOS             = LastKnown{&lastClient, "os"}
	LastOSVersion      = LastKnown{&lastClient, "os_version"}
	LastDevice         = LastKnown{&lastClient, "device"}
)

// FromEvents is the column's last known value among the events a query groups.
func (c LastKnown) FromEvents() string {
	return c.element("argMaxIf(" + c.group.tuple() + ", occur_time, " + c.group.said() + ")")
}

// FromStates is the column's last known value among the rows of
// distinct_id_activity_states, aliased alias, that a query groups.
func (c LastKnown) FromStates(alias string) string {
	return c.element("argMaxMerge(" + tablePrefix(alias) + c.group.state + ")")
}

func (c LastKnown) element(tuple string) string {
	return "tupleElement(" + tuple + ", " + strconv.Itoa(slices.Index(c.group.columns, c.column)+1) + ")"
}

// LastPlatform is the platform of the latest event that says anything about a
// client, so that it goes with LastBrowser and LastOS, and of the latest event at
// all when none does. It reads the events a query groups.
func LastPlatform() string {
	return "argMax(platform, (" + lastClient.said() + ", occur_time))"
}

// LastKnownStates are the two columns of distinct_id_activity_states that keep a
// person's last known place and client, as its view computes them from events.
func LastKnownStates() (names, exprs []string) {
	for _, g := range []lastKnown{lastPlace, lastClient} {
		names = append(names, g.state)
		exprs = append(exprs, "argMaxStateIf("+g.tuple()+", occur_time, "+g.said()+") AS "+g.state)
	}
	return names, exprs
}

// SaysPlaceOrClient holds for an event that says anything about either.
func SaysPlaceOrClient() string {
	return "(" + lastPlace.said() + " OR " + lastClient.said() + ")"
}

// tuple is the group's columns as one value. Some are LowCardinality in events,
// which toString turns into the String that the state stores.
func (g lastKnown) tuple() string {
	parts := make([]string, len(g.columns))
	for i, c := range g.columns {
		parts[i] = "toString(" + c + ")"
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// said holds for an event that says any of the group.
func (g lastKnown) said() string {
	parts := make([]string, len(g.columns))
	for i, c := range g.columns {
		parts[i] = c + " != ''"
	}
	return strings.Join(parts, " OR ")
}
