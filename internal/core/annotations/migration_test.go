package annotations

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
