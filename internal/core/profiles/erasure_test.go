package profiles_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/core/erasure/erasuretest"
	"github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/rs/xid"
)

// TestErasure_FullEraseReachesEventsAndRollups is the section 4.1 acceptance test: a
// data subject's events (across every distinct_id), the per-person ClickHouse
// rollups, the profile (PG + CH), aliases, and devices are all gone after
// erasure, while a control subject and the anonymous dashboard_event_rollup_daily
// aggregate are untouched. It also runs the pass again to pin idempotency.
func TestErasure_FullEraseReachesEventsAndRollups(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	projectID := seedProject(t, ctx, pg)
	write := dbwrite.New(pg.PgW)
	now := time.Now().UTC().Truncate(time.Second)

	const (
		externalID = "erase-me@example.com"
		anonID     = "anon-erase-1"
		keepExtID  = "keep@example.com"
	)
	profileID := xid.New().String()
	keepProfileID := xid.New().String()
	s1, s2, s3 := uuid.NewString(), uuid.NewString(), uuid.NewString()

	// PostgreSQL: target profile + an active device, plus a control profile.
	for _, p := range []struct{ id, ext string }{{profileID, externalID}, {keepProfileID, keepExtID}} {
		if _, err := write.UpsertProfileByExternalID(ctx, dbwrite.UpsertProfileByExternalIDParams{
			ID: p.id, ProjectID: projectID, ExternalID: postgres.NewText(p.ext), Properties: map[string]any{},
		}); err != nil {
			t.Fatalf("seed pg profile %s: %v", p.ext, err)
		}
	}
	deviceID := xid.New().String()
	if _, err := write.SaveProfileDevice(ctx, dbwrite.SaveProfileDeviceParams{
		ID: deviceID, Platform: "ios", ProfileID: postgres.NewText(profileID),
		ProjectID: projectID, Properties: map[string]any{}, Status: "active", Token: "tok-" + deviceID,
	}); err != nil {
		t.Fatalf("seed device: %v", err)
	}

	// ClickHouse: target + control profiles, the alias, and events. The target's
	// events are keyed by external_id (session s1) and the anon alias (session s2);
	// the control's by keepExtID (session s3).
	for _, p := range []struct{ id, ext string }{{profileID, externalID}, {keepProfileID, keepExtID}} {
		if err := ch.Conn.Exec(ctx,
			`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			p.id, projectID, p.ext, map[string]any{}, uint8(0), now, now,
		); err != nil {
			t.Fatalf("seed ch profile %s: %v", p.ext, err)
		}
	}
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		anonID, profileID, externalID, projectID,
	); err != nil {
		t.Fatalf("seed alias: %v", err)
	}
	for _, e := range []struct {
		distinctID, session string
		n                   int
	}{{externalID, s1, 3}, {anonID, s2, 2}, {keepExtID, s3, 2}} {
		for range e.n {
			testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, e.distinctID, "page_view", e.session,
				map[string]string{}, map[string]string{}, now)
		}
	}

	// The anonymous aggregate must survive erasure (decision "a"). Capture it now.
	rollupBefore := chCount(t, ctx, ch, "SELECT count() FROM dashboard_event_rollup_daily WHERE project_id = ?", projectID)
	if rollupBefore == 0 {
		t.Fatal("dashboard_event_rollup_daily empty after seeding; MV did not populate")
	}

	// Pin that the per-person rollups were actually populated before erasure, so
	// the post-erasure "count == 0" assertions below can't pass on an empty MV.
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id IN (?, ?)",
		projectID, externalID, anonID); got == 0 {
		t.Fatal("distinct_id_activity_states empty after seeding; MV did not populate")
	}

	svc := profiles.NewService(pg.PgW, ch.Conn)

	requestID, status, err := svc.RequestErasureByExternalID(ctx, projectID, externalID, "")
	if err != nil {
		t.Fatalf("RequestErasureByExternalID: %v", err)
	}
	if status != profiles.ComplianceStatusPending {
		t.Errorf("status = %q, want pending", status)
	}
	if got := erasuretest.Settle(t, pg.PgW, ch.Conn, projectID, requestID); got != "completed" {
		t.Fatalf("erasure ended %s, want completed", got)
	}

	// Events: the subject's are gone across all distinct_ids; the control survives.
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM events WHERE project_id = ? AND distinct_id IN (?, ?, ?)",
		projectID, externalID, anonID, profileID); got != 0 {
		t.Errorf("erased events remain: %d", got)
	}
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM events WHERE project_id = ? AND distinct_id = ?", projectID, keepExtID); got != 2 {
		t.Errorf("control events = %d, want 2 (must not be over-deleted)", got)
	}

	// Per-person rollups: gone for the subject, present for the control.
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id IN (?, ?)",
		projectID, externalID, anonID); got != 0 {
		t.Errorf("activity states remain: %d", got)
	}
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id = ?",
		projectID, keepExtID); got == 0 {
		t.Error("control activity state was deleted")
	}

	// Profile, aliases, devices: gone (CH + PG); control profile survives.
	if got := chCount(t, ctx, ch, "SELECT count() FROM profiles WHERE project_id = ? AND id = ?", projectID, profileID); got != 0 {
		t.Errorf("ch profile remains: %d", got)
	}
	if got := chCount(t, ctx, ch, "SELECT count() FROM profile_aliases WHERE project_id = ? AND profile_id = ?", projectID, profileID); got != 0 {
		t.Errorf("ch aliases remain: %d", got)
	}
	if got := pgCount(t, ctx, pg, "SELECT count(*) FROM profiles WHERE id = $1", profileID); got != 0 {
		t.Errorf("pg profile remains: %d", got)
	}
	if got := pgCount(t, ctx, pg, "SELECT count(*) FROM profiles WHERE id = $1", keepProfileID); got != 1 {
		t.Errorf("control pg profile = %d, want 1", got)
	}
	if got := pgCount(t, ctx, pg, "SELECT count(*) FROM profile_devices WHERE profile_id = $1", profileID); got != 0 {
		t.Errorf("pg devices remain (orphaned token = PII leak): %d", got)
	}

	// Anonymous aggregate retained, unchanged (decision "a").
	if got := chCount(t, ctx, ch, "SELECT count() FROM dashboard_event_rollup_daily WHERE project_id = ?", projectID); got != rollupBefore {
		t.Errorf("dashboard_event_rollup_daily count = %d, want %d (must be retained, not erased)", got, rollupBefore)
	}

	// Audit row reflects completion with the event count.
	dr, err := svc.GetDeletionRequest(ctx, projectID, requestID)
	if err != nil {
		t.Fatalf("GetDeletionRequest: %v", err)
	}
	if profiles.ComplianceStatus(dr.Status) != profiles.ComplianceStatusCompleted {
		t.Errorf("request status = %q, want completed", dr.Status)
	}
	if dr.EventsAffected != 5 {
		t.Errorf("events_identified = %d, want 5", dr.EventsAffected)
	}
	if !dr.CompletedAt.Valid {
		t.Error("completed_at is NULL, want set")
	}

	// Idempotency: another pass over the completed request is a clean no-op.
	if got := erasuretest.Settle(t, pg.PgW, ch.Conn, projectID, requestID); got != "completed" {
		t.Fatalf("second settle (idempotency) ended %s, want completed", got)
	}
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM events WHERE project_id = ? AND distinct_id IN (?, ?, ?)",
		projectID, externalID, anonID, profileID); got != 0 {
		t.Errorf("events reappeared after re-run: %d", got)
	}
}

// TestErasure_ByExternalIDWithNoProfile pins the no-profile path: events keyed
// directly by an external_id with no profile row must still be erased.
func TestErasure_ByExternalIDWithNoProfile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	projectID := seedProject(t, ctx, pg)
	now := time.Now().UTC().Truncate(time.Second)
	const ghostID = "ghost@example.com"
	session := uuid.NewString()

	// Events only, no profile row, no alias.
	for range 4 {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, ghostID, "page_view", session,
			map[string]string{}, map[string]string{}, now)
	}

	svc := profiles.NewService(pg.PgW, ch.Conn)
	requestID, _, err := svc.RequestErasureByExternalID(ctx, projectID, ghostID, "")
	if err != nil {
		t.Fatalf("RequestErasureByExternalID: %v", err)
	}
	if got := erasuretest.Settle(t, pg.PgW, ch.Conn, projectID, requestID); got != "completed" {
		t.Fatalf("erasure ended %s, want completed", got)
	}

	if got := chCount(t, ctx, ch, "SELECT count() FROM events WHERE project_id = ? AND distinct_id = ?", projectID, ghostID); got != 0 {
		t.Errorf("events remain for no-profile erasure: %d", got)
	}
	dr, err := svc.GetDeletionRequest(ctx, projectID, requestID)
	if err != nil {
		t.Fatalf("GetDeletionRequest: %v", err)
	}
	if profiles.ComplianceStatus(dr.Status) != profiles.ComplianceStatusCompleted {
		t.Errorf("status = %q, want completed", dr.Status)
	}
	if dr.EventsAffected != 4 {
		t.Errorf("events_identified = %d, want 4", dr.EventsAffected)
	}
	if dr.ProfileID.Valid {
		t.Errorf("profile_id = %q, want NULL (no profile resolved)", dr.ProfileID.String)
	}
}

// TestErasure_ByID_FullErase pins the dashboard "delete this profile" entry
// point (RequestErasureByID): the hard erasure must reach the events across the
// full distinct_id fan-out (profile id + external_id + alias), the profile, and
// the alias, not just the synchronous prelude.
func TestErasure_ByID_FullErase(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	projectID := seedProject(t, ctx, pg)
	write := dbwrite.New(pg.PgW)
	now := time.Now().UTC().Truncate(time.Second)

	const (
		externalID = "by-id-erase@example.com"
		anonID     = "anon-by-id-1"
	)
	profileID := xid.New().String()
	s1, s2 := uuid.NewString(), uuid.NewString()

	if _, err := write.UpsertProfileByExternalID(ctx, dbwrite.UpsertProfileByExternalIDParams{
		ID: profileID, ProjectID: projectID, ExternalID: postgres.NewText(externalID), Properties: map[string]any{},
	}); err != nil {
		t.Fatalf("seed pg profile: %v", err)
	}
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		profileID, projectID, externalID, map[string]any{}, uint8(0), now, now,
	); err != nil {
		t.Fatalf("seed ch profile: %v", err)
	}
	if err := ch.Conn.Exec(ctx,
		`INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES (?, ?, ?, ?)`,
		anonID, profileID, externalID, projectID,
	); err != nil {
		t.Fatalf("seed alias: %v", err)
	}
	for _, e := range []struct {
		distinctID, session string
		n                   int
	}{{externalID, s1, 2}, {anonID, s2, 2}} {
		for range e.n {
			testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, e.distinctID, "page_view", e.session,
				map[string]string{}, map[string]string{}, now)
		}
	}

	svc := profiles.NewService(pg.PgW, ch.Conn)
	requestID, status, err := svc.RequestErasureByID(ctx, projectID, profileID, "")
	if err != nil {
		t.Fatalf("RequestErasureByID: %v", err)
	}
	if status != profiles.ComplianceStatusPending {
		t.Errorf("status = %q, want pending", status)
	}
	if got := erasuretest.Settle(t, pg.PgW, ch.Conn, projectID, requestID); got != "completed" {
		t.Fatalf("erasure ended %s, want completed", got)
	}

	if got := chCount(t, ctx, ch,
		"SELECT count() FROM events WHERE project_id = ? AND distinct_id IN (?, ?, ?)",
		projectID, externalID, anonID, profileID); got != 0 {
		t.Errorf("events remain after by-id erase: %d", got)
	}
	if got := chCount(t, ctx, ch, "SELECT count() FROM profiles WHERE project_id = ? AND id = ?", projectID, profileID); got != 0 {
		t.Errorf("ch profile remains: %d", got)
	}
	if got := chCount(t, ctx, ch, "SELECT count() FROM profile_aliases WHERE project_id = ? AND profile_id = ?", projectID, profileID); got != 0 {
		t.Errorf("ch aliases remain: %d", got)
	}
	if got := pgCount(t, ctx, pg, "SELECT count(*) FROM profiles WHERE id = $1", profileID); got != 0 {
		t.Errorf("pg profile remains: %d", got)
	}

	dr, err := svc.GetDeletionRequest(ctx, projectID, requestID)
	if err != nil {
		t.Fatalf("GetDeletionRequest: %v", err)
	}
	if profiles.ComplianceStatus(dr.Status) != profiles.ComplianceStatusCompleted {
		t.Errorf("status = %q, want completed", dr.Status)
	}
	if dr.EventsAffected != 4 {
		t.Errorf("events_identified = %d, want 4", dr.EventsAffected)
	}
	if !dr.ProfileID.Valid || dr.ProfileID.String != profileID {
		t.Errorf("recorded profile_id = %v, want %q", dr.ProfileID, profileID)
	}
}

// TestErasure_CrossProjectIsolation guards the multi-tenant boundary: erasing a
// data subject in one project must not touch an identical external_id in another
// project. Every erase mutation is project_id-scoped; this pins that it stays so.
func TestErasure_CrossProjectIsolation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	projectA := seedProject(t, ctx, pg)
	projectB := seedProject(t, ctx, pg)
	write := dbwrite.New(pg.PgW)
	now := time.Now().UTC().Truncate(time.Second)

	const sharedExtID = "shared@example.com" // same external_id lives in both projects
	profileA, profileB := xid.New().String(), xid.New().String()
	sessionA, sessionB := uuid.NewString(), uuid.NewString()

	for _, p := range []struct{ proj, id, session string }{{projectA, profileA, sessionA}, {projectB, profileB, sessionB}} {
		if _, err := write.UpsertProfileByExternalID(ctx, dbwrite.UpsertProfileByExternalIDParams{
			ID: p.id, ProjectID: p.proj, ExternalID: postgres.NewText(sharedExtID), Properties: map[string]any{},
		}); err != nil {
			t.Fatalf("seed pg profile: %v", err)
		}
		if err := ch.Conn.Exec(ctx,
			`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			p.id, p.proj, sharedExtID, map[string]any{}, uint8(0), now, now,
		); err != nil {
			t.Fatalf("seed ch profile: %v", err)
		}
		for range 3 {
			testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), p.proj, sharedExtID, "page_view", p.session,
				map[string]string{}, map[string]string{}, now)
		}
	}

	if got := chCount(t, ctx, ch,
		"SELECT count() FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id = ?",
		projectB, sharedExtID); got == 0 {
		t.Fatal("project B activity state empty after seeding; MV did not populate")
	}

	svc := profiles.NewService(pg.PgW, ch.Conn)
	requestID, _, err := svc.RequestErasureByExternalID(ctx, projectA, sharedExtID, "")
	if err != nil {
		t.Fatalf("RequestErasureByExternalID: %v", err)
	}
	if got := erasuretest.Settle(t, pg.PgW, ch.Conn, projectA, requestID); got != "completed" {
		t.Fatalf("erasure ended %s, want completed", got)
	}

	// Project A is erased.
	if got := chCount(t, ctx, ch, "SELECT count() FROM events WHERE project_id = ? AND distinct_id = ?", projectA, sharedExtID); got != 0 {
		t.Errorf("project A events remain: %d", got)
	}
	// Project B, with the SAME external_id, must be entirely untouched.
	if got := chCount(t, ctx, ch, "SELECT count() FROM events WHERE project_id = ? AND distinct_id = ?", projectB, sharedExtID); got != 3 {
		t.Errorf("project B events = %d, want 3 (cross-project erasure leak)", got)
	}
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id = ?",
		projectB, sharedExtID); got == 0 {
		t.Error("project B activity state deleted (cross-project erasure leak)")
	}
	if got := chCount(t, ctx, ch, "SELECT count() FROM profiles WHERE project_id = ? AND id = ?", projectB, profileB); got != 1 {
		t.Errorf("project B ch profile = %d, want 1", got)
	}
	if got := pgCount(t, ctx, pg, "SELECT count(*) FROM profiles WHERE id = $1", profileB); got != 1 {
		t.Errorf("project B pg profile = %d, want 1", got)
	}
}

// TestErasure_RetryReopensInsteadOfDuplicating pins the idempotency contract: a
// repeated erasure request for the same subject returns the existing ledger row
// rather than inserting a duplicate, and a previously-failed request is revived
// (status back to pending, error cleared) so the next pass carries it to completion.
func TestErasure_RetryReopensInsteadOfDuplicating(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	projectID := seedProject(t, ctx, pg)
	now := time.Now().UTC().Truncate(time.Second)
	const extID = "retry@example.com"
	session := uuid.NewString()
	for range 2 {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, extID, "page_view", session,
			map[string]string{}, map[string]string{}, now)
	}

	svc := profiles.NewService(pg.PgW, ch.Conn)

	req1, _, err := svc.RequestErasureByExternalID(ctx, projectID, extID, "")
	if err != nil {
		t.Fatalf("first request: %v", err)
	}

	// A second request for the same subject must reuse the row, not duplicate it.
	req2, _, err := svc.RequestErasureByExternalID(ctx, projectID, extID, "")
	if err != nil {
		t.Fatalf("second request: %v", err)
	}
	if req2 != req1 {
		t.Errorf("second request id = %q, want reuse of %q", req2, req1)
	}
	if got := pgCount(t, ctx, pg,
		"SELECT count(*) FROM compliance_requests WHERE project_id = $1 AND external_id = $2", projectID, extID); got != 1 {
		t.Errorf("compliance_requests rows = %d, want 1 (duplicate ledger entry)", got)
	}

	// Simulate a permanent failure, then retry: the failed row must be revived.
	if _, err := pg.PgW.Exec(ctx,
		`UPDATE compliance_requests SET status = 'failed', error = 'boom' WHERE id = $1`, req1); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	req3, status3, err := svc.RequestErasureByExternalID(ctx, projectID, extID, "")
	if err != nil {
		t.Fatalf("retry after failed: %v", err)
	}
	if req3 != req1 {
		t.Errorf("revived request id = %q, want %q", req3, req1)
	}
	if status3 != profiles.ComplianceStatusPending {
		t.Errorf("revived status = %q, want pending", status3)
	}
	dr, err := svc.GetDeletionRequest(ctx, projectID, req1)
	if err != nil {
		t.Fatalf("GetDeletionRequest: %v", err)
	}
	if profiles.ComplianceStatus(dr.Status) != profiles.ComplianceStatusPending {
		t.Errorf("row status = %q, want pending after revive", dr.Status)
	}
	if dr.Error.Valid && dr.Error.String != "" {
		t.Errorf("error = %q, want cleared after revive", dr.Error.String)
	}

	// The revived request still drives a real erasure to completion.
	if got := erasuretest.Settle(t, pg.PgW, ch.Conn, projectID, req1); got != "completed" {
		t.Fatalf("revived erasure ended %s, want completed", got)
	}
	if got := chCount(t, ctx, ch, "SELECT count() FROM events WHERE project_id = ? AND distinct_id = ?", projectID, extID); got != 0 {
		t.Errorf("events remain after revived erasure: %d", got)
	}
}

// TestErasure_ReopenClearsTheBatch pins what reopening a failed request resets: it
// goes back to pending out of its batch, with the tables it was done
// on forgotten, so the next pass queues every one of its deletes again. Its frozen
// identifiers stay.
func TestErasure_ReopenClearsTheBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	projectID := seedProject(t, ctx, pg)
	const extID = "reopen@example.com"
	requestID, batchID := xid.New().String(), xid.New().String()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"insert into erasure_batches (id) values ($1)", []any{batchID}},
		{`insert into compliance_requests (id, project_id, kind, external_id, status, error, distinct_ids,
			batch_id, first_statement, statement_count, done_tables)
			values ($1, $2, 'erase', $3::text, 'failed', 'boom', array[$3::text], $4, 3, 2, array['events'])`,
			[]any{requestID, projectID, extID, batchID}},
	} {
		if _, err := pg.PgW.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}

	got, status, err := profiles.NewService(pg.PgW, nil).RequestErasureByExternalID(ctx, projectID, extID, "")
	if err != nil {
		t.Fatalf("RequestErasureByExternalID: %v", err)
	}
	if got != requestID || status != profiles.ComplianceStatusPending {
		t.Fatalf("request %s %s, want %s reopened to pending", got, status, requestID)
	}

	var (
		rowStatus   string
		cleared     [4]bool
		distinctIDs []string
	)
	if err := pg.PgW.QueryRow(ctx, `select status, batch_id is null, first_statement is null,
		statement_count is null, cardinality(done_tables) = 0, distinct_ids
		from compliance_requests where id = $1`, requestID).Scan(
		&rowStatus, &cleared[0], &cleared[1], &cleared[2], &cleared[3], &distinctIDs); err != nil {
		t.Fatalf("read the request: %v", err)
	}
	if rowStatus != "pending" {
		t.Errorf("status = %q, want pending", rowStatus)
	}
	for i, column := range []string{"batch_id", "first_statement", "statement_count", "done_tables"} {
		if !cleared[i] {
			t.Errorf("%s not cleared by the reopen", column)
		}
	}
	if !slices.Equal(distinctIDs, []string{extID}) {
		t.Errorf("distinct_ids = %v, want the frozen %v kept", distinctIDs, []string{extID})
	}
}

// TestErasure_StaleRetryLeavesABatchedRequest pins a retry that read its request
// failed just before another retry revived it and a pass put it in a batch. The
// retry's reopen must leave the request in its batch, and report it as it now is.
func TestErasure_StaleRetryLeavesABatchedRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	projectID := seedProject(t, ctx, pg)
	const extID = "stale@example.com"
	requestID, batchID := xid.New().String(), xid.New().String()
	if _, err := pg.PgW.Exec(ctx, "insert into erasure_batches (id) values ($1)", batchID); err != nil {
		t.Fatalf("insert the batch: %v", err)
	}
	if _, err := pg.PgW.Exec(ctx, `insert into compliance_requests (id, project_id, kind, external_id, status, error, distinct_ids)
		values ($1, $2, 'erase', $3::text, 'failed', 'boom', array[$3::text])`, requestID, projectID, extID); err != nil {
		t.Fatalf("insert the request: %v", err)
	}

	// The other side holds the row while the retry reads it failed, and batches the
	// request before the retry's update can run.
	var wg sync.WaitGroup
	defer wg.Wait()
	other, err := pg.PgW.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = other.Rollback(ctx) }()
	if _, err := other.Exec(ctx, "select 1 from compliance_requests where id = $1 for update", requestID); err != nil {
		t.Fatalf("lock the request: %v", err)
	}
	var (
		gotID     string
		gotStatus profiles.ComplianceStatus
		gotErr    error
	)
	returned := make(chan struct{})
	wg.Go(func() {
		defer close(returned)
		gotID, gotStatus, gotErr = profiles.NewService(pg.PgW, nil).RequestErasureByExternalID(ctx, projectID, extID, "")
	})
	for waiting := 0; waiting == 0; time.Sleep(10 * time.Millisecond) {
		select {
		case <-returned:
			t.Fatalf("the retry returned before it waited on the row: %v", gotErr)
		default:
		}
		if err := pg.PgW.QueryRow(ctx, `select count(*) from pg_stat_activity
			where datname = current_database() and wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := other.Exec(ctx, `update compliance_requests set status = 'processing', error = null,
		batch_id = $2, first_statement = 0, statement_count = 1 where id = $1`, requestID, batchID); err != nil {
		t.Fatalf("batch the request: %v", err)
	}
	if err := other.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the retry never returned after the other side committed")
	}

	if gotErr != nil {
		t.Fatalf("RequestErasureByExternalID: %v", gotErr)
	}
	if gotID != requestID || gotStatus != profiles.ComplianceStatusProcessing {
		t.Errorf("request %s %s, want %s processing", gotID, gotStatus, requestID)
	}
	var status, batch string
	if err := pg.PgW.QueryRow(ctx, "select status, coalesce(batch_id, '') from compliance_requests where id = $1",
		requestID).Scan(&status, &batch); err != nil {
		t.Fatalf("read the request: %v", err)
	}
	if status != "processing" || batch != batchID {
		t.Errorf("status %q in batch %q, want processing in %q", status, batch, batchID)
	}
}

func seedProject(t *testing.T, ctx context.Context, pg *testutil.TestPostgres) string {
	t.Helper()
	orgID := xid.New().String()
	projectID := xid.New().String()
	if _, err := pg.PgW.Exec(ctx, `INSERT INTO orgs (id, display_name) VALUES ($1, $2)`, orgID, "test-org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pg.PgW.Exec(ctx,
		`INSERT INTO projects (id, org_id, display_name) VALUES ($1, $2, $3)`,
		projectID, orgID, "test-project",
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	return projectID
}

func chCount(t *testing.T, ctx context.Context, ch *testutil.TestClickHouse, query string, args ...any) uint64 {
	t.Helper()
	var n uint64
	if err := ch.Conn.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("ch count %q: %v", query, err)
	}
	return n
}

func pgCount(t *testing.T, ctx context.Context, pg *testutil.TestPostgres, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := pg.PgW.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("pg count %q: %v", query, err)
	}
	return n
}

// TestErasure_ByID_CookielessIsErasable pins that a controller CAN erase a
// cookieless id it can see.
//
// Migration 011 keeps cookieless- ids out of distinct_id_activity_states_mv, and
// hasActivity probes exactly that rollup, so bare-id erasure used to report
// ErrProfileNotFound for an id whose events demonstrably exist. The original
// rationale ("a cookieless id is unknowable to its own visitor, so no data
// subject can present one") is true of a VISITOR-initiated DSAR but says nothing
// about a controller: GetEventExplorer and GetActivityFeed both return
// cookieless ids unfiltered, so an admin can read one off the event explorer and
// click delete. "Not found" for data that exists is the wrong failure direction
// for an Art. 17 obligation.
//
// The consented control runs the identical entry point, so a regression that
// broke ordinary erasure could not hide behind this test.
func TestErasure_ByID_CookielessIsErasable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	projectID := seedProject(t, ctx, pg)
	now := time.Now().UTC().Truncate(time.Second)

	const (
		cookielessID = cookieless.IDPrefix + "Zm9vYmFyYmF6cXV4"
		controlID    = "anon-consented-control"
	)
	sessions := map[string]string{cookielessID: uuid.NewString(), controlID: uuid.NewString()}
	for _, did := range []string{cookielessID, controlID} {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, did, "page_view",
			sessions[did], map[string]string{}, map[string]string{}, now)
	}

	// Migration 011's WHERE still holds, the id is invisible to the activity
	// rollup. Erasure must succeed anyway, which is the whole point.
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id = ?",
		projectID, cookielessID); got != 0 {
		t.Fatalf("cookieless activity rows = %d, want 0 (migration 011 WHERE)", got)
	}
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id = ?",
		projectID, controlID); got != 1 {
		t.Fatalf("control activity rows = %d, want 1", got)
	}

	svc := profiles.NewService(pg.PgW, ch.Conn)

	requestID, status, err := svc.RequestErasureByID(ctx, projectID, cookielessID, "")
	if err != nil {
		t.Fatalf("RequestErasureByID(cookieless) = %v, want success, an id an admin can SEE must be erasable", err)
	}
	if status != profiles.ComplianceStatusPending {
		t.Errorf("status = %q, want pending", status)
	}
	if got := pgCount(t, ctx, pg,
		"SELECT count(*) FROM compliance_requests WHERE project_id = $1", projectID); got != 1 {
		t.Errorf("ledger rows = %d, want 1", got)
	}

	if got := erasuretest.Settle(t, pg.PgW, ch.Conn, projectID, requestID); got != "completed" {
		t.Fatalf("erasure ended %s, want completed", got)
	}
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM events WHERE project_id = ? AND distinct_id = ?",
		projectID, cookielessID); got != 0 {
		t.Errorf("cookieless events = %d after erasure, want 0", got)
	}

	// The consented control through the identical entry point still works, and is
	// untouched by the cookieless erase.
	if _, _, err := svc.RequestErasureByID(ctx, projectID, controlID, ""); err != nil {
		t.Fatalf("RequestErasureByID(consented control) = %v, want success", err)
	}
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM events WHERE project_id = ? AND distinct_id = ?",
		projectID, controlID); got != 1 {
		t.Errorf("control events = %d, want 1 (untouched by the cookieless erase)", got)
	}
}

// A note's chart query can name a person whose activity is gone, such as once
// retention deleted it, or after an erasure an older job completed without
// clearing the query. That is data the project holds, so erasure by that id goes
// ahead and clears it, where an id nothing holds is still not found.
func TestErasure_ByID_NamedOnlyByAChartQueryIsErasable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	projectID := seedProject(t, ctx, pg)
	const named = "anon-in-a-chart"
	noteID := xid.New().String()
	query := `{"insightType":"INSIGHT_TYPE_TRENDS","filterGroups":[{"filters":[{"property":"$distinct_id",` +
		`"operator":"FILTER_OPERATOR_EQUALS","values":["` + named + `"]}]}]}`
	if _, err := pg.PgW.Exec(ctx,
		"insert into annotations (id, project_id, start_time, text, origin, chart_query) values ($1, $2, now(), 'Pricing page', 'ORIGIN_PERSON', $3::jsonb)",
		noteID, projectID, query); err != nil {
		t.Fatalf("insert note: %v", err)
	}
	svc := profiles.NewService(pg.PgW, ch.Conn)

	// Part of the id is not the id.
	if _, _, err := svc.RequestErasureByID(ctx, projectID, "anon-in-a-char", ""); !errors.Is(err, profiles.ErrProfileNotFound) {
		t.Errorf("RequestErasureByID(an id nothing holds) = %v, want ErrProfileNotFound", err)
	}
	requestID, _, err := svc.RequestErasureByID(ctx, projectID, named, "")
	if err != nil {
		t.Fatalf("RequestErasureByID(an id a chart query names) = %v, want success", err)
	}
	if got := erasuretest.Settle(t, pg.PgW, ch.Conn, projectID, requestID); got != "completed" {
		t.Fatalf("erasure ended %s, want completed", got)
	}
	if got := pgCount(t, ctx, pg,
		"SELECT count(*) FROM annotations WHERE id = $1 AND chart_query IS NULL", noteID); got != 1 {
		t.Errorf("notes with their chart query cleared = %d, want the one naming the person", got)
	}
}

// Erasure is deliberately bot-blind: hasErasableActivity and the rollup DELETE name
// no `bot`, so a crawler's id stays discoverable and erasable even though every read
// path hides it by default. Migration 013 keys the activity rollup by bot, which is
// exactly what would tempt someone to add `bot = 0` to the probe and 404 an Art. 17
// request for data the system still holds.
func TestErasure_ByID_BotTaggedIsErasable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	projectID := seedProject(t, ctx, pg)
	now := time.Now().UTC().Truncate(time.Second)

	const botID = "anon-crawler-erase"
	crawler := map[string]string{"$bot": "true", "$bot_reason": "user_agent"}
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, botID, "page_view",
		uuid.NewString(), crawler, map[string]string{}, now)

	// The id sits in the rollup under bot = 1, so a probe that filtered on bot = 0
	// would see nothing and report ErrProfileNotFound.
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id = ? AND bot = 1",
		projectID, botID); got != 1 {
		t.Fatalf("bot activity rows = %d, want 1 (migration 013 splits by bot)", got)
	}

	svc := profiles.NewService(pg.PgW, ch.Conn)

	requestID, status, err := svc.RequestErasureByID(ctx, projectID, botID, "")
	if err != nil {
		t.Fatalf("RequestErasureByID(bot-tagged) = %v, want success, erasure must stay bot-blind", err)
	}
	if status != profiles.ComplianceStatusPending {
		t.Errorf("status = %q, want pending", status)
	}

	if got := erasuretest.Settle(t, pg.PgW, ch.Conn, projectID, requestID); got != "completed" {
		t.Fatalf("erasure ended %s, want completed", got)
	}
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM events WHERE project_id = ? AND distinct_id = ?",
		projectID, botID); got != 0 {
		t.Errorf("bot events = %d after erasure, want 0", got)
	}
	if got := chCount(t, ctx, ch,
		"SELECT count() FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id = ?",
		projectID, botID); got != 0 {
		t.Errorf("bot activity rows = %d after erasure, want 0 (the bot = 1 row must go too)", got)
	}
}

// TestErasure_OpenRequestsPerProjectAreCapped pins the cap on a project's open erase
// requests: past it a new subject is refused, while a subject that already has an
// open request still gets it back and another project is unaffected. Reviving a
// failed request counts as opening one.
func TestErasure_OpenRequestsPerProjectAreCapped(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	projectID := seedProject(t, ctx, pg)
	if _, err := pg.PgW.Exec(ctx, `insert into compliance_requests (id, project_id, kind, external_id)
		select 'cap' || lpad(g::text, 17, '0'), $1, 'erase', 'subject-' || g
		from generate_series(1, $2::int) g`, projectID, profiles.MaxOpenErasures); err != nil {
		t.Fatalf("seed open requests: %v", err)
	}
	svc := profiles.NewService(pg.PgW, nil)

	if _, _, err := svc.RequestErasureByExternalID(ctx, projectID, "subject-new", ""); !errors.Is(err, profiles.ErrTooManyOpenErasures) {
		t.Errorf("request past the cap: err %v, want ErrTooManyOpenErasures", err)
	}
	if id, _, err := svc.RequestErasureByExternalID(ctx, projectID, "subject-1", ""); err != nil || id != "cap00000000000000001" {
		t.Errorf("request for a subject with an open request: id %q, err %v; want that request", id, err)
	}
	if _, _, err := svc.RequestErasureByExternalID(ctx, seedProject(t, ctx, pg), "subject-new", ""); err != nil {
		t.Errorf("request in another project: %v", err)
	}

	if _, err := pg.PgW.Exec(ctx, `update compliance_requests set status = 'failed' where id = 'cap00000000000000002'`); err != nil {
		t.Fatalf("fail a request: %v", err)
	}
	if _, _, err := svc.RequestErasureByExternalID(ctx, projectID, "subject-new", ""); err != nil {
		t.Fatalf("request once one failed: %v", err)
	}
	if _, _, err := svc.RequestErasureByExternalID(ctx, projectID, "subject-2", ""); !errors.Is(err, profiles.ErrTooManyOpenErasures) {
		t.Errorf("reviving a failed request past the cap: err %v, want ErrTooManyOpenErasures", err)
	}
}
