package rolluprepair

import (
	"context"
	"errors"
	"iter"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
)

const (
	// maxGroups and maxEvents limit what one statement corrects.
	maxGroups = 1000
	maxEvents = 2_000_000
	// settle is how old a value's newest event must be. An insert reaches events before the rollups, and one that is under way
	// would look like a lost event. The rollup's build waits as long.
	settle = 2 * time.Minute
	// sameIDRunning is ClickHouse's code for a query id that is in use.
	sameIDRunning = 216
)

// ErrRunning is Correct's when another correction of the rollup is running.
var ErrRunning = errors.New("another correction of this rollup is running")

// Correct makes the rollup count what events holds in groups. It compares each value again, so it writes nothing for one that is
// right by now. A value that got an event in the last two minutes stays as it is, for a later repair.
func (r *Repairer) Correct(ctx context.Context, in Rollup, groups []Group) error {
	if len(groups) == 0 {
		return nil
	}
	// Two corrections at once would both write the same difference. By a fixed id ClickHouse refuses the second, also when the first
	// one's client is gone.
	var database string
	if err := r.ch.QueryRow(ctx, "SELECT currentDatabase()").Scan(&database); err != nil {
		return failed(ctx, "ask for the database's name", err)
	}
	ctx, err := r.gently(ctx, clickhouse.WithQueryID("repair of "+in.Table+" in "+database))
	if err != nil {
		return err
	}
	first := true
	for portion := range portions(groups) {
		query, args, err := correctQuery(in, portion)
		if err != nil {
			return failed(ctx, "build the correction of "+in.Table, err)
		}
		if err := r.correct(ctx, query, args, first); errors.Is(err, ErrRunning) {
			return err
		} else if err != nil {
			return failed(ctx, "correct "+in.Table, err)
		}
		first = false
	}
	return nil
}

// correct runs one statement. ClickHouse can take a moment to forget the one before it, which has the same id.
func (r *Repairer) correct(ctx context.Context, query string, args []any, first bool) error {
	for try := 1; ; try++ {
		err := r.ch.Exec(ctx, query, args...)
		if ex, ok := errors.AsType[*clickhouse.Exception](err); !ok || ex.Code != sameIDRunning {
			return err
		}
		if first || try == 50 {
			return ErrRunning
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// portions splits groups into what one statement corrects each.
func portions(groups []Group) iter.Seq[[]Group] {
	return func(yield func([]Group) bool) {
		for len(groups) > 0 {
			n, events := 0, int64(0)
			for n < min(len(groups), maxGroups) && (n == 0 || events < maxEvents) {
				events += max(groups[n].Stored, groups[n].Counted)
				n++
			}
			if !yield(groups[:n]) {
				return
			}
			groups = groups[n:]
		}
	}
}

// correctQuery counts each value of groups again and inserts what the rollup is off by. A visitor that it misses comes along. One
// too many, from a copy that said another country, can't be taken out of a uniq state.
func correctQuery(in Rollup, groups []Group) (string, []any, error) {
	const nobody = "arrayReduce('uniqState', emptyArrayString())"
	names := make([]clickhouse.GroupSet, len(groups))
	for i, g := range groups {
		names[i] = clickhouse.GroupSet{Value: []any{g.ProjectID, g.Kind, g.Start.Format(in.layout)}}
	}
	first, last := span(groups)
	rows, events := in.between(first, last.Add(in.step))
	keys := []string{"project_id", "start", "kind", "dim_name", "dim_value", "cookieless", "bot"}
	// The rollup comes first here too, as in findQuery.
	query, args, err := chq.NewQuery().
		WithUnion("sides", chq.UnionAll(
			chq.NewQuery().
				Select("project_id", in.start+" AS start", "kind", "dim_name", "dim_value", "cookieless", "bot", // puglint:exempt (names has the projects)
					"toInt64(0) AS s", "sum("+net+") AS c", nobody+" AS people", "uniqMergeState(uniq_state) AS seen", "toDateTime64(0, 3) AS newest").
				From(in.Table).
				Where(rows, chq.RawCond("(project_id, kind, "+in.start+") IN (?)", names)).
				GroupBy(keys...),
			chq.NewQuery().
				Select("project_id", in.of+" AS start", "kind", "dim.1 AS dim_name", "dim.2 AS dim_value", // puglint:exempt (names has the projects)
					"toUInt8(startsWith(distinct_id, 'cookieless-')) AS cookieless", "toUInt8(bot) AS bot",
					"toInt64(count()) AS s", "toInt64(0) AS c", "uniqState(distinct_id) AS people", nobody+" AS seen", "max(insert_time) AS newest").
				From("events FINAL ARRAY JOIN "+rollup30m.DimTuples()+" AS dim").
				Where(events, chq.RawCond("(project_id, kind, "+in.of+") IN (?)", names)).
				GroupBy(keys...),
		)).
		Select(keys...).
		Select("sum(s) - sum(c)", "uniqMergeState(people)").
		From("sides").
		GroupBy(keys...).
		Having("(sum(s) != sum(c) OR uniqMerge(people) > uniqMerge(seen))").
		HavingExpr("max(newest) < now64(3) - toIntervalSecond(?)", int64(settle.Seconds())).
		Build()
	if err != nil {
		return "", nil, err
	}
	return "INSERT INTO " + in.Table + " (project_id, " + in.start + ", kind, dim_name, dim_value, cookieless, bot, correction, uniq_state)\n" + query, args, nil
}
