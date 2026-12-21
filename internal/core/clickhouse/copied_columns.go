package clickhouse

import (
	"maps"
	"slices"
)

// copiedPropertyColumns maps an event property key to the events column that
// ClickHouse copies its value into on every insert, so a string read of the
// key (propertyExpr) skips the property maps. Each column is MATERIALIZED with
// exactly the map read of its key (mapPropertyExpr), so it holds the text that
// read gives, and parts written before the column existed compute it on read.
// Numeric operators read the map's typed slots instead (propertyNumericExpr).
// The key stays in its map too. The event explorer's filters go through
// PropertyCondition, so its string filters read the column, while the filter
// schema, property key discovery and the value typeahead read the map.
//
// These are not promoted columns (promotedAutoColumns): ingest splits those out
// of the map and names them in its INSERT, and ClickHouse refuses an INSERT
// that names a MATERIALIZED column.
//
// Migration 020 adds the columns, and TestCopiedPropertyColumnsMatchMigration020
// pins this table to it both ways. 020 is never edited once shipped, so a
// change to either key's map read takes a new migration that MODIFY COLUMNs
// its copy, and the pin moves to that migration.
var copiedPropertyColumns = map[string]string{
	// The screen_view field the SDKs send. A custom key spelled screen_name is a
	// different key and keeps reading custom_properties.
	"screenName":  "screen_name",
	"$appVersion": "app_version",
}

// EventColumns is the select list that keeps every events column a query can read: * and then
// the copied columns, sorted, which * leaves out because ClickHouse computes them on insert. A
// CTE that selects events for other queries to read selects these, or a read of a copied key
// through it fails.
func EventColumns() []string {
	return append([]string{"*"}, slices.Sorted(maps.Values(copiedPropertyColumns))...)
}
