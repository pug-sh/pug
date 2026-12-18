package annotations

import (
	"errors"
	"strings"
	"testing"
	"time"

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
