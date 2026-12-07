// Package readback reads what a replay wrote straight from the stores of the server under test,
// and holds it to what the SDK sent. It reads ClickHouse itself rather than the read API, so a
// value the read API reshapes on the way out still reads as it was stored.
package readback

import "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

// Stores is where the server under test keeps one project's events and profiles.
type Stores struct {
	CH        driver.Conn
	ProjectID string
}
