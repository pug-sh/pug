package profiles

import (
	"context"
	"errors"
	"log/slog"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/cookieless"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// ListFunnel keeps the people whom a funnel counts at some of its steps. Only insights knows whom that is, so
// insights.Executor.FunnelPeople makes it.
type ListFunnel struct {
	// People has a row for each of them: person_id, which is IdentityUserKeyExpr, tries, how many of their tries that is
	// (a UInt64, 1 in a funnel that counts people), and try_values, what the first of these go by (an Array(String), empty
	// in a funnel that counts people). It reads identity_union.
	People *chq.Query
	// SpillAt is how many bytes a grouping or a sort may take before it goes on on disk, as in the funnel's own query.
	SpillAt int
}

// FunnelSummary is which tries of a listed person a ListFunnel is about. Count is at least 1. Values is what the first ones
// they began go by. A funnel that counts people has a Count of 1 and no Values.
type FunnelSummary struct {
	Count  int64
	Values []string
}

// FunnelCounts is how much a ListFunnel comes to. Count is what the funnel says, tries or people, and People how many people
// that is. The other three don't overlap and are those of People whom no list has: visitors who haven't accepted tracking,
// crawlers, and people who were deleted and whose events aren't erased yet.
type FunnelCounts struct {
	Count, People, Cookieless, Crawlers, Deleted int64
}

// withListFunnel narrows personsQuery to the people of f, and selects which of their tries it is about, in FunnelSummary's
// order. persons leaves out the people FunnelCounts has as missing.
func withListFunnel(q *chq.Query, f ListFunnel) *chq.Query {
	return q.
		With("funnel_people", f.People).
		From("persons p INNER JOIN funnel_people fp ON fp.person_id = p.id").
		Select("toInt64(fp.tries) AS funnel_tries", "fp.try_values AS funnel_try_values").
		// As in withListEvent.
		WithJoinDefaults().
		WithSpillThreshold(f.SpillAt)
}

// CountFunnel says how much f comes to, whatever filters a list of it has. It counts as deleted whoever a list without
// filters leaves out for no other reason, so that list and the three missing groups always add up to People.
func (s *Service) CountFunnel(ctx context.Context, projectID string, f *ListFunnel, includeBots bool) (FunnelCounts, error) {
	const isCookieless, isCrawler = "startsWith(fp.person_id, '" + cookieless.IDPrefix + "')", "startsWith(fp.person_id, '" + crawlerIDPrefix + "')"
	sql, args, err := withPersons(projectID, includeBots).
		With("funnel_people", f.People).
		Select(
			"toInt64(sum(fp.tries))",
			"toInt64(count())",
			"toInt64(countIf("+isCookieless+"))",
			"toInt64(countIf("+isCrawler+"))",
			"toInt64(countIf(p.id = '' AND NOT "+isCookieless+" AND NOT "+isCrawler+"))",
		).
		From("funnel_people fp LEFT ANY JOIN (SELECT id FROM persons WHERE is_deleted = 0) p ON p.id = fp.person_id").
		WithJoinDefaults().
		WithSpillThreshold(f.SpillAt).
		Build()
	if err == nil && s.limited == nil {
		err = errors.New("profiles: limited reader is nil")
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed building the counts of a funnel's people", slogx.Error(err), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return FunnelCounts{}, err
	}
	var counts FunnelCounts
	err = s.limited.EachRow(ctx, "count a funnel's people", projectID, sql, args, func(rows driver.Rows) error {
		return rows.Scan(&counts.Count, &counts.People, &counts.Cookieless, &counts.Crawlers, &counts.Deleted)
	})
	return counts, err
}
