package releases

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

const (
	appVersionKey = "$appVersion"
	// A version is out once appVisitors people had it in appWindow, and one in appShare of the people on its platform.
	appWindow   = 24 * time.Hour
	appVisitors = 15
	appShare    = 10
	// It is adopted once one in adoptShare of them had it in appWindow, up to AdoptDays after pug first saw it.
	adoptShare = 3
	AdoptDays  = 28
	// appsLook is the cron_state task that has when a pass last looked at every app, named as cron.State names the job's.
	appsLook = "releases.apps"
)

// AppPlatforms are the values of $platform that are an app's.
var AppPlatforms = []string{"android", "fuchsia", "ios", "linux", "macos", "windows"}

// versionShape bounds what counts as a version, with a digit in it: anyone with a project's public key can send one, and
// people and assistants read it.
var versionShape = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,31}$`)

func isVersion(v string) bool {
	return versionShape.MatchString(v) && strings.ContainsAny(v, "0123456789")
}

// testBuild matches a build for testers by a word in its version that no other letter touches: 2.4.0-alpha.3 and 2.4.0dev3, but
// not 2.4.0-device. A beta isn't one, since some apps give everyone versions they call beta.
var testBuild = regexp.MustCompile(`(?i)(^|[^a-z])(alpha|nightly|dev|canary)([^a-z]|$)`)

func isTestBuild(version string) bool { return testBuild.MatchString(version) }

// app is a project's app on one platform.
type app struct{ project, platform string }

// appVersion is a version that is out, and how many people had it in the last appWindow.
type appVersion struct {
	name                       string
	visitors, platformVisitors int64
}

// adopted reports whether v, a new version that pug first saw at seen, is adopted at now. released is when pug first saw a
// version of the app that is no test build, and zero for none. If that wasn't before v, only testers had the app until then, and
// everyone else comes to it with v: that most have it says nothing about it.
func (v appVersion) adopted(seen, released, now time.Time) bool {
	return !isTestBuild(v.name) && !released.IsZero() && released.Before(seen) &&
		now.Sub(seen) <= AdoptDays*24*time.Hour && v.visitors*adoptShare >= v.platformVisitors
}

// apps stores the versions of the live projects' apps that are out.
func (s *Service) apps(ctx context.Context, now time.Time) (Result, error) {
	ids, err := s.liveProjects(ctx)
	if err != nil {
		return Result{}, err
	}
	look, err := s.read.GetCronState(ctx, appsLook)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) { // The first pass finds none, and goes on with a zero time.
		return Result{}, failed(ctx, "read when pug last looked at the apps", err)
	}
	out := make(map[app][]appVersion)
	for some := range slices.Chunk(ids, readProjects) {
		if err := s.versionsOut(ctx, out, some, now); err != nil {
			return Result{}, err
		}
	}
	fresh, err := s.saveVersions(ctx, out, look.LastRunAt.Time, now)
	res := Result{AppVersions: fresh}
	if err != nil { // A pass that failed is no look: a version it couldn't store was out by then.
		return res, err
	}
	if err := s.write.MarkCronRun(ctx, dbwrite.MarkCronRunParams{Task: appsLook, LastRunAt: postgres.NewTimestamptz(now)}); err != nil {
		return res, failed(ctx, "save when pug last looked at the apps", err)
	}
	return res, nil
}

// LookAtApps stores the versions of one project's apps that are out at now, as a pass would have then: now can lie in the past.
// looked is when the caller last looked at them. A pass doesn't count it as a look at every app.
func (s *Service) LookAtApps(ctx context.Context, projectID string, looked, now time.Time) error {
	out := make(map[app][]appVersion)
	if err := s.versionsOut(ctx, out, []string{projectID}, now); err != nil {
		return err
	}
	_, err := s.saveVersions(ctx, out, looked, now)
	return err
}

// saveVersions stores the versions in out, app by app, and returns how many of them are new. An app that fails stops no other.
// looked is when the caller last looked at them all.
func (s *Service) saveVersions(ctx context.Context, out map[app][]appVersion, looked, now time.Time) (int, error) {
	var fresh int
	var errs []error
	for _, a := range slices.SortedFunc(maps.Keys(out), func(a, b app) int {
		return cmp.Or(cmp.Compare(a.project, b.project), cmp.Compare(a.platform, b.platform))
	}) {
		n, err := s.saveAppVersions(ctx, a, out[a], looked, now)
		fresh += n
		errs = append(errs, err)
	}
	return fresh, errors.Join(errs...)
}

// versionsOut adds the versions of projectIDs' apps that are out to out. It counts an app's people after its versions'.
// Events only get more, so no version has more people than its platform.
func (s *Service) versionsOut(ctx context.Context, out map[app][]appVersion, projectIDs []string, now time.Time) error {
	version := chq.PropertyExpr(appVersionKey)
	count := func(ids []string, columns ...string) *chq.Query {
		return chq.NewQuery().
			Select(columns...).
			SelectExpr("uniqExact(distinct_id) AS visitors").
			From("events").
			Where(chq.In("project_id", ids), appEvents(AppPlatforms, now.Add(-appWindow), now)).
			GroupBy(columns...).
			HavingExpr("visitors >= ?", appVisitors).
			WithMaxMemoryUsage(readMaxMemory).
			WithSpillThreshold(readMaxMemory / 2)
	}
	found := make(map[app][]appVersion)
	if err := s.scan(ctx, "read app versions", count(projectIDs, "project_id", "platform", version), func(row scanner) error {
		var a app
		var v appVersion
		var visitors uint64
		if err := row.Scan(&a.project, &a.platform, &v.name, &visitors); err != nil {
			return err
		}
		if v.visitors = int64(visitors); isVersion(v.name) {
			found[a] = append(found[a], v)
		}
		return nil
	}); err != nil || len(found) == 0 {
		return err
	}
	ids := make([]string, 0, len(found))
	for a := range found {
		ids = append(ids, a.project)
	}
	slices.Sort(ids)
	return s.scan(ctx, "read app visitors", count(slices.Compact(ids), "project_id", "platform"), func(row scanner) error {
		var a app
		var visitors uint64
		if err := row.Scan(&a.project, &a.platform, &visitors); err != nil {
			return err
		}
		for _, v := range found[a] {
			if v.platformVisitors = int64(visitors); v.visitors*appShare >= v.platformVisitors {
				out[a] = append(out[a], v)
			}
		}
		return nil
	})
}

// saveAppVersions stores an app's versions that are out, and returns how many of them are new. None is when pug knows no version
// of the last rememberFor to compare them with, as in the first pass over an app. looked is when the caller last looked at it. An
// app that has been looked at after now stays as it is, since that look knew more.
func (s *Service) saveAppVersions(ctx context.Context, a app, versions []appVersion, looked, now time.Time) (int, error) {
	attrs := []any{slog.String("project_id", a.project), slog.String("platform", a.platform)}
	list := func(q *dbread.Queries) ([]dbread.Release, error) {
		return q.ListSeenReleases(ctx, dbread.ListSeenReleasesParams{
			ProjectID: a.project, Kind: string(App), Target: a.platform, SeenSince: postgres.NewTimestamptz(now.Add(-rememberFor)),
		})
	}
	stored, err := list(s.read)
	if err != nil {
		return 0, failed(ctx, "list an app's versions", err, attrs...)
	}
	var unknown []string
	for _, v := range versions {
		if !slices.ContainsFunc(stored, func(r dbread.Release) bool { return r.Version == v.name }) {
			unknown = append(unknown, v.name)
		}
	}
	old := make(map[string]bool)
	if len(unknown) > 0 { // asked before the transaction, which holds the app's lock
		if old, err = s.oldVersions(ctx, a, unknown, now); err != nil {
			return 0, err
		}
	}

	var fresh []appVersion
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		write := s.write.WithTx(tx)
		// The job's pass and a look can be at the same app. The second waits here, and then knows what the first stored.
		if err := write.LockAppReleases(ctx, dbwrite.LockAppReleasesParams{ProjectID: a.project, Platform: a.platform}); err != nil {
			return fmt.Errorf("lock the app: %w", err)
		}
		stored, err := list(s.read.WithTx(tx))
		if err != nil {
			return fmt.Errorf("list its versions: %w", err)
		}
		known := make(map[string]dbread.Release, len(stored))
		after := looked        // when the new versions weren't out yet
		var released time.Time // when pug first saw a version that is no test build
		for _, r := range stored {
			if r.LastSeenTime.Time.After(now) {
				return nil
			}
			known[r.Version] = r
			if r.LastSeenTime.Time.After(after) { // by a pass that stored this app's versions and then failed
				after = r.LastSeenTime.Time
			}
			if released.IsZero() && !isTestBuild(r.Version) {
				released = r.SeenTime.Time
			}
		}
		for _, v := range versions {
			visitors, all := postgres.NewOptionalInt8(v.visitors), postgres.NewOptionalInt8(v.platformVisitors)
			if r, ok := known[v.name]; ok {
				again := dbwrite.SeeReleaseAgainParams{ID: r.ID, LastSeenTime: postgres.NewTimestamptz(now)}
				if now.Before(r.SeenTime.Time.Add(appWindow)) {
					again.VisitorCount, again.PlatformVisitorCount = visitors, all
				}
				if r.AfterTime.Valid && v.adopted(r.SeenTime.Time, released, now) {
					again.AdoptedTime = postgres.NewTimestamptz(now)
				}
				if err := write.SeeReleaseAgain(ctx, again); err != nil {
					return fmt.Errorf("save that a version is still out: %w", err)
				}
				continue
			}
			release := dbwrite.CreateReleaseParams{
				ID: xid.New().String(), ProjectID: a.project, Kind: string(App), Target: a.platform, Version: v.name, Files: []string{},
				SeenTime: postgres.NewTimestamptz(now), LastSeenTime: postgres.NewTimestamptz(now), VisitorCount: visitors, PlatformVisitorCount: all,
			}
			if len(stored) > 0 && !old[v.name] {
				release.AfterTime = postgres.NewTimestamptz(after)
				if v.adopted(now, released, now) {
					release.AdoptedTime = postgres.NewTimestamptz(now)
				}
				fresh = append(fresh, v)
			}
			if err := write.CreateRelease(ctx, release); err != nil {
				return fmt.Errorf("store the version: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, failed(ctx, "store an app's versions", err, attrs...)
	}
	for _, v := range fresh {
		slog.InfoContext(ctx, "a project's app has a new version", append(slices.Clone(attrs), slog.String("version", v.name),
			slog.Int64("visitors", v.visitors), slog.Int64("platform_visitors", v.platformVisitors))...)
	}
	return len(fresh), nil
}

// oldVersions returns those of versions that someone had 30 to 60 days before now. An old version that enough people have
// again is no new one.
func (s *Service) oldVersions(ctx context.Context, a app, versions []string, now time.Time) (map[string]bool, error) {
	version := chq.PropertyExpr(appVersionKey)
	old := make(map[string]bool)
	err := s.scan(ctx, "read an app's old versions", chq.NewQuery().
		Select(version).
		From("events").
		Where(chq.Eq("project_id", a.project), appEvents([]string{a.platform}, now.Add(-2*rememberFor), now.Add(-rememberFor)), chq.In(version, versions)).
		GroupBy(version).
		WithMaxMemoryUsage(readMaxMemory),
		func(row scanner) error {
			var v string
			if err := row.Scan(&v); err != nil {
				return err
			}
			old[v] = true
			return nil
		})
	return old, err
}

// appEvents selects the events of [from, to) on platforms, without bots'.
func appEvents(platforms []string, from, to time.Time) chq.Condition {
	return chq.And(chq.In("platform", platforms), chq.BotFilter(false, ""), chq.Gte("occur_time", from), chq.Lt("occur_time", to))
}
