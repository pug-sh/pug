// Package demo runs the rolling demo-traffic generator: an eternally-running
// worker that plays Pug & Pals sessions out in real time so the public demo
// dashboard and live map always show fresh data.
//
// Sessions are spawned at a Poisson-ish rate shaped by the seed generator's
// diurnal/weekly curve, and each session's events are written one at a time,
// at their generated timestamps, straight into ClickHouse via the same insert
// path the historical backfill uses. The worker is fully self-contained: it
// owns its ClickHouse connection and depends on no other workers (no NATS hop),
// so a single deployment seeds-then-streams. The rollup materialized view still
// fires on these direct inserts, exactly as for real traffic.
//
// The demo project is derived from the demo user (woof@pug.sh), seeded on
// first run, so no project id needs to be configured. The worker is gated by
// PUG_DEMO_ENABLED everywhere (the same flag `pug server` reads to expose the
// demo login): when off, `pug dev` never spawns it and the standalone `pug
// worker demo` idles (stays running, generates nothing, so a k8s Deployment
// doesn't restart-loop). Peak volume is controlled by
// PUG_DEMO_PEAK_SESSIONS_PER_MIN (default 6: 30-50k events/day with the
// default journey mix).
//
// All of that is the old demo's. The one that follows the script
// (internal/app/seed/clickhouse/script.go) is in build.go: on a database without a
// demo, or, with PUG_DEMO_REBUILD_ENABLED, beside an old one.
package demo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sethvargo/go-envconfig"

	seed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	clickhousedeps "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
)

type Config struct {
	// Rebuild has a database with an old demo build the new one beside it.
	Rebuild bool `env:"PUG_DEMO_REBUILD_ENABLED,default=false"`
	// The rest is about an old demo.
	PeakSessionsPerMin float64 `env:"PUG_DEMO_PEAK_SESSIONS_PER_MIN,default=6"`
	// One-time backfill volume used when the demo project has no events yet.
	SeedCount int64 `env:"PUG_DEMO_SEED_COUNT,default=500000"`
	SeedBatch int   `env:"PUG_DEMO_SEED_BATCH,default=10000"`
}

// Enabled reports whether the demo is turned on, via PUG_DEMO_ENABLED. It is the
// single demo switch: it gates the rolling worker everywhere, in `pug dev` (which
// also uses it to decide whether to spawn the goroutine and what to print) and in
// the standalone `pug worker demo` (enforced inside Run), and `pug server`
// reads the same env var to expose AuthService.DemoSignIn. A plain on/off
// switch; the demo project is derived from the demo user, so no project id is
// configured.
//
// A non-empty value that isn't a bool literal is treated as off (fail closed:
// this gates a public, credential-less login) but logged as a misconfiguration,
// so a demo deployment meant to be on isn't silently disabled by a typo. `pug
// server` reaches the same value through envconfig, which rejects a malformed
// bool outright; this is the matching guard on the worker side.
func Enabled(ctx context.Context) bool {
	raw := os.Getenv("PUG_DEMO_ENABLED")
	enabled, malformed := parseEnabled(raw)
	if malformed {
		slog.WarnContext(ctx, "PUG_DEMO_ENABLED is set to a non-boolean value; treating demo as disabled (use true/false)",
			slog.String("value", raw))
	}
	return enabled
}

// parseEnabled interprets the raw PUG_DEMO_ENABLED value: enabled reports whether
// the demo is on; malformed flags a non-empty value that isn't a bool literal (an
// empty value is the legitimate "off" default, not a misconfiguration). Pure so
// the parse boundary is unit-tested, mirroring decideSeedAction.
func parseEnabled(raw string) (enabled, malformed bool) {
	if raw == "" {
		return false, false
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, true
	}
	return v, false
}

func Run(ctx context.Context) error {
	// PUG_DEMO_ENABLED is the single demo switch: off (the default) means no demo
	// anywhere: neither the rolling worker here nor the server's DemoSignIn
	// login. Gating inside Run covers every standalone entry (`pug worker demo`
	// and the cmd/workers/demo binary); `pug dev` additionally checks Enabled()
	// before spawning the goroutine.
	//
	// When disabled, idle instead of returning: this is a long-lived worker, so
	// on k8s an immediate exit (even exit 0) is restarted in a loop under the
	// Deployment's restartPolicy. Block until the process is signalled, then exit
	// cleanly, with the same shutdown semantics as the running worker (StartWorker
	// also returns nil on ctx cancellation), so the pod stays Running and does no
	// work until the flag is flipped on. The worker has no health port, so
	// idling trips no probe; it holds no resources (no telemetry/ClickHouse set
	// up below this point).
	if !Enabled(ctx) {
		slog.WarnContext(ctx, "demo worker disabled (PUG_DEMO_ENABLED not true); idling without generating traffic")
		<-ctx.Done()
		return nil
	}

	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	var cfg Config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return err
	}
	if cfg.PeakSessionsPerMin <= 0 {
		return fmt.Errorf("PUG_DEMO_PEAK_SESSIONS_PER_MIN must be > 0, got %v", cfg.PeakSessionsPerMin)
	}
	// Here, since no retry mends a bad one.
	if _, err := pgseed.AdminPasswordFromEnv(); err != nil {
		return err
	}

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return err
	}
	pg, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return err
	}
	defer pg.Close()

	// The worker owns the ClickHouse connection for both the one-time backfill
	// and the eternal live stream, so it writes traffic directly (no NATS).
	var chCfg clickhousedeps.Config
	if err := envconfig.Process(ctx, &chCfg); err != nil {
		return err
	}
	chDB, err := clickhousedeps.NewFromConfig(ctx, &chCfg)
	if err != nil {
		return err
	}
	defer func() {
		if err := chDB.Conn.Close(); err != nil {
			slog.WarnContext(ctx, "failed to close clickhouse connection", slogx.Error(err))
		}
	}()

	keepRunning(ctx, func(ctx context.Context) error { return runOnce(ctx, cfg, pg, chDB.Conn) })
	return nil
}

// retryAfter is how long the worker waits before it starts over.
const retryAfter = 30 * time.Second

// keepRunning starts run over whenever it ends, until ctx is done.
func keepRunning(ctx context.Context, run func(context.Context) error) {
	for {
		err := run(ctx)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrBusy) || errors.Is(err, errDeleted) {
			slog.WarnContext(ctx, "the demo worker starts over soon", slogx.Error(err), slog.Duration("after", retryAfter))
		} else {
			slog.ErrorContext(ctx, "the demo worker failed and starts over soon", slogx.Error(err), slog.Duration("after", retryAfter))
			telemetry.RecordError(ctx, err)
		}
		if pause(ctx, retryAfter) != nil {
			return
		}
	}
}

// runOnce finds the demo, or creates it, brings it up to now and plays it until ctx is done or something fails.
func runOnce(ctx context.Context, cfg Config, pg *pgxpool.Pool, ch *clickhousedeps.Conn) error {
	lock, err := TakeLock(ctx, pg)
	if err != nil {
		return err
	}
	defer lock.Close(ctx)

	project, kind, err := pgseed.SeedAccount(ctx, pg, cfg.Rebuild)
	if err != nil {
		return fmt.Errorf("seed postgres account: %w", err)
	}
	// Ensure the showcase dashboards on every start (idempotent): they are static
	// config, independent of what the demo holds.
	if err := pgseed.SeedDemoDashboards(ctx, pg, project.ID); err != nil {
		return fmt.Errorf("seed demo dashboards: %w", err)
	}

	if kind != pgseed.Old {
		d, err := Build(ctx, lock, pg, ch, project, kind, BuildOptions{Months: 6, Rest: true})
		if err != nil {
			return err
		}
		return d.Play(ctx)
	}
	return lock.hold(ctx, project.ID, func(ctx context.Context) error {
		if err := ensureSeed(ctx, cfg, pg, ch, project); err != nil {
			return err
		}
		if err := seed.BackfillCrawlerRequests(ctx, ch, project.ID, project.CreateTime.Time); err != nil {
			return err
		}
		if err := seed.BackfillAIVisits(ctx, ch, project.ID, project.CreateTime.Time); err != nil {
			return err
		}
		return StartWorker(ctx, pg, ch, cfg, project)
	})
}

type seedAction int

const (
	seedSkip        seedAction = iota // enough events present; go straight to live traffic
	seedWarnPartial                   // interrupted backfill; leave partial history, warn
	seedBackfill                      // empty project; run the one-time backfill
)

// decideSeedAction picks the backfill action from the current event count. A
// finished backfill inserts exactly seedCount rows and live traffic only grows
// it from there, so n >= seedCount is treated as "a prior run completed". That
// is a proxy, not a proof: the count alone can't distinguish a clean backfill
// from one that was interrupted early and then had live traffic push the total
// past seedCount: both read as complete. We accept that (the alternative is a
// persisted completion marker) because the blast radius is a slightly thin demo
// dashboard, not production data. 0 < n < seedCount is an interrupted backfill
// that re-running can't repair (random event ids defeat ReplacingMergeTree
// dedup). n == 0 is a fresh project.
func decideSeedAction(n uint64, seedCount int64) seedAction {
	switch {
	case n >= uint64(seedCount):
		return seedSkip
	case n > 0:
		return seedWarnPartial
	default:
		return seedBackfill
	}
}

// ensureSeed backfills an old demo that has no events yet: a few months of
// historical events, and then profiles for exactly the users those events belong
// to, so a profile never exists for a user with no events. Users whose join date
// is still in the future stay profile-less until they sign up live.
//
// The backfill runs only when the project has fewer than SeedCount events. A
// finished backfill inserts exactly SeedCount rows and live traffic only grows
// the count from there, so n >= SeedCount means a prior run completed it and we
// skip straight to live. A project stuck between 1 and SeedCount-1 events is a
// backfill that was interrupted mid-run (crash, OOM, pod eviction); because the
// synthetic events carry random ids the events ReplacingMergeTree can't dedup
// across runs, re-running would duplicate rather than repair, so ensureSeed
// logs a warning and leaves the partial history in place (recovery is to
// delete the project and restart, which builds a new demo).
func ensureSeed(ctx context.Context, cfg Config, pg *pgxpool.Pool, ch driver.Conn, project dbread.Project) error {
	n, err := seed.EventCount(ctx, ch, project.ID)
	if err != nil {
		return fmt.Errorf("check demo data: %w", err)
	}
	switch action := decideSeedAction(n, cfg.SeedCount); action {
	case seedSkip:
		// Events are present, so a prior backfill ran. The profile set is seeded
		// in a later step (SeedProfilesForUsers + CopyProfilesToClickHouse); a
		// crash between the backfill committing and that copy finishing can leave
		// the ClickHouse profiles behind Postgres. Reconcile by re-driving the
		// idempotent copy rather than serving a thin dashboard or demanding a
		// manual reset.
		return healDemoProfiles(ctx, pg, ch, project.ID, n)
	case seedWarnPartial:
		// A previous backfill was interrupted before it finished. Re-running
		// would duplicate rather than repair (each event has a random id the
		// ReplacingMergeTree can't dedup across runs), so surface it loudly
		// instead of silently shipping a thin dashboard.
		slog.WarnContext(ctx, "incomplete demo backfill detected, leaving partial history in place",
			slog.String("project_id", project.ID),
			slog.Uint64("events", n),
			slog.Int64("expected", cfg.SeedCount),
			slog.String("recovery", "delete this project with `pug projects delete` and restart the demo worker; it builds a new demo"),
		)
		return nil
	case seedBackfill:
		// Empty project: fall through to the one-time backfill below.
	default:
		return fmt.Errorf("unhandled seed action %d", action)
	}

	slog.InfoContext(ctx, "no demo data found, backfilling before live traffic",
		slog.String("project_id", project.ID),
		slog.Int64("count", cfg.SeedCount),
	)

	// Backfill events first and collect the users that actually produced events,
	// then seed Postgres profiles for exactly those users and copy them to
	// ClickHouse. This ordering is what guarantees a profile only ever exists for
	// a user with events. Most of the pool stays profile-less: the ~half whose
	// join date is still in the future (they sign up live as the wall clock
	// crosses their join) plus past users who churned before the backfill window.
	indices, err := seed.BackfillEvents(ctx, ch, project.ID, project.CreateTime.Time, cfg.SeedCount, cfg.SeedBatch)
	if err != nil {
		return fmt.Errorf("backfill events: %w", err)
	}

	if err := pgseed.SeedProfilesForUsers(ctx, pg, project.ID, indices); err != nil {
		return fmt.Errorf("seed profiles for active users: %w", err)
	}
	if err := seed.CopyProfilesToClickHouse(ctx, pg, ch, project.ID); err != nil {
		return fmt.Errorf("copy profiles to clickhouse: %w", err)
	}

	slog.InfoContext(ctx, "demo backfill complete",
		slog.String("project_id", project.ID),
		slog.Int("profiles", len(indices)),
	)
	return nil
}

// profileHealAction is the reconciliation decision for the demo profile set on a
// restart that finds events already present (the backfill ran). Live signups
// insert into ClickHouse only, so a healthy project has ClickHouse >= Postgres;
// only a ClickHouse count behind Postgres means a prior copy didn't finish.
type profileHealAction int

const (
	profileHealOK       profileHealAction = iota // ClickHouse in sync or ahead: nothing to do
	profileHealRecopy                            // ClickHouse behind Postgres: re-drive the idempotent copy
	profileHealNoSource                          // Postgres has no demo profiles: nothing to copy from
)

// decideProfileHeal maps the two profile counts onto the reconciliation action.
// Pure (no I/O) so the branch boundaries are unit-tested, mirroring
// decideSeedAction.
func decideProfileHeal(chProfiles uint64, pgProfiles int64) profileHealAction {
	switch {
	case pgProfiles == 0:
		return profileHealNoSource
	case int64(chProfiles) < pgProfiles:
		return profileHealRecopy
	default:
		return profileHealOK
	}
}

// healDemoProfiles reconciles the ClickHouse profile set against Postgres when a
// restart finds events already present. CopyProfilesToClickHouse is idempotent
// (ReplacingMergeTree + deterministic per-index properties), so a ClickHouse
// count behind Postgres (a copy that crashed partway, or never ran) is healed
// by simply re-driving it: already-present rows are untouched and live-created
// ClickHouse-only profiles are preserved. If Postgres itself has no demo
// profiles, a prior seed crashed before any profile was written and there is
// nothing to copy from; warn with the rebuild recovery and let the event-gated
// live stream lazily re-create profiles for users it re-sees.
func healDemoProfiles(ctx context.Context, pg *pgxpool.Pool, ch driver.Conn, projectID string, events uint64) error {
	chProfiles, err := seed.ProfileCount(ctx, ch, projectID)
	if err != nil {
		return fmt.Errorf("check clickhouse demo profiles: %w", err)
	}
	pgProfiles, err := pgseed.CountDemoProfiles(ctx, pg, projectID)
	if err != nil {
		return fmt.Errorf("check postgres demo profiles: %w", err)
	}

	action := decideProfileHeal(chProfiles, pgProfiles)
	switch action {
	case profileHealNoSource:
		slog.WarnContext(ctx, "demo events present but no postgres profiles; a prior seed likely crashed before seeding profiles",
			slog.String("project_id", projectID),
			slog.Uint64("events", events),
			slog.String("recovery", "delete this project with `pug projects delete` and restart the demo worker; it builds a new demo"),
		)
	case profileHealRecopy:
		slog.WarnContext(ctx, "demo clickhouse profiles behind postgres; re-copying to self-heal",
			slog.String("project_id", projectID),
			slog.Uint64("clickhouse", chProfiles),
			slog.Int64("postgres", pgProfiles),
		)
		if err := seed.CopyProfilesToClickHouse(ctx, pg, ch, projectID); err != nil {
			return fmt.Errorf("re-copy profiles to clickhouse: %w", err)
		}
	case profileHealOK:
		slog.InfoContext(ctx, "demo data present, skipping backfill",
			slog.String("project_id", projectID),
			slog.Uint64("events", events),
			slog.Uint64("profiles", chProfiles),
		)
	default:
		return fmt.Errorf("unhandled profile heal action %d", action)
	}
	return nil
}

type worker struct {
	ch        driver.Conn
	gen       *seed.LiveGenerator
	projectID string
	// mu guards ensured, the set of distinct ids whose profile this run has
	// already created. Many session goroutines (spawnLoop to players.Go) touch it
	// concurrently; the critical sections are a check-and-insert and a delete.
	mu      sync.Mutex
	ensured map[string]struct{}
	// insertProfile writes a live profile to ClickHouse; a field so tests can
	// substitute a fake. Defaults to seed.InsertLiveProfile in StartWorker.
	insertProfile func(ctx context.Context, ch driver.Conn, projectID string, p seed.LiveProfile) error
	// writeNotes stores the script's notes up to now; a field for the same reason.
	writeNotes func(ctx context.Context, project dbread.Project, now time.Time) error
}

// liveBotShare sets the flat bot session rate as a fraction of the
// configured human peak. ~4% keeps the bot filters and bot-score charts
// populated without bots dominating the live map. Bots don't follow the
// diurnal curve: they crawl around the clock, so their share of total traffic
// naturally rises at night when human traffic dips.
const liveBotShare = 0.04

func StartWorker(ctx context.Context, pg *pgxpool.Pool, ch driver.Conn, cfg Config, project dbread.Project) error {
	gen := seed.NewLiveGenerator()
	if err := gen.Recall(ctx, ch, project.ID); err != nil {
		return fmt.Errorf("read demo users back: %w", err)
	}
	w := &worker{
		ch:            ch,
		gen:           gen,
		projectID:     project.ID,
		ensured:       make(map[string]struct{}),
		insertProfile: seed.InsertLiveProfile,
		writeNotes: func(ctx context.Context, project dbread.Project, now time.Time) error {
			return pgseed.SeedDemoNotes(ctx, pg, project.ID, seed.Notes(project.CreateTime.Time, now))
		},
	}

	slog.InfoContext(ctx, "Starting demo traffic generator",
		slog.String("project_id", project.ID),
		slog.Float64("peak_sessions_per_min", cfg.PeakSessionsPerMin),
	)

	// players tracks in-flight session goroutines; loops tracks the
	// long-lived spawn loops. Keeping them separate means players only ever
	// gets Add'd from inside a running loop, so the final players.Wait() can't
	// race a concurrent Add: loops drain first (on ctx cancel), then sessions.
	var players, loops sync.WaitGroup
	defer players.Wait()

	// Bot sessions: constant low rate, 24/7.
	loops.Go(func() {
		w.spawnLoop(ctx, &players, func() float64 { return cfg.PeakSessionsPerMin * liveBotShare }, func() {
			w.play(ctx, w.gen.LiveBotSession(time.Now()))
		})
	})

	// Crawler requests, as a site's server reports them: one event each.
	loops.Go(func() {
		w.spawnLoop(ctx, &players, func() float64 { return seed.CrawlerRequestsPerMinute(time.Now()) }, func() {
			w.play(ctx, []seed.LiveEvent{seed.LiveCrawlerRequest(w.projectID, time.Now())})
		})
	})

	// Humans: rate follows the diurnal/weekly/episode curve.
	loops.Go(func() {
		w.spawnLoop(ctx, &players, func() float64 {
			return cfg.PeakSessionsPerMin * seed.TrafficFactor(time.Now())
		}, func() {
			w.playHuman(ctx, w.gen.LiveSession(time.Now()))
		})
	})

	loops.Go(func() { w.noteLoop(ctx, project) })

	loops.Wait()
	return nil
}

// noteLoop writes the script's notes, as the demo's owner would: those so far at
// the start, and a new one within the hour once a sale, a push campaign or a
// crashing app update begins. A write that fails is tried again an hour later.
func (w *worker) noteLoop(ctx context.Context, project dbread.Project) {
	hourly := time.NewTicker(time.Hour)
	defer hourly.Stop()
	for written := 0; ; {
		now := time.Now()
		if n := len(seed.Notes(project.CreateTime.Time, now)); n > written {
			if err := w.writeNotes(ctx, project, now); err != nil {
				slog.ErrorContext(ctx, "failed to write demo notes", slogx.Error(err))
				telemetry.RecordError(ctx, err)
			} else {
				written = n
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-hourly.C:
		}
	}
}

// spawnLoop spawns sessions as a Poisson process whose rate (sessions/min)
// is re-evaluated before each arrival. Delays are clamped so a quiet curve
// still emits something and a spike can't busy-loop. Each spawned session is
// tracked on players so shutdown can wait for in-flight sessions.
func (w *worker) spawnLoop(ctx context.Context, players *sync.WaitGroup, rate func() float64, spawn func()) {
	for {
		mean := time.Duration(float64(time.Minute) / rate())
		delay := time.Duration(float64(mean) * rand.ExpFloat64())
		delay = min(max(delay, time.Second), 5*time.Minute)

		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}

		players.Go(spawn)
	}
}

// playHuman ensures the session's user has a profile, then plays the session.
// Creating the profile here, the first time a user appears in this run, is how
// fresh signups keep showing up on the demo dashboard over time: as the wall
// clock crosses a user's join date the live generator forces their signup
// journey, and this attaches a profile to it. A profile is only ever created
// once there is a session of events to back it.
func (w *worker) playHuman(ctx context.Context, sess []seed.LiveEvent) {
	if len(sess) == 0 {
		return
	}
	w.ensureProfile(ctx, sess[0].DistinctID)
	w.play(ctx, sess)
}

// ensureProfile creates a ClickHouse profile for distinctID the first time it is
// seen this run, so the user appears on the (CH-backed) profiles page. Properties
// are deterministic per user, so re-creating an already-backfilled user leaves
// its properties, external_id and create_time unchanged: the profiles
// ReplacingMergeTree is versioned on insert_time, so this later write wins the
// merge and only its update_time (set to now) differs from the backfilled row.
// create_time is the user's join (their first-seen / anonymous-creation time,
// before identify). Bot ids are skipped. Best-effort: on failure the user is
// unmarked so the next session retries.
func (w *worker) ensureProfile(ctx context.Context, distinctID string) {
	w.mu.Lock()
	if _, seen := w.ensured[distinctID]; seen {
		w.mu.Unlock()
		return
	}
	w.ensured[distinctID] = struct{}{}
	w.mu.Unlock()

	idx, ok := seed.HumanUserIndex(distinctID)
	if !ok {
		return // bot or non-user id: never gets a profile
	}
	du := seed.DemoUserAt(idx)
	props, externalID := pgseed.DemoProfileProperties(idx)

	if err := w.insertProfile(ctx, w.ch, w.projectID, seed.LiveProfile{
		ID:         distinctID,
		ExternalID: externalID,
		Properties: props,
		CreateTime: du.Join,
		UpdateTime: time.Now(),
	}); err != nil {
		w.mu.Lock()
		delete(w.ensured, distinctID) // allow the next session to retry
		w.mu.Unlock()
		if errors.Is(err, context.Canceled) {
			return // cancellation during shutdown, not a real insert failure
		}
		slog.ErrorContext(ctx, "demo: failed to create live profile",
			slogx.Error(err), slog.String("distinct_id", distinctID))
		telemetry.RecordError(ctx, err)
	}
}

// play writes a session's events straight into ClickHouse as their timestamps
// come due, so the live feed sees a believable human pace.
func (w *worker) play(ctx context.Context, sess []seed.LiveEvent) {
	for _, e := range sess {
		if wait := time.Until(e.OccurTime); wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}

		if err := seed.InsertLiveEvent(ctx, w.ch, w.projectID, e); err != nil {
			if errors.Is(err, context.Canceled) {
				return // cancellation during shutdown, not a real insert failure
			}
			// Drop the rest of the session rather than retrying: this is
			// synthetic traffic and the next session is seconds away.
			slog.ErrorContext(ctx, "demo: failed to insert live event",
				slogx.Error(err), slog.String("distinct_id", e.DistinctID))
			telemetry.RecordError(ctx, err)
			return
		}
	}
}
