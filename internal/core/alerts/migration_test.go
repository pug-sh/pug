package alerts

import (
	"testing"

	"github.com/pug-sh/pug/internal/testutil"
)

// 046 gives each kind of alert email its own choice, in the row that held the
// first kind's.
func TestMigration046(t *testing.T) {
	f := newFixture(t)
	vic, ann, mel := f.person(t, "vic", viewer), f.person(t, "ann", admin), f.person(t, "mel", member)
	migrations := testutil.PostgresMigrations(t, &testutil.TestPostgres{PgW: f.pg})
	if _, err := migrations.DownTo(t.Context(), 45); err != nil {
		t.Fatalf("migrate down to 044: %v", err)
	}
	f.exec(t, "insert into alert_subscriptions (customer_id, project_id, subscribed) values ($1, $3, true), ($2, $3, false)",
		vic, ann, f.project)

	if _, err := migrations.UpTo(t.Context(), 46); err != nil {
		t.Fatalf("migrate up to 046: %v", err)
	}
	// Ann was told that no more alerts would come. Vic chose before there was a second kind.
	f.wantRows(t, `select c.display_name || ' ' || s.subscribed || ' ' || coalesce(s.traffic_source_subscribed::text, 'null')
		from alert_subscriptions s join customers c on c.id = s.customer_id order by 1`, "ann false false", "vic true null")

	f.exec(t, "insert into alert_subscriptions (customer_id, project_id, traffic_source_subscribed) values ($1, $2, true)", mel, f.project)
	f.email(t, vic, TrafficGap, "gap")
	f.email(t, vic, TrafficSource, "source")
	if _, err := migrations.DownTo(t.Context(), 45); err != nil {
		t.Fatalf("migrate down to 044 again: %v", err)
	}
	f.wantRows(t, `select c.display_name || ' ' || s.subscribed
		from alert_subscriptions s join customers c on c.id = s.customer_id order by 1`, "ann false", "vic true")
	// A release before 046 would tell Vic that the project has no visitors.
	f.wantRows(t, "select unsubscribe_token || ' ' || state from alert_emails order by 1", "gap pending", "source canceled")
}

// 048 lets an email be about a week. Its Down keeps the emails about notes.
func TestMigration048(t *testing.T) {
	f := newFixture(t)
	mel := f.person(t, "mel", member)
	f.choose(t, mel, WeekSummary, true)
	f.email(t, mel, TrafficGap, "gap")
	f.email(t, mel, WeekSummary, "week")
	for _, sql := range []string{
		"update alert_emails set week_summary_id = null where unsubscribe_token = 'week'",
		"update alert_emails set week_summary_id = (select id from week_summaries) where unsubscribe_token = 'gap'",
	} {
		if _, err := f.pg.Exec(t.Context(), sql); err == nil {
			t.Errorf("an email is about nothing, or about two things: %s", sql)
		}
	}

	migrations := testutil.PostgresMigrations(t, &testutil.TestPostgres{PgW: f.pg})
	if _, err := migrations.DownTo(t.Context(), 47); err != nil {
		t.Fatalf("migrate down from 048: %v", err)
	}
	f.wantRows(t, "select unsubscribe_token || ' ' || state from alert_emails", "gap pending")
	if _, err := migrations.UpTo(t.Context(), 48); err != nil {
		t.Fatalf("migrate up to 048 again: %v", err)
	}
	f.wantSubscribed(t, mel, f.project, both)
}
