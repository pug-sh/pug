package notes

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/releases"
)

// contentIDs are the event properties that name content, such as a film or a
// product, in the order that settles a tie. Pug's SDKs send the fields of their
// typed events in the second spelling, and an app's own events often have the
// first.
var contentIDs = []string{
	"content_id", "contentId", "product_id", "productId", "video_id", "videoId", "audio_id", "audioId", "item_id", "itemId",
}

const (
	// maxContentIDBytes is the longest id that is read. A note names at most
	// maxNameRunes characters, of at most 4 bytes each.
	maxContentIDBytes = 4 * maxNameRunes
	// maxDayContent is the most content that dayContent returns, so that a query
	// that names all of it stays within ClickHouse's limit on a query's text.
	maxDayContent = 200
	// onlyShowsName matches the words of an event kind that showed content, such
	// as banner_impression, but nobody opened it.
	onlyShowsName = `(?i)\b(impressions?|shown|displayed|seen|visible)\b`
)

// onlyShows are the kinds of pug's event catalog that showed content or told of
// it, but nobody opened it.
var onlyShows = []string{"notification_dismissed", "notification_received", "product_list_viewed", "recommendation_viewed"}

// nameProperty returns the property that names what idProperty identifies:
// content_name for content_id, and productName for productId.
func nameProperty(idProperty string) string {
	if kind, ok := strings.CutSuffix(idProperty, "_id"); ok {
		return kind + "_name"
	}
	return strings.TrimSuffix(idProperty, "Id") + "Name"
}

// content is one piece of an app's content, by the property that holds its id.
type content struct{ property, id string }

// opened is what a day's events of one piece of content say: how many visitors
// opened it, and when its first and last event were.
type opened struct {
	content
	visitors    int64
	first, last time.Time
}

// contentProjects returns those of projectIDs that sent an event with one of
// contentIDs since since. It reads no events.
func (r reader) contentProjects(ctx context.Context, projectIDs []string, since time.Time) ([]string, error) {
	query, args, err := chq.NewQuery().
		Select("DISTINCT project_id").
		From("property_keys_event_monthly").
		Where(
			chq.In("project_id", projectIDs),
			chq.Eq("map_type", "custom"),
			chq.RawCond("month >= toYYYYMM(?, 'UTC')", since.UTC()),
			chq.In("key", contentIDs),
			chq.Gte("last_seen", since.UTC()),
		).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the content projects query: %w", err)
	}
	return r.strings(ctx, "content projects", query, args)
}

// appVisitors is dailyVisitors of the projects' apps alone.
func (r reader) appVisitors(ctx context.Context, projectIDs []string, starts []time.Time, end time.Time) (map[string]dailyCounts, error) {
	return r.visitorsByDay(ctx, appEvents, projectIDs, starts, end)
}

// openedInApp holds for an event that opened content in an app. prefix is the
// alias of the events scan and a dot, or "" for a scan without one.
func openedInApp(prefix string) chq.Condition {
	kind := prefix + "kind"
	return chq.And(
		chq.In(prefix+"platform", releases.AppPlatforms),
		chq.RawCond("NOT has(?, "+kind+")", onlyShows),
		chq.RawCond("NOT match("+goals.Words(kind)+", ?)", onlyShowsName),
	)
}

// openings holds every read of the events that opened content in an app, over
// [from, to), but for those that ingest tagged as a bot's.
func openings(from, to time.Time, more ...chq.Condition) []chq.Condition {
	return append([]chq.Condition{
		chq.BotFilter(false, ""),
		openedInApp(""),
		chq.Gte("occur_time", from.UTC()),
		chq.Lt("occur_time", to.UTC()),
	}, more...)
}

// openingOf is how c's visitors arrive: with an event that opened it, which can
// reach a goal itself, since a notification can start a film at once.
func openingOf(c content) arrival {
	return arrival{
		events:  []chq.Condition{openedInApp("e."), chq.Eq(chq.PropertyExprAliased(c.property, "e"), c.id)},
		reaches: true,
	}
}

// dayContent returns the content that at least atLeast visitors opened in the
// project's apps over [day, until), the most visitors first. All of it has its
// id in one property, the one that the most visitors sent: an app can send a
// film's id in content_id and in video_id too, and each would be a film.
func (r reader) dayContent(ctx context.Context, projectID string, day, until time.Time, atLeast int64) ([]opened, error) {
	ids := chq.NewQuery().
		Select("distinct_id", "occur_time").
		SelectExpr("arrayJoin(arrayIntersect(mapKeys(custom_properties), ?)) AS property", contentIDs).
		// As chq.PropertyExpr reads a property, which takes no column for its name.
		Select("ifNull(CAST(custom_properties[property] AS Nullable(String)), '') AS id").
		From("events").
		Where(openings(day, until, chq.Eq("project_id", projectID))...)
	// A row for each content, and one with no id for each property, which is before
	// those of its content: it has at least as many visitors.
	query, args, err := chq.NewQuery().
		With("ids", ids).
		Select("property", "id", "uniqExact(distinct_id) AS visitors", "min(occur_time)", "max(occur_time)").
		From("ids").
		Where(chq.Neq("id", ""), chq.RawCond("length(id) <= ?", maxContentIDBytes)).
		GroupBy("GROUPING SETS ((property, id), (property))").
		HavingExpr("visitors >= ?", atLeast).
		OrderBy("visitors DESC", "id").
		LimitBy(maxDayContent+1, "property"). // the content's rows, and the one with no id
		WithMaxMemoryUsage(readMaxMemory).
		WithSpillThreshold(readSpillThreshold).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the day's content query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read a day's content: %w", err)
	}
	defer rows.Close()
	var (
		out []opened
		top opened // the property that the most visitors sent
	)
	for rows.Next() {
		var (
			o        opened
			visitors uint64
		)
		if err := rows.Scan(&o.property, &o.id, &visitors, &o.first, &o.last); err != nil {
			return nil, fmt.Errorf("scan a day's content: %w", err)
		}
		switch o.visitors = int64(visitors); {
		case o.id != "":
			out = append(out, o)
		case o.visitors > top.visitors,
			o.visitors == top.visitors && slices.Index(contentIDs, o.property) < slices.Index(contentIDs, top.property):
			top = o
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read a day's content: %w", err)
	}
	return slices.DeleteFunc(out, func(o opened) bool { return o.property != top.property }), nil
}

// openedBefore returns those of ids, in property, that an event of [from, before)
// opened. It counts an event only if it had arrived by before: one that arrived
// later is a wrong clock's or an import's. It stops once it has found them all,
// so only an id nobody opened costs a read of the whole time.
func (r reader) openedBefore(ctx context.Context, projectID, property string, ids []string, from, before time.Time) (map[string]bool, error) {
	query, args, err := chq.NewQuery().
		Select("DISTINCT " + chq.PropertyExpr(property) + " AS id").
		From("events").
		Where(openings(from, before, chq.Eq("project_id", projectID), chq.Lt("insert_time", before.UTC()), chq.In("id", ids))...).
		Limit(int64(len(ids))).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the older content query: %w", err)
	}
	known, err := r.strings(ctx, "older content", query, args)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(known))
	for _, id := range known {
		out[id] = true
	}
	return out, nil
}

// otherLaunches counts the content besides c, with an id in c's property, that at
// least contentMinVisitors opened over [day, until) and that is new: no event of
// [from, before) opened it, by the events that openedBefore counts.
func (r reader) otherLaunches(ctx context.Context, projectID string, c content, day, until, from, before time.Time) (int64, error) {
	project, id := chq.Eq("project_id", projectID), chq.PropertyExpr(c.property)
	busy := chq.NewQuery().
		Select(id+" AS id").
		From("events").
		Where(openings(day, until, project, chq.Neq("id", ""), chq.Neq("id", c.id), chq.RawCond("length(id) <= ?", maxContentIDBytes))...).
		GroupBy("id").
		HavingExpr("uniqExact(distinct_id) >= ?", contentMinVisitors)
	known := chq.NewQuery().
		Select("DISTINCT " + id + " AS id").
		From("events").
		Where(openings(from, before, project, chq.Lt("insert_time", before.UTC()), chq.RawCond("id IN (SELECT id FROM busy)"))...)
	query, args, err := chq.NewQuery().
		With("busy", busy).
		With("known", known).
		Select("count()").
		From("busy").
		Where(chq.RawCond("id NOT IN (SELECT id FROM known)")).
		WithMaxMemoryUsage(readMaxMemory).
		WithSpillThreshold(readSpillThreshold).
		Build()
	if err != nil {
		return 0, fmt.Errorf("build the other launches query: %w", err)
	}
	var others uint64
	if err := r.ch.QueryRow(ctx, query, args...).Scan(&others); err != nil {
		return 0, fmt.Errorf("read the other launches: %w", err)
	}
	return int64(others), nil
}

// sentIDs reports whether at least atLeast visitors opened content with an id in
// property over [day, end). It counts the events that arrived within a day of
// end: a later one is a wrong clock's or an import's, and doesn't show that the
// app sent ids by then. It stops once it has found that many.
func (r reader) sentIDs(ctx context.Context, projectID, property string, day, end time.Time, atLeast int64) (bool, error) {
	visitors := chq.NewQuery().
		Select("DISTINCT distinct_id").
		From("events").
		Where(openings(day, end, chq.Eq("project_id", projectID), chq.Lt("insert_time", end.Add(24*time.Hour).UTC()),
			chq.Neq(chq.PropertyExpr(property), ""))...).
		Limit(atLeast)
	query, args, err := chq.NewQuery().
		With("visitors", visitors).
		Select("count()").
		From("visitors").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return false, fmt.Errorf("build the earlier ids query: %w", err)
	}
	var found uint64
	if err := r.ch.QueryRow(ctx, query, args...).Scan(&found); err != nil {
		return false, fmt.Errorf("read whether an app sent ids: %w", err)
	}
	return int64(found) >= atLeast, nil
}

// firstOpened returns when c was first opened over [from, to), by the first event
// that arrived within an hour of its own date. A phone's clock can be wrong, so
// one that arrived later counts only when none came in time. It is zero when
// nobody opened c.
func (r reader) firstOpened(ctx context.Context, projectID string, c content, from, to time.Time) (time.Time, error) {
	query, args, err := chq.NewQuery().
		Select("occur_time").
		From("events").
		Where(openings(from, to, chq.Eq("project_id", projectID), chq.Eq(chq.PropertyExpr(c.property), c.id))...).
		OrderBy("insert_time >= occur_time + toIntervalHour(1)", "occur_time").
		Limit(1).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return time.Time{}, fmt.Errorf("build the first opening query: %w", err)
	}
	var first time.Time
	if _, err := r.top(ctx, query, args, &first); err != nil {
		return time.Time{}, fmt.Errorf("read content's first opening: %w", err)
	}
	return first, nil
}

// contentName returns c's name, CleanValue's: the one that the most of those who
// opened it over [day, until) sent, the first in order on a tie. It is "" when
// fewer than valueMinVisitors sent that one.
func (r reader) contentName(ctx context.Context, projectID string, c content, day, until time.Time) (string, error) {
	query, args, err := chq.NewQuery().
		Select(chq.PropertyExpr(nameProperty(c.property))+" AS name", "uniqExact(distinct_id) AS visitors").
		From("events").
		Where(openings(day, until, chq.Eq("project_id", projectID), chq.Eq(chq.PropertyExpr(c.property), c.id), chq.Neq("name", ""))...).
		GroupBy("name").
		HavingExpr("visitors >= ?", valueMinVisitors).
		OrderBy("visitors DESC", "name").
		Limit(1).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return "", fmt.Errorf("build the content name query: %w", err)
	}
	var (
		name     string
		visitors uint64
	)
	if _, err := r.top(ctx, query, args, &name, &visitors); err != nil {
		return "", fmt.Errorf("read content's name: %w", err)
	}
	return CleanValue(name), nil
}

// strings runs a query of one column of text, and returns its rows.
func (r reader) strings(ctx context.Context, what, query string, args []any) ([]string, error) {
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("scan %s: %w", what, err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	return out, nil
}
