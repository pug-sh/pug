package clickhouse

// copiedPropertyColumns maps an event property key to the events column that
// ClickHouse copies its value into on every insert, so a string read of the
// key (propertyExpr) skips the property maps. Each column is MATERIALIZED with
// exactly the map read of its key (mapPropertyExpr), so it holds the text that
// read gives, and parts written before the column existed compute it on read.
// Numeric operators read the map's typed slots instead (propertyNumericExpr).
// The key stays in its map, where the explorer, the filter schema and property
// key discovery read it as before.
//
// These are not promoted columns (promotedAutoColumns): ingest splits those out
// of the map and names them in its INSERT, and ClickHouse refuses an INSERT
// that names a MATERIALIZED column.
//
// Keep in sync with
// schema/clickhouse/migrations/020_screen_name_app_version_columns.sql, which
// TestCopiedPropertyColumnsMatchMigration020 checks both ways.
var copiedPropertyColumns = map[string]string{
	// The screen_view field the SDKs send. A custom key spelled screen_name is a
	// different key and keeps reading custom_properties.
	"screenName":  "screen_name",
	"$appVersion": "app_version",
}
