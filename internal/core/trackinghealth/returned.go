package trackinghealth

import (
	"context"
	"fmt"
	"slices"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

// stillSilent returns kinds less those that people sent again within minSilence
// after r.to. An event that is back by then took a break, and nobody needs to hear
// that it stopped.
func (r reader) stillSilent(ctx context.Context, kinds []sentKind) ([]sentKind, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	query, args, err := chq.NewQuery().
		Select("DISTINCT kind").
		From("events").
		Where(
			chq.Eq("project_id", r.project.ID),
			chq.Gte("occur_time", r.to),
			chq.Lt("occur_time", r.to.Add(minSilence)),
			chq.BotFilter(false, ""),
		).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the query of the events that came back: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read the events that came back: %w", err)
	}
	defer rows.Close()
	back := map[string]bool{}
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			return nil, fmt.Errorf("scan an event that came back: %w", err)
		}
		back[kind] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the events that came back: %w", err)
	}
	return slices.DeleteFunc(kinds, func(k sentKind) bool { return back[k.kind] }), nil
}
