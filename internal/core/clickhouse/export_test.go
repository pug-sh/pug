package clickhouse

// Exported for this directory's external tests, which use the testcontainers
// harness and so cannot be in this package: internal/testutil imports it.
var (
	CopiedPropertyColumns  = copiedPropertyColumns
	MapPropertyExpr        = mapPropertyExpr
	MapPropertyNumericExpr = mapPropertyNumericExpr
	PropertyNumericExpr    = propertyNumericExpr
)
