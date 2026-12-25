package releases

import (
	"testing"
	"time"

	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/testutil"
)

// Until 052 an app's version began when any version was last out on its platform, which can be days back, and so did its note.
// 052 has both begin a pass before the one that found the version.
func TestMigration052(t *testing.T) {
	f := newFixture(t)
	id := f.keylessProject(t)
	migrations := testutil.PostgresMigrations(t, &testutil.TestPostgres{PgW: f.pg})
	if _, err := migrations.DownTo(t.Context(), 51); err != nil {
		t.Fatalf("migrate down to 051: %v", err)
	}
	// Each starts so long before passNow, when it ends.
	releases := []struct {
		kind         Kind
		target       string
		before, want time.Duration
	}{
		{App, "android", 9 * day, passEvery},
		{App, "ios", passEvery, passEvery},
		{App, "linux", 5 * time.Minute, 5 * time.Minute},
		{Website, "example.com", 9 * day, 9 * day},
	}
	for _, r := range releases {
		if _, err := f.pg.Exec(t.Context(), `insert into releases (id, project_id, kind, target, version, after_time, seen_time, last_seen_time)
			values ($1, $2, $3, $4, '2.4.0', $5, $6, $6)`, xid.New().String(), id, r.kind, r.target, passNow.Add(-r.before), passNow); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.pg.Exec(t.Context(), `insert into releases (id, project_id, kind, target, version, seen_time, last_seen_time)
		values ($1, $2, 'app', 'macos', '2.4.0', $3, $3)`, xid.New().String(), id, passNow); err != nil {
		t.Fatal(err)
	}
	notes := []struct {
		origin, key  string
		before, want time.Duration
	}{
		{"ORIGIN_RELEASE", "app:2.4.0", 9 * day, passEvery},
		{"ORIGIN_RELEASE", "app:2.4.1", passEvery, passEvery},
		{"ORIGIN_RELEASE", "app:2.4.2", 5 * time.Minute, 5 * time.Minute},
		{"ORIGIN_RELEASE", "website:example.com:2026-05-04", 9 * day, 9 * day},
		{"ORIGIN_TRAFFIC_GAP", "app:gap", 9 * day, 9 * day},
	}
	for _, n := range notes {
		if _, err := f.pg.Exec(t.Context(), `insert into annotations (id, project_id, start_time, end_time, text, origin, details, group_key)
			values ($1, $2, $3, $4, 'note', $5, '{}', $6)`, xid.New().String(), id, passNow.Add(-n.before), passNow, n.origin, n.key); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := migrations.UpTo(t.Context(), 52); err != nil {
		t.Fatalf("migrate up to 052: %v", err)
	}
	began := func(what, sql string, want time.Duration, args ...any) {
		t.Helper()
		var start time.Time
		if err := f.pg.QueryRow(t.Context(), sql, args...).Scan(&start); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := passNow.Sub(start); got != want {
			t.Errorf("%s begins %s before it ends, want %s", what, got, want)
		}
	}
	for _, r := range releases {
		began("the version of "+r.target, "select after_time from releases where target = $1", r.want, r.target)
	}
	for _, n := range notes {
		began("the note "+n.key, "select start_time from annotations where group_key = $1", n.want, n.key)
	}
	var untouched int
	if err := f.pg.QueryRow(t.Context(), `select count(*) from releases where adopted_time is null and
		(target <> 'macos' or after_time is null)`).Scan(&untouched); err != nil {
		t.Fatal(err)
	}
	if untouched != len(releases)+1 {
		t.Errorf("%d versions aren't adopted and are as new as before, want all %d", untouched, len(releases)+1)
	}
}
