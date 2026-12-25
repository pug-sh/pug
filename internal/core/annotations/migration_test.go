package annotations

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/testutil"
)

// 037 gives each note an emoji, a category and a link. Burst notes written before it get what the burst pass writes
// from then on.
func TestMigration037(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t)
	ctx := t.Context()
	migrations := testutil.PostgresMigrations(t, pg)
	if _, err := migrations.DownTo(ctx, 36); err != nil {
		t.Fatalf("migrate down to 036: %v", err)
	}

	org, project := xid.New().String(), xid.New().String()
	person, burst := xid.New().String(), xid.New().String()
	at := time.Date(2026, 3, 9, 14, 0, 0, 0, time.UTC)
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
		{`insert into annotations (id, project_id, start_time, text, origin)
			values ($1, $2, $3, 'Shipped 2.0', 'ORIGIN_PERSON')`, []any{person, project, at}},
		{`insert into annotations (id, project_id, start_time, end_time, text, origin, burst, setup_key, new_since_time)
			values ($1, $2, $3, $4, 'New visitors', 'ORIGIN_BURST', '{}', 'setup', $3)`,
			[]any{burst, project, at, at.Add(time.Hour)}},
	} {
		if _, err := pg.PgW.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}

	if _, err := migrations.UpTo(ctx, 37); err != nil {
		t.Fatalf("migrate up to 037: %v", err)
	}
	for _, want := range []struct{ id, category, emoji string }{
		{burst, "CATEGORY_TRAFFIC", string(rune(0x1F916))},
		{person, "CATEGORY_UNSPECIFIED", ""},
	} {
		var category, emoji, uri string
		if err := pg.PgW.QueryRow(ctx, "select category, emoji, uri from annotations where id = $1", want.id).
			Scan(&category, &emoji, &uri); err != nil {
			t.Fatalf("read note %s: %v", want.id, err)
		}
		if category != want.category || emoji != want.emoji || uri != "" {
			t.Errorf("note %s: category %q, emoji %q, uri %q; want %q, %q and no uri",
				want.id, category, emoji, uri, want.category, want.emoji)
		}
	}

	for _, c := range []struct {
		name, emoji, category, uri string
		constraint                 string // empty when the row is stored
	}{
		{"an emoji of 64 bytes", strings.Repeat("x", 64), "CATEGORY_RELEASE", "", ""},
		{"an emoji of 65 bytes", strings.Repeat("x", 65), "CATEGORY_RELEASE", "", "annotations_emoji_check"},
		{"a category the list lacks", "", "CATEGORY_NEWS", "", "annotations_category_check"},
		{"an https link", "", "CATEGORY_RELEASE", "https://example.com/releases/2.0", ""},
		{"an http link", "", "CATEGORY_RELEASE", "http://example.com", "annotations_uri_check"},
	} {
		_, err := pg.PgW.Exec(ctx, `insert into annotations (id, project_id, start_time, text, origin, emoji, category, uri)
			values ($1, $2, $3, 'note', 'ORIGIN_PERSON', $4, $5, $6)`,
			xid.New().String(), project, at, c.emoji, c.category, c.uri)
		var pgErr *pgconn.PgError
		switch {
		case c.constraint == "" && err != nil:
			t.Errorf("%s: %v; want it stored", c.name, err)
		case c.constraint != "" && (!errors.As(err, &pgErr) || pgErr.ConstraintName != c.constraint):
			t.Errorf("%s: %v; want %s to refuse it", c.name, err, c.constraint)
		}
	}

	if _, err := migrations.DownTo(ctx, 36); err != nil {
		t.Fatalf("migrate down to 036 again: %v", err)
	}
	var left int
	if err := pg.PgW.QueryRow(ctx, `select count(*) from information_schema.columns
		where table_schema = current_schema() and table_name = 'annotations'
		  and column_name in ('emoji', 'category', 'uri')`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("columns left after 037's down = %d, %v; want none", left, err)
	}
	if _, err := migrations.UpTo(ctx, 37); err != nil {
		t.Fatalf("migrate up to 037 again: %v", err)
	}
}

// 038 lets a person's note span 1 minute to 400 days, or stay open as ongoing, keeps a burst note's 24-hour cap,
// and finds notes through a GiST index on their span. Its down turns people's ranges back into points.
func TestMigration038(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t)
	ctx := t.Context()
	migrations := testutil.PostgresMigrations(t, pg)
	if _, err := migrations.DownTo(ctx, 37); err != nil {
		t.Fatalf("migrate down to 037: %v", err)
	}
	constraint := func(name string) (def string, ok bool) {
		t.Helper()
		err := pg.PgW.QueryRow(ctx, `select pg_get_constraintdef(oid) from pg_constraint
			where conrelid = 'annotations'::regclass and conname = $1`, name).Scan(&def)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false
		}
		if err != nil {
			t.Fatalf("read constraint %s: %v", name, err)
		}
		return def, true
	}
	// #290 left its 24-hour cap unnamed, and 038 drops it by the name Postgres gave it.
	if def, _ := constraint("annotations_check"); !strings.Contains(def, "24:00:00") {
		t.Fatalf("annotations_check at 037 = %q; want the 24-hour cap", def)
	}

	org, project := xid.New().String(), xid.New().String()
	point, burst := xid.New().String(), xid.New().String()
	at := time.Date(2026, 3, 9, 14, 0, 0, 0, time.UTC)
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
		{`insert into annotations (id, project_id, start_time, text, origin)
			values ($1, $2, $3, 'Shipped 2.0', 'ORIGIN_PERSON')`, []any{point, project, at}},
		{`insert into annotations (id, project_id, start_time, end_time, text, origin, burst, setup_key, new_since_time)
			values ($1, $2, $3, $4, 'New visitors', 'ORIGIN_BURST', '{}', 'setup', $3)`,
			[]any{burst, project, at, at.Add(time.Hour)}},
	} {
		if _, err := pg.PgW.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}

	if _, err := migrations.UpTo(ctx, 38); err != nil {
		t.Fatalf("migrate up to 038: %v", err)
	}
	var indexDef string
	if err := pg.PgW.QueryRow(ctx, "select indexdef from pg_indexes where indexname = 'annotations_project_span_idx'").
		Scan(&indexDef); err != nil || !strings.Contains(indexDef, "USING gist (project_id, span)") {
		t.Errorf("annotations_project_span_idx = %q, %v; want a GiST index on (project_id, span)", indexDef, err)
	}
	// A point's span is [start, start], never the empty [start, start), which would overlap nothing.
	var found int
	if err := pg.PgW.QueryRow(ctx, `select count(*) from annotations
		where project_id = $1 and span && tstzrange($2, $3, '[)')`, project, at, at.Add(time.Minute)).
		Scan(&found); err != nil || found != 2 {
		t.Errorf("notes from before 038 in a window from their start = %d, %v; want the point and the burst", found, err)
	}

	// insert writes a note starting at at, with an end length after it, or none for a length of 0.
	insert := func(origin string, length time.Duration, ongoing bool) (string, error) {
		id := xid.New().String()
		var end *time.Time
		if length != 0 {
			e := at.Add(length)
			end = &e
		}
		if origin == "ORIGIN_BURST" {
			_, err := pg.PgW.Exec(ctx, `insert into annotations
				(id, project_id, start_time, end_time, text, origin, burst, setup_key, new_since_time)
				values ($1, $2, $3, $4, 'New visitors', 'ORIGIN_BURST', '{}', 'setup', $3)`, id, project, at, end)
			return id, err
		}
		_, err := pg.PgW.Exec(ctx, `insert into annotations (id, project_id, start_time, end_time, ongoing, text, origin)
			values ($1, $2, $3, $4, $5, 'Campaign week', 'ORIGIN_PERSON')`, id, project, at, end, ongoing)
		return id, err
	}
	day := 24 * time.Hour
	twoDays, err := insert("ORIGIN_PERSON", 2*day, false)
	if err != nil {
		t.Fatalf("a person's range of 2 days: %v; want it stored", err)
	}
	for _, c := range []struct {
		name       string
		origin     string
		length     time.Duration
		ongoing    bool
		constraint string // empty when the row is stored
	}{
		{"a person's range of 60 s", "ORIGIN_PERSON", time.Minute, false, ""},
		{"a person's range of 59 s", "ORIGIN_PERSON", 59 * time.Second, false, "annotations_span_length"},
		{"a person's range of 400 days", "ORIGIN_PERSON", 400 * day, false, ""},
		{"a person's range of 400 days and 1 s", "ORIGIN_PERSON", 400*day + time.Second, false, "annotations_span_length"},
		{"a burst of 24 hours", "ORIGIN_BURST", day, false, ""},
		{"a burst of 25 hours", "ORIGIN_BURST", 25 * time.Hour, false, "annotations_span_length"},
		{"an ongoing note", "ORIGIN_PERSON", 0, true, ""},
		{"an ongoing note with an end", "ORIGIN_PERSON", 2 * day, true, "annotations_ongoing_has_no_end"},
	} {
		_, err := insert(c.origin, c.length, c.ongoing)
		var pgErr *pgconn.PgError
		switch {
		case c.constraint == "" && err != nil:
			t.Errorf("%s: %v; want it stored", c.name, err)
		case c.constraint != "" && (!errors.As(err, &pgErr) || pgErr.ConstraintName != c.constraint):
			t.Errorf("%s: %v; want %s to refuse it", c.name, err, c.constraint)
		}
	}
	if def, ok := constraint("annotations_check"); ok {
		t.Errorf("annotations_check at 038 = %q; want it dropped", def)
	}

	if _, err := migrations.DownTo(ctx, 37); err != nil {
		t.Fatalf("migrate down to 037 again: %v", err)
	}
	var end *time.Time
	if err := pg.PgW.QueryRow(ctx, "select end_time from annotations where id = $1", twoDays).Scan(&end); err != nil || end != nil {
		t.Errorf("the 2-day range after 038's down ends at %v, %v; want a point", end, err)
	}
	if def, _ := constraint("annotations_check"); !strings.Contains(def, "24:00:00") {
		t.Errorf("annotations_check after 038's down = %q; want the 24-hour cap back", def)
	}
	var left int
	if err := pg.PgW.QueryRow(ctx, `select count(*) from information_schema.columns
		where table_schema = current_schema() and table_name = 'annotations'
		  and column_name in ('span', 'ongoing')`).Scan(&left); err != nil || left != 0 {
		t.Errorf("columns left after 038's down = %d, %v; want none", left, err)
	}
	if _, err := migrations.UpTo(ctx, 38); err != nil {
		t.Fatalf("migrate up to 038 again: %v", err)
	}
}

// 039 keeps the query of the chart a note was written on, and counts the writes to each note for its etag.
func TestMigration039(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t)
	ctx := t.Context()
	migrations := testutil.PostgresMigrations(t, pg)
	// columns maps 039's columns that the table has to their types.
	columns := func() map[string]string {
		t.Helper()
		rows, err := pg.PgW.Query(ctx, `select column_name, data_type from information_schema.columns
			where table_schema = current_schema() and table_name = 'annotations' and column_name in ('chart_query', 'version')`)
		if err != nil {
			t.Fatalf("read 039's columns: %v", err)
		}
		found := map[string]string{}
		for rows.Next() {
			var name, typ string
			if err := rows.Scan(&name, &typ); err != nil {
				t.Fatalf("read 039's columns: %v", err)
			}
			found[name] = typ
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read 039's columns: %v", err)
		}
		return found
	}
	want := map[string]string{"chart_query": "jsonb", "version": "bigint"}
	if got := columns(); !maps.Equal(got, want) {
		t.Fatalf("039's columns = %v, want %v", got, want)
	}
	if _, err := migrations.DownTo(ctx, 38); err != nil {
		t.Fatalf("migrate down to 038: %v", err)
	}
	if got := columns(); len(got) != 0 {
		t.Errorf("columns after 039's down = %v; want none", got)
	}

	org, project, id := xid.New().String(), xid.New().String(), xid.New().String()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
		{`insert into annotations (id, project_id, start_time, text, origin)
			values ($1, $2, $3, 'Shipped 2.0', 'ORIGIN_PERSON')`, []any{id, project, time.Date(2026, 3, 9, 14, 0, 0, 0, time.UTC)}},
	} {
		if _, err := pg.PgW.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}
	if _, err := migrations.UpTo(ctx, 39); err != nil {
		t.Fatalf("migrate up to 039 again: %v", err)
	}
	if got := columns(); !maps.Equal(got, want) {
		t.Errorf("039's columns after 039 again = %v, want %v", got, want)
	}
	var version int64
	var query []byte
	if err := pg.PgW.QueryRow(ctx, "select version, chart_query from annotations where id = $1", id).Scan(&version, &query); err != nil ||
		version != 0 || query != nil {
		t.Errorf("a note written before 039 has version %d and chart query %q, %v; want 0 and none", version, query, err)
	}
}

// 041 lets pug write notes of two more origins, each with details and a grouping key, and soft-deletes every note
// pug writes. Its down deletes those notes and restores 036's checks.
func TestMigration041(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t)
	ctx := t.Context()
	migrations := testutil.PostgresMigrations(t, pg)
	if _, err := migrations.DownTo(ctx, 40); err != nil {
		t.Fatalf("migrate down to 040: %v", err)
	}
	before := constraints(t, pg.PgW)
	// 036 left its delete_time check unnamed, and 041 drops it by the name Postgres gave it.
	if def := before["annotations_check6"]; def != "CHECK ((((origin)::text = 'ORIGIN_BURST'::text) OR (delete_time IS NULL)))" {
		t.Fatalf("annotations_check6 at 040 = %q; want 036's delete_time check", def)
	}

	org, project := xid.New().String(), xid.New().String()
	person, burst := xid.New().String(), xid.New().String()
	at := time.Date(2026, 3, 9, 14, 0, 0, 0, time.UTC)
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
		{`insert into annotations (id, project_id, start_time, text, origin)
			values ($1, $2, $3, 'Shipped 2.0', 'ORIGIN_PERSON')`, []any{person, project, at}},
		{`insert into annotations (id, project_id, start_time, end_time, text, origin, burst, setup_key, new_since_time)
			values ($1, $2, $3, $4, 'New visitors', 'ORIGIN_BURST', '{}', 'setup', $3)`,
			[]any{burst, project, at, at.Add(time.Hour)}},
	} {
		if _, err := pg.PgW.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}

	if _, err := migrations.UpTo(ctx, 41); err != nil {
		t.Fatalf("migrate up to 041: %v", err)
	}
	// insert writes a note from at, with an end length after it, or none for a length of 0.
	insert := func(origin string, details, groupKey *string, length time.Duration, deleted, withBurst bool) (string, error) {
		id := xid.New().String()
		var end *time.Time
		if length != 0 {
			e := at.Add(length)
			end = &e
		}
		_, err := pg.PgW.Exec(ctx, `insert into annotations
			(id, project_id, start_time, end_time, text, origin, details, group_key, delete_time, burst)
			values ($1, $2, $3, $4, 'note', $5, $6::text::jsonb, $7, case when $8::boolean then now() end,
				case when $9::boolean then '{}'::jsonb end)`,
			id, project, at, end, origin, details, groupKey, deleted, withBurst)
		return id, err
	}
	empty, referrer, whole := "{}", "referrer:news.example.com", "project"
	source, err := insert("ORIGIN_TRAFFIC_SOURCE", &empty, &referrer, time.Hour, false, false)
	if err != nil {
		t.Fatalf("a traffic source note: %v; want it stored", err)
	}
	gap, err := insert("ORIGIN_TRAFFIC_GAP", &empty, &whole, 48*time.Hour, true, false)
	if err != nil {
		t.Fatalf("a dismissed gap note: %v; want it stored", err)
	}
	// Postgres applies a table's checks in the order of their names, so each case names the first that refuses it.
	for _, c := range []struct {
		name              string
		origin            string
		details, groupKey *string
		length            time.Duration
		deleted, burst    bool
		constraint        string
	}{
		{"no details", "ORIGIN_TRAFFIC_SOURCE", nil, &referrer, time.Hour, false, false, "annotations_details_kind"},
		{"no group key", "ORIGIN_TRAFFIC_GAP", &empty, nil, time.Hour, false, false, "annotations_group_key_kind"},
		{"a person's with details", "ORIGIN_PERSON", &empty, nil, 0, false, false, "annotations_details_kind"},
		{"a person's with a group key", "ORIGIN_PERSON", nil, &whole, 0, false, false, "annotations_group_key_kind"},
		{"a person's dismissed", "ORIGIN_PERSON", nil, nil, 0, true, false, "annotations_delete_time_kind"},
		// 036's "origin = 'ORIGIN_PERSON' or end_time is not null".
		{"a pug note with no end", "ORIGIN_TRAFFIC_GAP", &empty, &whole, 0, false, false, "annotations_check5"},
		// 036's "(origin = 'ORIGIN_BURST') = (burst is not null)".
		{"a pug note with burst details", "ORIGIN_TRAFFIC_SOURCE", &empty, &referrer, time.Hour, false, true, "annotations_check1"},
		{"an origin the list lacks", "ORIGIN_FUTURE", nil, nil, time.Hour, false, false, "annotations_origin_check"},
		// 038's trigger refuses it in annotations_span_length's name.
		{"a pug note of 401 days", "ORIGIN_TRAFFIC_GAP", &empty, &whole, 9601 * time.Hour, false, false, "annotations_span_length"},
	} {
		_, err := insert(c.origin, c.details, c.groupKey, c.length, c.deleted, c.burst)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != c.constraint {
			t.Errorf("%s: %v; want %s to refuse it", c.name, err, c.constraint)
		}
	}
	// A pug note's span ends exclusive, as a person's range does.
	for _, w := range []struct {
		from, to time.Time
		want     int
	}{
		{at.Add(time.Hour), at.Add(2 * time.Hour), 0},
		{at.Add(59 * time.Minute), at.Add(2 * time.Hour), 1},
	} {
		var found int
		if err := pg.PgW.QueryRow(ctx, `select count(*) from annotations
			where id = $1 and span && tstzrange($2, $3, '[)')`, source, w.from, w.to).Scan(&found); err != nil || found != w.want {
			t.Errorf("the traffic source note in [%s, %s) = %d, %v; want %d", w.from, w.to, found, err, w.want)
		}
	}
	var indexDef string
	if err := pg.PgW.QueryRow(ctx, "select indexdef from pg_indexes where indexname = 'annotations_group_idx'").
		Scan(&indexDef); err != nil || !strings.Contains(indexDef, "(project_id, origin, group_key, end_time)") ||
		!strings.Contains(indexDef, "WHERE (group_key IS NOT NULL)") {
		t.Errorf("annotations_group_idx = %q, %v; want a partial index on (project_id, origin, group_key, end_time)", indexDef, err)
	}

	if _, err := migrations.DownTo(ctx, 40); err != nil {
		t.Fatalf("migrate down to 040 again: %v", err)
	}
	var kept, gone int
	if err := pg.PgW.QueryRow(ctx, `select count(*) filter (where id in ($1, $2)), count(*) filter (where id in ($3, $4))
		from annotations`, person, burst, source, gap).Scan(&kept, &gone); err != nil || kept != 2 || gone != 0 {
		t.Errorf("after 041's down, notes from before it = %d and pug's new notes = %d, %v; want 2 and 0", kept, gone, err)
	}
	var left int
	if err := pg.PgW.QueryRow(ctx, `select count(*) from information_schema.columns
		where table_schema = current_schema() and table_name = 'annotations'
		  and column_name in ('details', 'group_key')`).Scan(&left); err != nil || left != 0 {
		t.Errorf("columns left after 041's down = %d, %v; want none", left, err)
	}
	if after := constraints(t, pg.PgW); !maps.Equal(after, before) {
		t.Errorf("constraints after 041's down = %v, want 040's %v", after, before)
	}
	if _, err := migrations.UpTo(ctx, 41); err != nil {
		t.Fatalf("migrate up to 041 again: %v", err)
	}
}

// 042 lets pug write milestone and page launch notes, each with details and a grouping key as 041's origins have. Its
// down deletes those notes and restores 041's checks.
func TestMigration042(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t)
	ctx := t.Context()
	migrations := testutil.PostgresMigrations(t, pg)
	if _, err := migrations.DownTo(ctx, 41); err != nil {
		t.Fatalf("migrate down to 041: %v", err)
	}
	before := constraints(t, pg.PgW)

	org, project := xid.New().String(), xid.New().String()
	at := time.Date(2026, 3, 9, 14, 0, 0, 0, time.UTC)
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
	} {
		if _, err := pg.PgW.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}
	// insert writes an hour-long note of origin.
	insert := func(origin string, details, groupKey *string) (string, error) {
		id := xid.New().String()
		_, err := pg.PgW.Exec(ctx, `insert into annotations
			(id, project_id, start_time, end_time, text, origin, details, group_key)
			values ($1, $2, $3, $4, 'note', $5, $6::text::jsonb, $7)`,
			id, project, at, at.Add(time.Hour), origin, details, groupKey)
		return id, err
	}
	empty, referrer, bestDay, page := "{}", "referrer:news.example.com", "best-day", "page:/blog/launch"
	source, err := insert("ORIGIN_TRAFFIC_SOURCE", &empty, &referrer)
	if err != nil {
		t.Fatalf("a traffic source note at 041: %v; want it stored", err)
	}
	// Postgres applies a table's checks in the order of their names, so 041's details check refuses it first.
	var pgErr *pgconn.PgError
	if _, err := insert("ORIGIN_MILESTONE", &empty, &bestDay); !errors.As(err, &pgErr) || pgErr.ConstraintName != "annotations_details_kind" {
		t.Fatalf("a milestone note at 041: %v; want annotations_details_kind to refuse it", err)
	}

	if _, err := migrations.UpTo(ctx, 42); err != nil {
		t.Fatalf("migrate up to 042: %v", err)
	}
	milestone, err := insert("ORIGIN_MILESTONE", &empty, &bestDay)
	if err != nil {
		t.Fatalf("a milestone note: %v; want it stored", err)
	}
	launch, err := insert("ORIGIN_PAGE_LAUNCH", &empty, &page)
	if err != nil {
		t.Fatalf("a page launch note: %v; want it stored", err)
	}
	for _, c := range []struct {
		name, origin      string
		details, groupKey *string
		constraint        string
	}{
		{"a milestone with no details", "ORIGIN_MILESTONE", nil, &bestDay, "annotations_details_kind"},
		{"a page launch with no group key", "ORIGIN_PAGE_LAUNCH", &empty, nil, "annotations_group_key_kind"},
		{"a traffic gap with no details", "ORIGIN_TRAFFIC_GAP", nil, &bestDay, "annotations_details_kind"},
		{"an origin the list lacks", "ORIGIN_FUTURE", nil, nil, "annotations_origin_check"},
	} {
		_, err := insert(c.origin, c.details, c.groupKey)
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != c.constraint {
			t.Errorf("%s: %v; want %s to refuse it", c.name, err, c.constraint)
		}
	}

	if _, err := migrations.DownTo(ctx, 41); err != nil {
		t.Fatalf("migrate down to 041 again: %v", err)
	}
	var kept, gone int
	if err := pg.PgW.QueryRow(ctx, `select count(*) filter (where id = $1), count(*) filter (where id in ($2, $3))
		from annotations`, source, milestone, launch).Scan(&kept, &gone); err != nil || kept != 1 || gone != 0 {
		t.Errorf("after 042's down, the traffic source note = %d and the new origins' notes = %d, %v; want 1 and 0", kept, gone, err)
	}
	if after := constraints(t, pg.PgW); !maps.Equal(after, before) {
		t.Errorf("constraints after 042's down = %v, want 041's %v", after, before)
	}
	if _, err := migrations.UpTo(ctx, 42); err != nil {
		t.Fatalf("migrate up to 042 again: %v", err)
	}
}

// 043 lets pug write notes of a cookieless shift, each with details and a grouping key as 041's origins have. Its down
// deletes those notes and restores 042's checks.
func TestMigration043(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t)
	ctx := t.Context()
	migrations := testutil.PostgresMigrations(t, pg)
	if _, err := migrations.DownTo(ctx, 42); err != nil {
		t.Fatalf("migrate down to 042: %v", err)
	}
	before := constraints(t, pg.PgW)

	org, project := xid.New().String(), xid.New().String()
	at := time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC)
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
	} {
		if _, err := pg.PgW.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}
	// insert writes a day-long note of origin.
	insert := func(origin string, details, groupKey *string) (string, error) {
		id := xid.New().String()
		_, err := pg.PgW.Exec(ctx, `insert into annotations
			(id, project_id, start_time, end_time, text, origin, details, group_key)
			values ($1, $2, $3, $4, 'note', $5, $6::text::jsonb, $7)`,
			id, project, at, at.Add(24*time.Hour), origin, details, groupKey)
		return id, err
	}
	empty, page, whole := "{}", "page:/blog/launch", "project"
	launch, err := insert("ORIGIN_PAGE_LAUNCH", &empty, &page)
	if err != nil {
		t.Fatalf("a page launch note at 042: %v; want it stored", err)
	}
	// Postgres applies a table's checks in the order of their names, so 042's details check refuses it first.
	var pgErr *pgconn.PgError
	if _, err := insert("ORIGIN_COOKIELESS_SHIFT", &empty, &whole); !errors.As(err, &pgErr) || pgErr.ConstraintName != "annotations_details_kind" {
		t.Fatalf("a cookieless shift note at 042: %v; want annotations_details_kind to refuse it", err)
	}

	if _, err := migrations.UpTo(ctx, 43); err != nil {
		t.Fatalf("migrate up to 043: %v", err)
	}
	shift, err := insert("ORIGIN_COOKIELESS_SHIFT", &empty, &whole)
	if err != nil {
		t.Fatalf("a cookieless shift note: %v; want it stored", err)
	}
	for _, c := range []struct {
		name, origin      string
		details, groupKey *string
		constraint        string
	}{
		{"a cookieless shift with no details", "ORIGIN_COOKIELESS_SHIFT", nil, &whole, "annotations_details_kind"},
		{"a cookieless shift with no group key", "ORIGIN_COOKIELESS_SHIFT", &empty, nil, "annotations_group_key_kind"},
		{"a page launch with no details", "ORIGIN_PAGE_LAUNCH", nil, &page, "annotations_details_kind"},
		{"an origin the list lacks", "ORIGIN_FUTURE", nil, nil, "annotations_origin_check"},
	} {
		_, err := insert(c.origin, c.details, c.groupKey)
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != c.constraint {
			t.Errorf("%s: %v; want %s to refuse it", c.name, err, c.constraint)
		}
	}

	if _, err := migrations.DownTo(ctx, 42); err != nil {
		t.Fatalf("migrate down to 042 again: %v", err)
	}
	var kept, gone int
	if err := pg.PgW.QueryRow(ctx, "select count(*) filter (where id = $1), count(*) filter (where id = $2) from annotations",
		launch, shift).Scan(&kept, &gone); err != nil || kept != 1 || gone != 0 {
		t.Errorf("after 043's down, the page launch note = %d and the shift's note = %d, %v; want 1 and 0", kept, gone, err)
	}
	if after := constraints(t, pg.PgW); !maps.Equal(after, before) {
		t.Errorf("constraints after 043's down = %v, want 042's %v", after, before)
	}
	if _, err := migrations.UpTo(ctx, 43); err != nil {
		t.Fatalf("migrate up to 043 again: %v", err)
	}
}

// 045 keeps the app that added a person's note, and whether an app chose its link. No app is behind a note written
// before it, and none can be behind one pug wrote.
func TestMigration045(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t)
	ctx := t.Context()
	migrations := testutil.PostgresMigrations(t, pg)
	if _, err := migrations.DownTo(ctx, 44); err != nil {
		t.Fatalf("migrate down to 044: %v", err)
	}
	before := constraints(t, pg.PgW)

	org, project := xid.New().String(), xid.New().String()
	person, burst := xid.New().String(), xid.New().String()
	customer, grant := xid.New().String(), xid.New().String()
	at := time.Date(2026, 3, 9, 14, 0, 0, 0, time.UTC)
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
		{"insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Ada', 'ada@example.com', '', '')", []any{customer}},
		{`insert into mcp_grants (id, customer_id, client_id, client_name, code_challenge, code_expires_at, code_hash, redirect_uri)
			values ($1, $2, 'https://assistant.example.com/client.json', 'Assistant', 'challenge', $3, 'hash', 'https://assistant.example.com/callback')`,
			[]any{grant, customer, at}},
		{`insert into annotations (id, project_id, start_time, text, origin, uri)
			values ($1, $2, $3, 'Shipped 2.0', 'ORIGIN_PERSON', 'https://example.com/releases/2.0')`, []any{person, project, at}},
		{`insert into annotations (id, project_id, start_time, end_time, text, origin, burst, setup_key, new_since_time)
			values ($1, $2, $3, $4, 'New visitors', 'ORIGIN_BURST', '{}', 'setup', $3)`,
			[]any{burst, project, at, at.Add(time.Hour)}},
	} {
		if _, err := pg.PgW.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}

	if _, err := migrations.UpTo(ctx, 45); err != nil {
		t.Fatalf("migrate up to 045: %v", err)
	}
	for name, id := range map[string]string{"the person's note": person, "the burst note": burst} {
		var host string
		var byClient bool
		if err := pg.PgW.QueryRow(ctx, "select client_host, uri_set_by_client from annotations where id = $1", id).
			Scan(&host, &byClient); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if host != "" || byClient {
			t.Errorf("%s: client_host = %q, uri_set_by_client = %t; want none and false", name, host, byClient)
		}
	}
	fullAccess := true
	if err := pg.PgW.QueryRow(ctx, "select full_access from mcp_grants where id = $1", grant).Scan(&fullAccess); err != nil || fullAccess {
		t.Errorf("a connection approved before 045: full_access = %t, %v; want false, since its page didn't ask", fullAccess, err)
	}
	setHost := "update annotations set client_host = 'assistant.example.com' where id = $1"
	if _, err := pg.PgW.Exec(ctx, setHost, person); err != nil {
		t.Errorf("an app behind the person's note: %v; want it stored", err)
	}
	var pgErr *pgconn.PgError
	if _, err := pg.PgW.Exec(ctx, setHost, burst); !errors.As(err, &pgErr) || pgErr.ConstraintName != "annotations_client_host_person" {
		t.Errorf("an app behind the burst note: %v; want annotations_client_host_person to refuse it", err)
	}
	byApp := xid.New().String()
	if _, err := pg.PgW.Exec(ctx, `insert into annotations (id, project_id, start_time, text, origin, uri, client_host, uri_set_by_client)
		values ($1, $2, $3, 'Shipped 2.1', 'ORIGIN_PERSON', 'https://chosen.example.com/2.1', 'assistant.example.com', true)`,
		byApp, project, at); err != nil {
		t.Fatalf("add a note with a link an app chose: %v", err)
	}

	if _, err := migrations.DownTo(ctx, 44); err != nil {
		t.Fatalf("migrate down to 044 again: %v", err)
	}
	var kept int
	if err := pg.PgW.QueryRow(ctx, "select count(*) from annotations").Scan(&kept); err != nil || kept != 3 {
		t.Errorf("notes after 045's down = %d, %v; want all 3", kept, err)
	}
	// Without its mark, the dashboard would ask for the icon of the site an app chose.
	for id, want := range map[string]string{person: "https://example.com/releases/2.0", byApp: ""} {
		var uri string
		if err := pg.PgW.QueryRow(ctx, "select uri from annotations where id = $1", id).Scan(&uri); err != nil || uri != want {
			t.Errorf("a note's link after 045's down = %q, %v; want %q", uri, err, want)
		}
	}
	if after := constraints(t, pg.PgW); !maps.Equal(after, before) {
		t.Errorf("constraints after 045's down = %v, want 044's %v", after, before)
	}
	var left int
	if err := pg.PgW.QueryRow(ctx, `select count(*) from information_schema.columns
		where table_schema = current_schema() and column_name in ('client_host', 'uri_set_by_client', 'full_access')`).
		Scan(&left); err != nil || left != 0 {
		t.Errorf("columns left after 045's down = %d, %v; want none", left, err)
	}
	if _, err := migrations.UpTo(ctx, 45); err != nil {
		t.Fatalf("migrate up to 045 again: %v", err)
	}
}

// 050 lets pug write notes of a new version, and 051 of new content.
func TestMigration050(t *testing.T) {
	testOneMoreOrigin(t, 50, noteKind{"ORIGIN_COOKIELESS_SHIFT", "project"}, noteKind{"ORIGIN_RELEASE", "app:2.4.0"})
}

func TestMigration051(t *testing.T) {
	testOneMoreOrigin(t, 51, noteKind{"ORIGIN_RELEASE", "app:2.4.0"}, noteKind{"ORIGIN_CONTENT_LAUNCH", "content:0"})
}

type noteKind struct{ origin, groupKey string }

// testOneMoreOrigin checks a migration that lets pug write notes of one more origin, newer, each with details and a
// grouping key as 041's origins have. Its down deletes those notes, keeps one of an older origin and restores the checks.
func testOneMoreOrigin(t *testing.T, version int64, older, newer noteKind) {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t)
	ctx := t.Context()
	migrations := testutil.PostgresMigrations(t, pg)
	if _, err := migrations.DownTo(ctx, version-1); err != nil {
		t.Fatalf("migrate down to %03d: %v", version-1, err)
	}
	before := constraints(t, pg.PgW)

	org, project := xid.New().String(), xid.New().String()
	at := time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC)
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
	} {
		if _, err := pg.PgW.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}
	// insert writes a day-long note of origin.
	insert := func(origin string, details, groupKey *string) (string, error) {
		id := xid.New().String()
		_, err := pg.PgW.Exec(ctx, `insert into annotations
			(id, project_id, start_time, end_time, text, origin, details, group_key)
			values ($1, $2, $3, $4, 'note', $5, $6::text::jsonb, $7)`,
			id, project, at, at.Add(24*time.Hour), origin, details, groupKey)
		return id, err
	}
	empty := "{}"
	kept, err := insert(older.origin, &empty, &older.groupKey)
	if err != nil {
		t.Fatalf("an %s note at %03d: %v; want it stored", older.origin, version-1, err)
	}
	// Postgres applies a table's checks in the order of their names, so the old details check refuses it first.
	var pgErr *pgconn.PgError
	if _, err := insert(newer.origin, &empty, &newer.groupKey); !errors.As(err, &pgErr) || pgErr.ConstraintName != "annotations_details_kind" {
		t.Fatalf("an %s note at %03d: %v; want annotations_details_kind to refuse it", newer.origin, version-1, err)
	}

	if _, err := migrations.UpTo(ctx, version); err != nil {
		t.Fatalf("migrate up to %03d: %v", version, err)
	}
	gone, err := insert(newer.origin, &empty, &newer.groupKey)
	if err != nil {
		t.Fatalf("an %s note: %v; want it stored", newer.origin, err)
	}
	for _, c := range []struct {
		name, origin      string
		details, groupKey *string
		constraint        string
	}{
		{"the newer with no details", newer.origin, nil, &newer.groupKey, "annotations_details_kind"},
		{"the newer with no group key", newer.origin, &empty, nil, "annotations_group_key_kind"},
		{"the older with no details", older.origin, nil, &older.groupKey, "annotations_details_kind"},
		{"an origin the list lacks", "ORIGIN_FUTURE", nil, nil, "annotations_origin_check"},
	} {
		_, err := insert(c.origin, c.details, c.groupKey)
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != c.constraint {
			t.Errorf("%s: %v; want %s to refuse it", c.name, err, c.constraint)
		}
	}

	if _, err := migrations.DownTo(ctx, version-1); err != nil {
		t.Fatalf("migrate down to %03d again: %v", version-1, err)
	}
	var olderNotes, newerNotes int
	if err := pg.PgW.QueryRow(ctx, "select count(*) filter (where id = $1), count(*) filter (where id = $2) from annotations",
		kept, gone).Scan(&olderNotes, &newerNotes); err != nil || olderNotes != 1 || newerNotes != 0 {
		t.Errorf("after the down, notes of the older origin = %d and of the newer = %d, %v; want 1 and 0", olderNotes, newerNotes, err)
	}
	if after := constraints(t, pg.PgW); !maps.Equal(after, before) {
		t.Errorf("constraints after the down = %v, want those before the up %v", after, before)
	}
	if _, err := migrations.UpTo(ctx, version); err != nil {
		t.Fatalf("migrate up to %03d again: %v", version, err)
	}
}

// constraints maps each constraint on annotations to its definition.
func constraints(t *testing.T, pg *pgxpool.Pool) map[string]string {
	t.Helper()
	rows, err := pg.Query(t.Context(), `select conname, pg_get_constraintdef(oid) from pg_constraint
		where conrelid = 'annotations'::regclass`)
	if err != nil {
		t.Fatalf("read constraints: %v", err)
	}
	found := map[string]string{}
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			t.Fatalf("read constraints: %v", err)
		}
		found[name] = def
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read constraints: %v", err)
	}
	return found
}
