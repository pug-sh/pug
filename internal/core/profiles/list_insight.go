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

// ListInsight keeps the people whom an insight counts somewhere on its chart: at some steps of a funnel, or at a node of
// the paths at an event. Only insights knows whom that is, so insights.Executor makes it, with FunnelPeople or PathPeople.
type ListInsight struct {
	// Of is "funnel" or "path", for the logs.
	Of string
	// People has a row for each of them: person_id, which is IdentityUserKeyExpr, tries, how many of their tries that is
	// (a UInt64, 1 in an insight that counts people), and try_values, what the first of these go by (an Array(String), empty
	// in one that counts people). It reads identity_union.
	People *chq.Query
	// Settings gives a query the settings that the chart's own runs under, since ClickHouse takes them from the outermost
	// query alone.
	Settings func(*chq.Query) *chq.Query
}

// FunnelSummary is which tries of a listed person a ListInsight is about. Count is at least 1. Values is what the first ones
// they began go by. An insight that counts people has a Count of 1 and no Values.
type FunnelSummary struct {
	Count  int64
	Values []string
}

// InsightCounts is how much a ListInsight comes to. Count is what the chart says, tries or people, and People how many people
// that is. The other three don't overlap and are those of People whom no list has: visitors who haven't accepted tracking,
// crawlers, and people who were deleted and whose events aren't erased yet.
type InsightCounts struct {
	Count, People, Cookieless, Crawlers, Deleted int64
}

// withListInsight narrows personsQuery to the people of f, and selects which of their tries it is about, in FunnelSummary's
// order. persons leaves out the people InsightCounts has as missing.
func withListInsight(q *chq.Query, f ListInsight) *chq.Query {
	return f.Settings(q).
		With("counted_people", f.People).
		From("persons p INNER JOIN counted_people fp ON fp.person_id = p.id").
		Select("toInt64(fp.tries) AS funnel_tries", "fp.try_values AS funnel_try_values")
}

// CountInsight says how much f comes to, whatever filters a list of it has. It counts as deleted whoever a list without
// filters leaves out for no other reason, so that list and the three missing groups always add up to People.
func (s *Service) CountInsight(ctx context.Context, projectID string, f *ListInsight, includeBots bool) (InsightCounts, error) {
	const isCookieless, isCrawler = "startsWith(fp.person_id, '" + cookieless.IDPrefix + "')", "startsWith(fp.person_id, '" + crawlerIDPrefix + "')"
	sql, args, err := f.Settings(withPersons(projectID, includeBots)).
		With("counted_people", f.People).
		Select(
			"toInt64(sum(fp.tries))",
			"toInt64(count())",
			"toInt64(countIf("+isCookieless+"))",
			"toInt64(countIf("+isCrawler+"))",
			"toInt64(countIf(p.id = '' AND NOT "+isCookieless+" AND NOT "+isCrawler+"))",
		).
		From("counted_people fp LEFT ANY JOIN (SELECT id FROM persons WHERE is_deleted = 0) p ON p.id = fp.person_id").
		Build()
	if err == nil && s.limited == nil {
		err = errors.New("profiles: limited reader is nil")
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed building the counts of an insight's people", slogx.Error(err),
			slog.String("insight", f.Of), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return InsightCounts{}, err
	}
	var counts InsightCounts
	err = s.limited.EachRow(ctx, "count the people of a "+f.Of, projectID, sql, args, func(rows driver.Rows) error {
		return rows.Scan(&counts.Count, &counts.People, &counts.Cookieless, &counts.Crawlers, &counts.Deleted)
	})
	return counts, err
}
