// Package migrations holds the ClickHouse migrations written in Go. goose runs
// them in version order with the SQL migrations beside them, from a provider
// given Go: every runner of this directory passes it to goose.WithGoMigrations,
// and goose refuses a directory with a numbered .go file nobody passed.
//
// None is registered globally, with goose.AddMigration: the Postgres migrations
// run through goose's global API, which would run every globally registered Go
// migration among its own, and their version numbers overlap these.
package migrations

import "github.com/pressly/goose/v3"

// Go returns the Go migrations, new on each call, for goose.WithGoMigrations.
func Go() []*goose.Migration {
	return []*goose.Migration{
		goose.NewGoMigration(19,
			&goose.GoFunc{RunDB: upEventRollup30mBuild, Mode: goose.TransactionDisabled},
			&goose.GoFunc{RunDB: downEventRollup30mBuild, Mode: goose.TransactionDisabled}),
		goose.NewGoMigration(22,
			&goose.GoFunc{RunDB: upNumericRollup30mBuild, Mode: goose.TransactionDisabled},
			&goose.GoFunc{RunDB: downNumericRollup30mBuild, Mode: goose.TransactionDisabled}),
		goose.NewGoMigration(23,
			&goose.GoFunc{RunDB: upEventsMapBuckets, Mode: goose.TransactionDisabled},
			&goose.GoFunc{RunDB: downEventsMapBuckets, Mode: goose.TransactionDisabled}),
	}
}
