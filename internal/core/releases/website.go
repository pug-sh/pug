package releases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"
	"golang.org/x/sync/errgroup"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

const (
	// passEvery is how often a pass runs, and so how often a site is read. The CronJob's schedule and the scheduler's
	// table (internal/app/scheduler/jobs.go) must match it.
	passEvery = 15 * time.Minute
	// lookEvery is how often pug looks on a site for one of a project's keys. One with a key is read for readFor after the
	// look that found it, so that the version that takes the key away is still noticed.
	lookEvery = 7 * 24 * time.Hour
	readFor   = 14 * 24 * time.Hour
	// awayFor is how long a site that turned PugBot away is left alone.
	awayFor = 24 * time.Hour
	// sitesAtOnce is how many sites are asked at the same time, each for one thing after another.
	sitesAtOnce = 4
)

// publicKey is one of a project's public keys.
type publicKey struct{ id, token string }

// projectSite is a site as one project has it.
type projectSite struct {
	project string
	keys    []publicKey
	looked  time.Time // the last look for one of them, zero before the first
	found   time.Time // the last look that found one, zero before there is one
	key     string    // the id of the key that look found
	read    time.Time // the last read of the page, once the key was found, zero before the first
	version string    // the digest of the files that read named
	away    time.Time // the last time the site turned PugBot away, asked for any project, zero if it never did
}

func (p projectSite) lookDue(now time.Time) bool { return !now.Before(p.looked.Add(lookEvery)) }

// hasKey reports whether the site counts as the project's own, so that its versions are the project's.
func (p projectSite) hasKey(now time.Time) bool { return now.Before(p.found.Add(readFor)) }

// websites asks the live projects' busiest sites for their front pages and stores the versions it finds. A site it can't
// read is no failure: the log counts those.
func (s *Service) websites(ctx context.Context, now time.Time) (Result, error) {
	query, args, err := rollup30m.BuiltQuery().Build()
	if err != nil {
		return Result{}, failed(ctx, "build the 30-minute rollup's lookup", err)
	}
	var built uint64
	if err := s.ch.QueryRow(ctx, query, args...).Scan(&built); err != nil {
		return Result{}, failed(ctx, "look up the 30-minute rollup", err)
	}
	if built == 0 {
		slog.WarnContext(ctx, "the 30-minute rollup is not built, so no site is read until pug migrate builds it, or pug clickhouse rebuild-rollup --truncate after a rebuild that was cut short")
		return Result{}, nil
	}
	ids, err := s.liveProjects(ctx)
	if err != nil {
		return Result{}, err
	}
	sites, err := s.busiestSites(ctx, ids, now)
	if err != nil {
		return Result{}, err
	}
	projects, err := s.projectSites(ctx, sites)
	if err != nil {
		return Result{}, err
	}

	// A pass that is cut short leaves out the sites it didn't get to, so each pass starts at another one.
	if len(sites) > 0 {
		first := int(now.Unix()/int64(passEvery/time.Second)) % len(sites)
		sites = slices.Concat(sites[first:], sites[:first])
	}
	results, errs := make([]Result, len(sites)), make([]error, len(sites))
	var visits errgroup.Group
	visits.SetLimit(sitesAtOnce)
	for i, st := range sites {
		visits.Go(func() error {
			results[i], errs[i] = s.visit(ctx, st, projects[st.host], now)
			return nil
		})
	}
	_ = visits.Wait()
	total := Result{Sites: len(sites)}
	for _, r := range results {
		total.add(r)
	}
	if err := ctx.Err(); err != nil {
		errs = append(errs, failed(ctx, "read every site", fmt.Errorf("the pass ran out of time: %w", err)))
	}
	return total, errors.Join(errs...)
}

// projectSites returns what is stored of each site, by host, for the projects that have it. A project without a public key
// is left out, since there is nothing to look for on its sites. A site whose key was deleted counts as one pug never looked
// at, so the next look, which is due at once, says whether another of the project's keys is there.
func (s *Service) projectSites(ctx context.Context, sites []site) (map[string][]projectSite, error) {
	var ids []string
	for _, st := range sites {
		ids = append(ids, st.projects...)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	keyRows, err := s.read.ListPublicApiKeys(ctx, ids)
	if err != nil {
		return nil, failed(ctx, "list the projects' keys", err)
	}
	keys := make(map[string][]publicKey)
	for _, r := range keyRows {
		keys[r.ProjectID] = append(keys[r.ProjectID], publicKey{id: r.ID, token: r.Token})
	}
	hosts := make([]string, len(sites))
	for i, st := range sites {
		hosts[i] = st.host
	}
	rows, err := s.read.ListReleaseSites(ctx, hosts)
	if err != nil {
		return nil, failed(ctx, "list the projects' sites", err)
	}
	type key struct{ project, host string }
	stored, away := make(map[key]dbread.ReleaseSite, len(rows)), make(map[string]time.Time)
	for _, r := range rows {
		stored[key{r.ProjectID, r.Hostname}] = r
		if at := r.TurnedAwayTime.Time; at.After(away[r.Hostname]) {
			away[r.Hostname] = at
		}
	}
	out := make(map[string][]projectSite, len(sites))
	for _, st := range sites {
		for _, project := range st.projects {
			if len(keys[project]) == 0 {
				continue
			}
			// The zero row, of a site that is new here, has zero times.
			r := stored[key{project, st.host}]
			p := projectSite{
				project: project, keys: keys[project], looked: r.LookTime.Time, found: r.KeyFoundTime.Time, key: r.FoundKeyID.String,
				read: r.ReadTime.Time, version: r.ReadVersion, away: away[st.host],
			}
			if p.key != "" && !slices.ContainsFunc(p.keys, func(k publicKey) bool { return k.id == p.key }) {
				p.looked, p.found, p.key = time.Time{}, time.Time{}, ""
			}
			out[st.host] = append(out[st.host], p)
		}
	}
	return out, nil
}

// visit asks a site for its page once for all of its projects, if one of them needs it, and stores what that says.
func (s *Service) visit(ctx context.Context, st site, projects []projectSite, now time.Time) (Result, error) {
	// A site that turned PugBot away is left alone for all of its projects, and a look that is due then waits.
	projects = slices.DeleteFunc(slices.Clone(projects), func(p projectSite) bool {
		return now.Before(p.away.Add(awayFor)) || !p.lookDue(now) && !p.hasKey(now)
	})
	if len(projects) == 0 {
		return Result{}, nil
	}
	looks := make(map[string][]publicKey)
	for _, p := range projects {
		if p.lookDue(now) {
			looks[p.project] = p.keys
		}
	}
	page, got, found := s.web.visit(ctx, st.name, looks)
	if ctx.Err() != nil {
		return Result{}, nil // The pass ran out of time, which says nothing about the site.
	}

	var res Result
	switch got {
	case outcomeRead:
		res.Read, res.Looked, res.KeysFound = 1, len(looks), len(found)
	case outcomeTurnedAway:
		res.TurnedAway = 1
	case outcomeUnreachable:
		res.Unreachable = 1
	case outcomeNoFiles:
		res.NoFiles = 1
	}
	files := fileDigests(page.files)
	var fresh []string // the projects for which this is a new version
	err := pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		read, write := s.read.WithTx(tx), s.write.WithTx(tx)
		for _, p := range projects {
			switch {
			case got == outcomeRead:
				if p.lookDue(now) {
					p.looked = now
				}
				if key, ok := found[p.project]; ok {
					p.found, p.key = now, key
				}
				if p.hasKey(now) {
					isNew, err := saveVersion(ctx, read, write, p, st.host, files, now)
					if err != nil {
						return err
					}
					if isNew {
						fresh = append(fresh, p.project)
					}
					p.read, p.version = now, digest(files...)
				}
			case !p.hasKey(now):
				p.looked = now
			case got != outcomeTurnedAway:
				continue // Its next read is soon, and a look that is due waits for it.
			}
			if got == outcomeTurnedAway {
				p.away = now
			}
			if err := write.SaveReleaseSite(ctx, dbwrite.SaveReleaseSiteParams{
				ProjectID: p.project, Hostname: st.host, LookTime: postgres.NewTimestamptz(p.looked),
				KeyFoundTime: postgres.NewOptionalTimestamptz(p.found), FoundKeyID: postgres.NewOptionalText(p.key),
				ReadTime: postgres.NewOptionalTimestamptz(p.read), ReadVersion: p.version, TurnedAwayTime: postgres.NewOptionalTimestamptz(p.away),
			}); err != nil {
				return fmt.Errorf("save the site: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return res, failed(ctx, "store what a site's page says", err, slog.String("site", siteName(st.host)))
	}
	res.WebsiteVersions = len(fresh)
	for _, project := range fresh {
		slog.InfoContext(ctx, "a project's site has a new version", slog.String("project_id", project), slog.String("site", siteName(st.host)), slog.Int("files", len(files)))
	}
	return res, nil
}

// saveVersion stores the version of p's site that names files, once the read before this one found the same: a deploy can be
// caught halfway, and some sites make up a name for each request. It reports whether the version is new: the site named one
// of its files in no version of the last rememberFor, and there is one to compare it with.
func saveVersion(ctx context.Context, read *dbread.Queries, write *dbwrite.Queries, p projectSite, host string, files []string, now time.Time) (bool, error) {
	version := digest(files...)
	stored, err := read.ListSeenReleases(ctx, dbread.ListSeenReleasesParams{
		ProjectID: p.project, Kind: string(Website), Target: host, SeenSince: postgres.NewTimestamptz(now.Add(-rememberFor)),
	})
	if err != nil {
		return false, fmt.Errorf("list the site's versions: %w", err)
	}
	known := make(map[string]bool)
	var last time.Time // when the site was last seen with a version pug knows
	for _, v := range stored {
		if v.Version == version {
			if err := write.SeeReleaseAgain(ctx, dbwrite.SeeReleaseAgainParams{ID: v.ID, LastSeenTime: postgres.NewTimestamptz(now)}); err != nil {
				return false, fmt.Errorf("save that a version is still out: %w", err)
			}
			return false, nil
		}
		for _, file := range v.Files {
			known[file] = true
		}
		if v.LastSeenTime.Time.After(last) {
			last = v.LastSeenTime.Time
		}
	}
	if p.version != version {
		return false, nil
	}
	isNew := len(stored) > 0 && slices.ContainsFunc(files, func(file string) bool { return !known[file] })
	if !isNew {
		last = time.Time{}
	}
	if err := write.CreateRelease(ctx, dbwrite.CreateReleaseParams{
		ID: xid.New().String(), ProjectID: p.project, Kind: string(Website), Target: host, Version: version, Files: files,
		AfterTime: postgres.NewOptionalTimestamptz(last), SeenTime: postgres.NewTimestamptz(p.read), LastSeenTime: postgres.NewTimestamptz(now),
	}); err != nil {
		return false, fmt.Errorf("store the version: %w", err)
	}
	return isNew, nil
}

// siteName names a site in logs, which hold no customer's hostname: the first 12 hex digits of its sha256.
func siteName(host string) string { return digest(host)[:12] }
