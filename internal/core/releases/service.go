// Package releases notices when a new version of a project's website or app goes out (docs/architecture/releases.md). It is
// the one writer of release_sites and releases, and everything outside it reads them through List.
package releases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// Kind is what a version is of.
type Kind string

const (
	Website Kind = "website"
	App     Kind = "app"
)

// rememberFor is how long a version counts after it was last seen. One that comes back later is new again.
const rememberFor = 30 * 24 * time.Hour

// Release is a new version of one of a project's websites or apps.
type Release struct {
	Kind Kind
	// Target is the website's hostname, as attribution.BareHost gives it, or the app's $platform.
	Target string
	// Version is the app's $appVersion. A website's versions have no name.
	Version string
	// The version went out between After, the last time pug looked and it wasn't out, and Seen, when pug first saw it. An app's
	// is out once a tenth of its platform's people have it.
	After, Seen time.Time
	// Adopted is when a third of its platform's people first had an app's version (docs/architecture/releases.md, "The
	// versions that get a note"), and zero for one that hasn't got that far.
	Adopted time.Time
	// Visitors had an app's version, of its platform's PlatformVisitors, in the 24 hours before the last pass of its first
	// day that found it out. Both are 0 for a website.
	Visitors, PlatformVisitors int64
}

// NoteKey returns the group key of the chart note about r (docs/architecture/notes-pass.md, "New versions"). The versions of a
// website on one day in loc share a note, and so does an app's version on every platform it reaches within 28 days.
func (r Release) NoteKey(loc *time.Location) string {
	if r.Kind == Website {
		return "website:" + r.Target + ":" + r.Seen.In(loc).Format(time.DateOnly)
	}
	return "app:" + r.Version
}

// NoteKeys returns every key that a note about r can have. A website's has the day in the zone the project had when pug wrote
// the note, and that can have changed since. No zone's date is more than a day from UTC's.
func (r Release) NoteKeys() []string {
	if r.Kind == App {
		return []string{r.NoteKey(time.UTC)}
	}
	seen := r.Seen
	keys := make([]string, 0, 3)
	for _, shift := range []time.Duration{-24 * time.Hour, 0, 24 * time.Hour} {
		r.Seen = seen.Add(shift)
		keys = append(keys, r.NoteKey(time.UTC))
	}
	return keys
}

// Service looks for new versions, and lists the ones it found.
type Service struct {
	ch    *chdb.Conn
	pg    *pgxpool.Pool
	read  *dbread.Queries
	write *dbwrite.Queries
	web   *siteClient
}

func NewService(ch *chdb.Conn, pg *pgxpool.Pool) *Service {
	return &Service{ch: ch, pg: pg, read: dbread.New(pg), write: dbwrite.New(pg), web: newSiteClient(guardedClient())}
}

// List returns the new versions of projectIDs first seen in [from, to), by project, the earliest first.
func (s *Service) List(ctx context.Context, projectIDs []string, from, to time.Time) (map[string][]Release, error) {
	rows, err := s.read.ListNewReleases(ctx, dbread.ListNewReleasesParams{
		ProjectIds: projectIDs, FromTime: postgres.NewTimestamptz(from), ToTime: postgres.NewTimestamptz(to),
	})
	if err != nil {
		return nil, failed(ctx, "list new versions", err)
	}
	out := make(map[string][]Release)
	for _, r := range rows {
		v := Release{
			Kind: Kind(r.Kind), Target: r.Target, After: r.AfterTime.Time, Seen: r.SeenTime.Time, Adopted: r.AdoptedTime.Time,
			Visitors: r.VisitorCount.Int64, PlatformVisitors: r.PlatformVisitorCount.Int64,
		}
		if v.Kind == App {
			v.Version = r.Version
		}
		out[r.ProjectID] = append(out[r.ProjectID], v)
	}
	return out, nil
}

// Result counts what a pass did, for its log.
type Result struct {
	// Sites is how many sites are busy enough to be read. Of those the pass asked, Read answered with a page that names
	// files of the site's own, and the others are in TurnedAway, Unreachable and NoFiles.
	Sites, Read, TurnedAway, Unreachable, NoFiles int
	// Looked is how many times the pass looked for a project's key on a site, and KeysFound how many times it was there.
	Looked, KeysFound int
	// The new versions, one for each project.
	WebsiteVersions, AppVersions int
}

func (r *Result) add(o Result) {
	r.Sites += o.Sites
	r.Read += o.Read
	r.TurnedAway += o.TurnedAway
	r.Unreachable += o.Unreachable
	r.NoFiles += o.NoFiles
	r.Looked += o.Looked
	r.KeysFound += o.KeysFound
	r.WebsiteVersions += o.WebsiteVersions
	r.AppVersions += o.AppVersions
}

// liveProjects returns the ids of the projects that aren't deleted.
func (s *Service) liveProjects(ctx context.Context) ([]string, error) {
	rows, err := s.read.ListLiveProjects(ctx)
	if err != nil {
		return nil, failed(ctx, "list projects", err)
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return ids, nil
}

// fewestUnreachable is how many sites a pass has to ask before none answering says that pug can't reach the web.
const fewestUnreachable = 5

// Pass looks for new versions of the live projects' apps and websites, neither of which stops the other when it fails. The apps
// go first, since slow sites can use up the pass's time.
func (s *Service) Pass(ctx context.Context, now time.Time) (Result, error) {
	res, appsErr := s.apps(ctx, now)
	web, websitesErr := s.websites(ctx, now)
	res.add(web)
	if asked := res.Read + res.TurnedAway + res.Unreachable + res.NoFiles; asked >= fewestUnreachable && asked == res.Unreachable {
		websitesErr = errors.Join(websitesErr, failed(ctx, "read websites", fmt.Errorf("none of the %d sites asked answered", asked)))
	}
	err := errors.Join(appsErr, websitesErr)
	slog.InfoContext(ctx, "releases pass", slog.Int("sites", res.Sites), slog.Int("read", res.Read), slog.Int("turned_away", res.TurnedAway),
		slog.Int("unreachable", res.Unreachable), slog.Int("no_files", res.NoFiles), slog.Int("looked", res.Looked), slog.Int("keys_found", res.KeysFound),
		slog.Int("website_versions", res.WebsiteVersions), slog.Int("app_versions", res.AppVersions), slog.Bool("failed", err != nil))
	return res, err
}

type scanner interface{ Scan(dest ...any) error }

// scan runs q, a read of ClickHouse named op in errors, and hands each row to each.
func (s *Service) scan(ctx context.Context, op string, q *chq.Query, each func(scanner) error) error {
	query, args, err := q.Build()
	if err != nil {
		return failed(ctx, op, err)
	}
	rows, err := s.ch.Query(ctx, query, args...)
	if err != nil {
		return queryFailed(ctx, op, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := each(rows); err != nil {
			return failed(ctx, op, err)
		}
	}
	if err := rows.Err(); err != nil {
		return queryFailed(ctx, op, err)
	}
	return nil
}

// failed wraps a step's error, then logs and records it.
func failed(ctx context.Context, op string, err error, attrs ...any) error {
	err = fmt.Errorf("releases: %s: %w", op, err)
	slog.ErrorContext(ctx, "releases step failed", append(attrs, slogx.Error(err))...)
	telemetry.RecordError(ctx, err)
	return err
}

// queryFailed is failed for a query of ClickHouse, whose own span has the error.
func queryFailed(ctx context.Context, op string, err error) error {
	err = fmt.Errorf("releases: %s: %w", op, err)
	slog.ErrorContext(ctx, "releases step failed", slogx.Error(err)) // puglint:exempt (recorded on the query's span)
	return err
}
