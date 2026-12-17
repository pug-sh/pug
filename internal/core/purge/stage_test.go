package purge_test

import (
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/core/purge"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

// A table added by a migration and missing from the purge's list would keep a deleted project's
// rows forever.
func TestCheckCoversEveryProjectTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	svc := purge.NewService(pg.PgW, ch.Conn)

	state, err := svc.Check(t.Context(), purge.Filter{ProjectID: xid.New().String()})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	var got, copies []string
	for _, tb := range state {
		if tb.Copy {
			// No migration creates one.
			copies = append(copies, tb.Name)
			continue
		}
		got = append(got, tb.Name)
	}
	slices.Sort(got)
	if want := projectTables(t, ch); !slices.Equal(got, want) {
		t.Errorf("purge tables = %v, want every table with a project_id column: %v", got, want)
	}
	// A rebuild can swap a copy in for either rollup, which holds what it copied
	// from events.
	for _, r := range []*rollup30m.Rollup{rollup30m.Events, rollup30m.Numeric} {
		if !slices.Contains(copies, r.CopyTable()) {
			t.Errorf("purge doesn't wait on %s, the copy a rebuild of %s fills", r.CopyTable(), r.Table())
		}
	}
}

// A database that hasn't run the migration that creates a 30-minute rollup,
// or was rolled back past it, has neither its view nor its table. Check reads
// the missing rollup as empty, without reading it, as it does a missing copy,
// and one that appears while Check reads the tables as swapped, so the
// deletion waits for a pass that reads it.
func TestCheckReadsAMissingRollupAsEmpty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	svc := purge.NewService(pg.PgW, ch.Conn)
	doomed := purge.Filter{ProjectID: xid.New().String()}
	live := rollup30m.Numeric.Table()
	exec := func(query string) {
		t.Helper()
		if err := ch.Conn.Exec(t.Context(), query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec("DROP VIEW " + rollup30m.Numeric.View())
	exec("RENAME TABLE " + live + " TO numeric_rollup_away")
	rollup := func() purge.Table {
		t.Helper()
		state, err := svc.Check(t.Context(), doomed)
		if err != nil {
			t.Fatalf("Check with no %s: %v", live, err)
		}
		for _, tb := range state {
			if tb.Name == live {
				return tb
			}
		}
		t.Fatalf("Check doesn't report %s", live)
		return purge.Table{}
	}

	if r := rollup(); r.HasRows || r.Swapped {
		t.Errorf("the missing rollup = %+v, want it empty and not swapped", r)
	}
	if n := failedReads(t, ch, live); n != 0 {
		t.Errorf("Check read the missing rollup %d times, each an error in ClickHouse's log", n)
	}
	appeared := false
	purge.SetAfterRead(t, func(table string) {
		if table == "events" && !appeared {
			appeared = true
			exec("RENAME TABLE numeric_rollup_away TO " + live)
		}
	})
	if r := rollup(); !r.Swapped {
		t.Errorf("the rollup that appeared while Check read the tables = %+v, want it swapped", r)
	}
}

// A 30-minute rollup can go while Check reads the tables, as a rollback past
// the migration that created it drops it. Check reads one that went after it
// found which tables exist as empty and swapped, as it does a copy the rebuild
// dropped, so the deletion waits for a pass that reads it again. Every database
// has the other tables, so Check fails on one that is missing.
func TestCheckReadsARollupThatWentAsSwapped(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	svc := purge.NewService(pg.PgW, ch.Conn)
	doomed := purge.Filter{ProjectID: xid.New().String()}
	live := rollup30m.Numeric.Table()
	exec := func(query string) {
		t.Helper()
		if err := ch.Conn.Exec(t.Context(), query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	went := false
	purge.SetAfterRead(t, func(table string) {
		if table == rollup30m.Events.Table() && !went {
			went = true
			exec("DROP VIEW " + rollup30m.Numeric.View())
			exec("RENAME TABLE " + live + " TO numeric_rollup_away")
		}
	})
	state, err := svc.Check(t.Context(), doomed)
	if err != nil {
		t.Fatalf("Check with %s gone part way: %v", live, err)
	}
	i := slices.IndexFunc(state, func(tb purge.Table) bool { return tb.Name == live })
	if i < 0 {
		t.Fatalf("Check doesn't report %s", live)
	}
	if r := state[i]; r.HasRows || !r.Swapped {
		t.Errorf("the rollup that went while Check read the tables = %+v, want it empty and swapped", r)
	}

	exec("RENAME TABLE event_names TO event_names_away")
	if _, err := svc.Check(t.Context(), doomed); err == nil {
		t.Error("Check with no event_names succeeded, want an error")
	}
}

// A rebuild's copy of a rollup exists only while a rebuild runs, or after one
// was killed. Check reads a missing copy as empty, without reading it, which
// would fail and leave an error in ClickHouse's log on every pass, and one
// holding the project's rows as holding them. Start queues no delete on it: a
// running rebuild swaps it in, where the delete on the live table covers its
// rows.
func TestCheckWaitsOnARebuildsCopy(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	svc := purge.NewService(pg.PgW, ch.Conn)
	stopProfileKeys(t, ch)
	doomed := purge.Filter{ProjectID: xid.New().String()}
	copyTable := rollup30m.Numeric.CopyTable()
	copyState := func() purge.Table {
		t.Helper()
		state, err := svc.Check(t.Context(), doomed)
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		for _, tb := range state {
			if tb.Name == copyTable {
				return tb
			}
		}
		t.Fatalf("Check doesn't report %s", copyTable)
		return purge.Table{}
	}

	if c := copyState(); c.HasRows {
		t.Error("a missing copy reads as holding rows")
	}
	if n := failedReads(t, ch, copyTable); n != 0 {
		t.Errorf("Check read the missing copy %d times, each an error in ClickHouse's log", n)
	}
	strandCopy(t, ch, doomed.ProjectID, time.Now())
	if c := copyState(); !c.HasRows || !c.Copy {
		t.Errorf("the copy = %+v, want one holding the project's rows", c)
	}
	queued, err := svc.Start(t.Context(), doomed)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if slices.Contains(queued, copyTable) {
		t.Errorf("Start queued a delete on %s, a rebuild's copy", copyTable)
	}
	waitForDeletes(t, ch)
	if c := copyState(); !c.HasRows {
		t.Error("the copy lost the project's rows")
	}
}

func TestStartQueuesOneDeletePerTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	svc := purge.NewService(pg.PgW, ch.Conn)
	stopProfileKeys(t, ch)

	// No projects rows, so none of them is live.
	a := purge.Filter{ProjectID: xid.New().String()}
	b := purge.Filter{ProjectID: xid.New().String()}
	kept := xid.New().String()
	now := time.Now().UTC()
	for _, id := range []string{a.ProjectID, b.ProjectID, kept} {
		seedClickHouse(t, ch, id, now)
	}
	keptRows := chCounts(t, ch, kept)

	var deleted []string
	for _, table := range projectTables(t, ch) {
		if table != "property_keys_profile_current" {
			deleted = append(deleted, table)
		}
	}

	setMerges(t, ch, false)
	queued, err := svc.Start(ctx, a)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	slices.Sort(queued)
	if !slices.Equal(queued, deleted) {
		t.Fatalf("Start queued %v, want %v", queued, deleted)
	}
	again, err := svc.Start(ctx, a)
	if err != nil || len(again) != 0 {
		t.Errorf("second Start = %v, %v; want nothing while the first deletes run", again, err)
	}
	for _, table := range deleted {
		if n := queuedDeletes(t, ch, a.ProjectID)[table]; n != 1 {
			t.Errorf("%s has %d deletes for the project, want 1", table, n)
		}
	}
	state, err := svc.Check(ctx, a)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	for _, tb := range state {
		if tb.Copy {
			// No rebuild made one.
			if tb.HasRows || tb.Deleting {
				t.Errorf("while deleting: %+v, want a missing copy to read as empty", tb)
			}
			continue
		}
		if !tb.HasRows || tb.Deleting == tb.Rebuilt {
			t.Errorf("while deleting: %+v", tb)
		}
	}

	queuedB, err := svc.Start(ctx, b)
	if err != nil {
		t.Fatalf("Start(b): %v", err)
	}
	slices.Sort(queuedB)
	if !slices.Equal(queuedB, deleted) {
		t.Errorf("Start(b) queued %v behind a's deletes, want %v", queuedB, deleted)
	}

	setMerges(t, ch, true)
	waitForDeletes(t, ch)
	for _, f := range []purge.Filter{a, b} {
		state, err := svc.Check(ctx, f)
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		for _, tb := range state {
			if tb.Deleting || tb.HasRows != tb.Rebuilt {
				t.Errorf("after the deletes: %+v", tb)
			}
		}
	}
	if got := chCounts(t, ch, kept); !maps.Equal(got, keptRows) {
		t.Errorf("kept project's rows = %v, want %v", got, keptRows)
	}
}

func TestStartRefusesWithoutADeletedProject(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	svc := purge.NewService(pg.PgW, ch.Conn)

	if _, err := svc.Start(ctx, purge.Filter{}); !errors.Is(err, purge.ErrNoProject) {
		t.Errorf("Start with no project = %v, want ErrNoProject", err)
	}
	if _, err := svc.Check(ctx, purge.Filter{}); !errors.Is(err, purge.ErrNoProject) {
		t.Errorf("Check with no project = %v, want ErrNoProject", err)
	}

	w := dbwrite.New(pg.PgW)
	orgID := xid.New().String()
	if _, err := w.CreateOrg(ctx, dbwrite.CreateOrgParams{ID: orgID, DisplayName: "Org"}); err != nil {
		t.Fatalf("CreateOrg: %v", err)
	}
	project, err := projects.CreateProjectInTx(ctx, w, orgID, "Live", "")
	if err != nil {
		t.Fatalf("CreateProjectInTx: %v", err)
	}
	seedClickHouse(t, ch, project.ID, time.Now().UTC())
	live := purge.Filter{ProjectID: project.ID}

	if _, err := svc.Start(ctx, live); !errors.Is(err, purge.ErrLiveProject) {
		t.Errorf("Start on a live project = %v, want ErrLiveProject", err)
	}
	if queued := queuedDeletes(t, ch, project.ID); len(queued) != 0 {
		t.Errorf("deletes queued for a live project: %v", queued)
	}

	if err := w.HideProject(ctx, project.ID); err != nil {
		t.Fatalf("HideProject: %v", err)
	}
	if queued, err := svc.Start(ctx, live); err != nil || len(queued) == 0 {
		t.Errorf("Start on a hidden project = %v, %v; want its deletes queued", queued, err)
	}
}
