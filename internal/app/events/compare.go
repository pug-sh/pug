package events

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"github.com/google/uuid"

	eventsworker "github.com/pug-sh/pug/internal/app/workers/events"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

type outcome int

const (
	toStore outcome = iota
	stored
	leftOut   // it must not be stored
	cantStore // it should be, and can't
)

type verdict struct {
	outcome outcome
	why     string
}

type tally [cantStore + 1]int // events by outcome

func (b *batch) tally() tally {
	var t tally
	for _, v := range b.verdicts {
		t[v.outcome]++
	}
	return t
}

type item struct { // an event
	batch *batch
	i     int
}

func (it item) event() *eventsv1.Event { return it.batch.events[it.i] }

func (it item) verdict() verdict { return it.batch.verdicts[it.i] }

func (it item) judge(o outcome, why string) { it.batch.verdicts[it.i] = verdict{o, why} }

// compare gives each event of batches a verdict, as ClickHouse and Postgres have it now.
func (c *CLI) compare(ctx context.Context, batches []*batch) error {
	deleted, err := c.knownProjects(ctx, batches)
	if err != nil {
		return err
	}
	var open []item
	for _, b := range batches {
		b.verdicts = make([]verdict, len(b.events))
		gone, known := deleted[b.projectID]
		for i := range b.events {
			it := item{b, i}
			switch {
			case b.broken != "":
				it.judge(cantStore, b.broken)
			case !known:
				it.judge(cantStore, "project not in Postgres")
			case gone:
				it.judge(leftOut, "project deleted")
			default:
				open = append(open, it)
			}
		}
	}
	if open, err = c.judgeStored(ctx, open); err != nil {
		return fmt.Errorf("look events up in ClickHouse: %w", err)
	}
	if open, err = c.judgeErased(ctx, open); err != nil {
		return fmt.Errorf("look up erased people: %w", err)
	}
	for _, it := range open {
		if err := eventsworker.CheckEvent(it.event()); err != nil {
			it.judge(cantStore, oneLine(err.Error()))
		}
	}
	return nil
}

// knownProjects has the projects that Postgres knows, true if deleted.
func (c *CLI) knownProjects(ctx context.Context, batches []*batch) (map[string]bool, error) {
	rows, err := dbread.New(c.pg).ListKnownProjects(ctx, distinct(batches, func(b *batch) string { return b.projectID }))
	if err != nil {
		return nil, fmt.Errorf("look projects up in Postgres: %w", err)
	}
	deleted := make(map[string]bool, len(rows))
	for _, r := range rows {
		deleted[r.ID] = deleted[r.ID] || r.Deleted
	}
	return deleted, nil
}

// judgeStored returns the events that ClickHouse doesn't have.
func (c *CLI) judgeStored(ctx context.Context, open []item) ([]item, error) {
	keys, err := ext.NewTable("keys", ext.Column("n", "UInt32"), ext.Column("project_id", "String"),
		ext.Column("occur_time", "DateTime64(3)"), ext.Column("kind", "LowCardinality(String)"), ext.Column("event_id", "UUID"))
	if err != nil {
		return nil, err
	}
	asked := false
	for n, it := range open {
		e := it.event()
		// The worker can't have stored one without a time or a proper id.
		if !e.HasOccurTime() || uuid.Validate(e.GetEventId()) != nil {
			continue
		}
		if err := keys.Append(uint32(n), it.batch.projectID, e.GetOccurTime().AsTime(), e.GetKind(), e.GetEventId()); err != nil {
			return nil, err
		}
		asked = true
	}
	if !asked {
		return open, nil
	}
	query, args, err := storedQuery(distinct(open, func(it item) string { return it.batch.projectID }))
	if err != nil {
		return nil, err
	}
	// ClickHouse's query cache, if a profile turns it on, goes by a query's text and not by keys.
	fresh := ch.WithSettings(ch.Settings{"use_query_cache": 0})
	rows, err := c.ch.Query(ch.Context(ctx, ch.WithExternalTable(keys), fresh), query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var n uint32
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		open[n].judge(stored, "")
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(open, func(it item) bool { return it.verdict().outcome == stored }), nil
}

// storedQuery asks which rows of the external table keys are events that ClickHouse has. It
// compares what the events table itself tells a repeat by. ClickHouse works out both minutes,
// since a time that is far off wraps around there.
func storedQuery(projectIDs []string) (string, []any, error) {
	const key = "project_id, toStartOfMinute(occur_time), kind, event_id"
	have, args, err := chq.NewQuery().Select(key).From("events").
		Where(chq.In("project_id", projectIDs), chq.RawCond("("+key+") IN (SELECT "+key+" FROM keys)")).
		Build()
	if err != nil {
		return "", nil, err
	}
	return chq.NewQuery().Select("n").From("keys").Where(chq.RawCond("("+key+") IN ("+have+")", args...)).Build()
}

// judgeErased leaves out the events of people whose erasure is open or was completed after the
// batch was accepted, and returns the others.
func (c *CLI) judgeErased(ctx context.Context, open []item) ([]item, error) {
	if len(open) == 0 {
		return nil, nil
	}
	rows, err := dbread.New(c.pg).ListErasuresOfPeople(ctx, dbread.ListErasuresOfPeopleParams{
		ProjectIds: distinct(open, func(it item) string { return it.batch.projectID }),
		People:     distinct(open, func(it item) string { return it.event().GetDistinctId() }),
	})
	if err != nil {
		return nil, err
	}
	type person struct{ projectID, id string }
	unfinished, completed := map[person]bool{}, map[person]time.Time{}
	for _, r := range rows {
		p := person{r.ProjectID, r.Person}
		if r.Open {
			unfinished[p] = true
		} else if r.CompletedAt.Time.After(completed[p]) {
			completed[p] = r.CompletedAt.Time
		}
	}
	var rest []item
	for _, it := range open {
		p := person{it.batch.projectID, it.event().GetDistinctId()}
		erased := unfinished[p]
		if at, ok := completed[p]; ok && !erased {
			accepted, err := c.acceptedAt(ctx, it.batch)
			if err != nil {
				return nil, err
			}
			erased = !at.Before(accepted)
		}
		if erased {
			it.judge(leftOut, "person erased")
		} else {
			rest = append(rest, it)
		}
	}
	return rest, nil
}

type eventKey [sha256.Size]byte

func keyOf(it item) eventKey {
	e := it.event()
	return sha256.Sum256(fmt.Appendf(nil, "%q %d %q %q", it.batch.projectID,
		e.GetOccurTime().AsTime().Truncate(time.Minute).Unix(), e.GetKind(), strings.ToLower(e.GetEventId())))
}

// leaveRepeatsOut leaves out what seen has from an earlier batch, and adds the rest of b to it.
func leaveRepeatsOut(seen map[eventKey]uint64, b *batch) (repeats bool) {
	for i, v := range b.verdicts {
		if v.outcome != toStore {
			continue
		}
		it := item{b, i}
		if first, ok := seen[keyOf(it)]; ok {
			it.judge(leftOut, "also in "+numberText(first))
			repeats = true
		} else {
			seen[keyOf(it)] = b.number
		}
	}
	return repeats
}

// distinct leaves out a value with a NUL in it. Postgres has none, and refuses to look for one.
func distinct[T any](from []T, value func(T) string) []string {
	values := make([]string, 0, len(from))
	for _, f := range from {
		if v := value(f); !strings.Contains(v, "\x00") {
			values = append(values, v)
		}
	}
	slices.Sort(values)
	return slices.Compact(values)
}
