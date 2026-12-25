package releases

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/pug-sh/pug/internal/attribution"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
)

const (
	// A project's sites are the maxSites with the most visitors in the last siteWindow, each with siteVisitors at least.
	siteWindow   = 7 * 24 * time.Hour
	siteVisitors = 15
	maxSites     = 5
	// readProjects is how many projects one read of ClickHouse covers, and readMaxMemory what it may use.
	readProjects  = 1000
	readMaxMemory = 2 << 30
)

// site is a host that one or more projects have visitors on.
type site struct {
	host     string   // as attribution.BareHost gives it
	name     string   // the busier of its two names: host, or host with a www. before it
	projects []string // the one with the most visitors there first
}

// busiestSites returns projectIDs' sites, by host. A site has two names, and as many visitors as the busier one. Events
// can name any host, so one that can't be on the public web is left out.
func (s *Service) busiestSites(ctx context.Context, projectIDs []string, now time.Time) ([]site, error) {
	type hostRow struct {
		project, host string
		visitors      uint64
	}
	var rows []hostRow
	for ids := range slices.Chunk(projectIDs, readProjects) {
		if err := s.scan(ctx, "read hostnames", chq.NewQuery().
			Select("project_id", "dim_value", "uniqMerge(uniq_state) AS visitors").
			From(rollup30m.Table).
			Where(
				chq.In("project_id", ids),
				chq.Eq("kind", "page_view"),
				chq.Eq("dim_name", attribution.PropHostname),
				chq.BotFilter(false, ""),
				chq.Gte("bucket", now.Add(-siteWindow).UTC()),
				chq.Lt("bucket", now.UTC()),
			).
			GroupBy("project_id", "dim_value").
			HavingExpr("visitors >= ?", siteVisitors).
			WithMaxMemoryUsage(readMaxMemory).
			WithSpillThreshold(readMaxMemory/2),
			func(row scanner) error {
				var r hostRow
				if err := row.Scan(&r.project, &r.host, &r.visitors); err != nil {
					return err
				}
				rows = append(rows, r)
				return nil
			}); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(rows, func(a, b hostRow) int {
		return cmp.Or(cmp.Compare(b.visitors, a.visitors), cmp.Compare(a.project, b.project), cmp.Compare(a.host, b.host))
	})

	var out []site
	at := make(map[string]int)     // where a host is in out
	perProject := map[string]int{} // how many sites a project has
	for _, r := range rows {
		host := attribution.BareHost(r.host)
		if strings.Contains(host, ":") || !attribution.ValidHostname(host) || siteOf(host) == "" {
			continue
		}
		i, ok := at[host]
		if ok && slices.Contains(out[i].projects, r.project) || perProject[r.project] == maxSites {
			continue // the quieter of a site's two names, or one site too many
		}
		perProject[r.project]++
		if ok {
			out[i].projects = append(out[i].projects, r.project)
			continue
		}
		name := host
		if strings.HasPrefix(strings.ToLower(r.host), "www.") {
			name = "www." + host
		}
		at[host] = len(out)
		out = append(out, site{host: host, name: name, projects: []string{r.project}})
	}
	slices.SortFunc(out, func(a, b site) int { return cmp.Compare(a.host, b.host) })
	return out, nil
}
