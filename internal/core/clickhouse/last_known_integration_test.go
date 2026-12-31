package clickhouse_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
)

// lastKnownColumns are the columns of a person's last known place and client, with
// the property that fills each, place first.
var lastKnownColumns = []struct {
	property string
	column   chq.LastKnown
}{
	{"$country", chq.LastCountry}, {"$region", chq.LastRegion}, {"$city", chq.LastCity},
	{"$browser", chq.LastBrowser}, {"$browserVersion", chq.LastBrowserVersion},
	{"$os", chq.LastOS}, {"$osVersion", chq.LastOSVersion}, {"$device", chq.LastDevice},
}

const placeColumns = 3 // of lastKnownColumns

// TestLastKnownAgreesWithTheEvents gives people random events, of which many say
// nothing about a place or a client and some say only part of one, and lets them
// arrive in any order. What the view of migration 022 keeps of each person, and
// what a query over the events finds, must both be what a walk over the same
// events in Go finds.
func TestLastKnownAgreesWithTheEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	const projectID, people, eventsEach = "proj-last-known", 60, 7
	base := time.Now().UTC().Truncate(time.Second).Add(-48 * time.Hour)
	r := rand.New(rand.NewPCG(20261231, 22))

	want := map[string][]string{}
	var events []testutil.Event
	for person := range people {
		distinctID := fmt.Sprintf("person-%02d", person)
		known := make([]string, len(lastKnownColumns)+1)
		var platform, clientPlatform string
		for i := range eventsEach { // from the oldest to the latest
			auto := map[string]string{"$platform": fmt.Sprintf("platform-%d", i)}
			place, client := r.IntN(3) == 0, r.IntN(3) == 0
			var saysPlace, saysClient bool
			for c, k := range lastKnownColumns {
				isPlace := c < placeColumns
				if says := isPlace && place || !isPlace && client; !says || r.IntN(3) == 0 {
					continue
				}
				auto[k.property] = fmt.Sprintf("%s-%d", k.property, i)
				saysPlace, saysClient = saysPlace || isPlace, saysClient || !isPlace
			}
			for c, k := range lastKnownColumns {
				if isPlace := c < placeColumns; isPlace && saysPlace || !isPlace && saysClient {
					known[c] = auto[k.property]
				}
			}
			platform = auto["$platform"]
			if saysClient {
				clientPlatform = platform
			}
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID, Kind: "page_view",
				SessionID: uuid.NewString(), Auto: auto, OccurTime: base.Add(time.Duration(i) * time.Hour),
			})
		}
		if known[len(lastKnownColumns)] = clientPlatform; clientPlatform == "" {
			known[len(lastKnownColumns)] = platform
		}
		want[distinctID] = known
	}
	r.Shuffle(len(events), func(i, j int) { events[i], events[j] = events[j], events[i] })
	for batch := range slices.Chunk(events, len(events)/6) {
		testutil.InsertEvents(ctx, t, ch.Conn, batch...)
	}

	fromStates, fromEvents := []string{"s.distinct_id"}, []string{"distinct_id"}
	for _, k := range lastKnownColumns {
		fromStates = append(fromStates, k.column.FromStates("s"))
		fromEvents = append(fromEvents, k.column.FromEvents())
	}
	read := func(q *chq.Query) map[string][]string {
		t.Helper()
		query, args, err := q.Build()
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		rows, err := ch.Conn.Query(ctx, query, args...)
		if err != nil {
			t.Fatalf("query: %v\n%s", err, query)
		}
		defer func() { _ = rows.Close() }()
		got := map[string][]string{}
		for rows.Next() {
			values := make([]string, len(rows.Columns()))
			dest := make([]any, len(values))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatalf("scan: %v", err)
			}
			got[values[0]] = values[1:]
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		return got
	}

	fromTheEvents := read(chq.NewQuery().Select(append(fromEvents, chq.LastPlatform())...).From("events").
		Where(chq.Eq("project_id", projectID)).GroupBy("distinct_id"))
	if diff := cmp.Diff(want, fromTheEvents); diff != "" {
		t.Errorf("from the events (-want +got):\n%s", diff)
	}
	for id := range want { // the states keep no platform
		want[id] = want[id][:len(lastKnownColumns)]
	}
	states := read(chq.NewQuery().Select(fromStates...).From("distinct_id_activity_states s").
		Where(chq.Eq("s.project_id", projectID)).GroupBy("s.distinct_id"))
	if diff := cmp.Diff(want, states); diff != "" {
		t.Errorf("from the states (-want +got):\n%s", diff)
	}
}
