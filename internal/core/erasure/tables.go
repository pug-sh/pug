// Package erasure runs data-subject erasure as a pass: it freezes what each request erases,
// queues the ClickHouse deletes of many requests together as a batch, and checks when each
// request's rows are gone.
// docs/architecture/erasure.md describes the design.
package erasure

// table is a ClickHouse table an erasure deletes from.
type table struct {
	name string
	key  string // the column that names the person a row is about
	// byProfile says key holds a profile id, which only a request with a profile has. On the
	// other tables, key holds each identifier the request froze.
	byProfile bool
	// insertTime says the rows carry insert_time, which ClickHouse fills when it writes them.
	insertTime bool
}

var (
	eventsTable  = table{name: "events", key: "distinct_id", insertTime: true}
	aliasesTable = table{name: "profile_aliases", key: "profile_id", byProfile: true, insertTime: true}
)

// tables are every table an erasure deletes from.
var tables = []table{
	eventsTable,
	{name: "distinct_id_activity_states", key: "distinct_id"},
	aliasesTable,
	{name: "profiles", key: "id", insertTime: true},
}

// doneNames are what a request is done on before it completes, as done_tables names them: each
// table, then its recordings.
func doneNames() []string {
	names := make([]string, 0, len(tables)+1)
	for _, t := range tables {
		names = append(names, t.name)
	}
	return append(names, recordingsDone)
}

// pair is a row's project and the value of its table's key.
type pair struct{ project, id string }
