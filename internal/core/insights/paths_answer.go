package insights

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// pathNode is a node of a path: what it stands for, and for a step also its name.
type pathNode struct {
	role pathRole
	name string
}

// pathMove is how many people go from a node to the next one, away from the picked event. The picked event is in column 1.
// The move in column 0 is none: people are as many as arrived or not, by from, and are pending or not, by to, as 1 or 0.
type pathMove struct {
	column   uint32
	from, to uint64
	people   uint64
}

// withPathSettings is what a query over the walks runs under. Everybody's events are on the left of a join there, and the
// stages use each other many times.
func withPathSettings(q *chq.Query) *chq.Query {
	return q.WithSpillThreshold(insightsSpillThresholdBytes).WithJoinDefaults().WithJoinsAsWritten().WithEagerBranches()
}

// paths answers a user flow.
func (e *Executor) paths(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.UserFlowResult, error) {
	ask := func(q *chq.Query, scan func(driver.Rows) error) error {
		sql, args, err := withPathSettings(q.WithQueryCache(analyticsCacheTTL)).Build()
		if err != nil {
			slog.WarnContext(ctx, "failed to build paths query", slogx.Error(err), slog.String("project_id", projectID))
			return &InvalidQueryError{Message: err.Error(), err: err}
		}
		if err := e.ch.eachRow(ctx, "query paths", projectID, sql, args, scan); err != nil {
			return queryFailed(fmt.Errorf("paths: %w", err))
		}
		return nil
	}
	s := newPathScan(req, projectID, now)
	q, err := s.moves()
	if err != nil {
		slog.WarnContext(ctx, "failed to build paths query", slogx.Error(err), slog.String("project_id", projectID))
		return nil, &InvalidQueryError{Message: err.Error(), err: err}
	}
	var moves []pathMove
	steps := map[uint64]bool{}
	if err := ask(q, func(rows driver.Rows) error {
		var m pathMove
		if err := rows.Scan(&m.column, &m.from, &m.to, &m.people); err != nil {
			return err
		}
		moves = append(moves, m)
		for _, number := range []uint64{m.from, m.to} {
			if number >= firstName {
				steps[number] = true
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	names := map[uint64]string{}
	if len(steps) > 0 {
		if err := ask(s.names(slices.Sorted(maps.Keys(steps))), func(rows driver.Rows) error {
			var number uint64
			var name string
			if err := rows.Scan(&number, &name); err != nil {
				return err
			}
			names[number] = name
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return s.answer(moves, names), nil
}

// names asks what the steps with these numbers are called. ClickHouse is done once it has met each of them, which takes far
// less than to have every name in walks.
func (s pathScan) names(steps []uint64) *chq.Query {
	return chq.NewQuery().
		Select(numberOf(s.name())+" AS number", "toString("+s.name()+")").
		From("events e").
		Where(chq.Eq("e.project_id", s.projectID)).
		Where(s.span()...).
		Where(chq.In("number", steps)).
		LimitBy(1, "number").
		Limit(int64(len(steps)))
}

// moves counts the walks: a row for each pathMove. ClickHouse ranks the names of each column, since pages with an id in
// their address can have more of them than a server should hold.
func (s pathScan) moves() (*chq.Query, error) {
	q := chq.NewQuery()
	if s.picked != nil {
		q = profiles.WithIdentityUnion(q, s.projectID)
	}
	q, err := s.walks(q)
	if err != nil {
		return nil, err
	}
	steps := fmt.Sprintf("arrayZip(arrayEnumerate(nodes), nodes, arrayPushBack(arrayPopFront(nodes), if(ended, %d, %d)))", pathEnd.number(), pathGoesOn.number())
	if s.target != nil {
		steps = "if(" + s.drawn() + ", " + steps + ", [])"
	}
	// As many people move on to a name as then go through it, so it has the same rank in both. The frame changes no rank but
	// lets ClickHouse free each block once numbered (see withTotals).
	rank := func(node string) string {
		return fmt.Sprintf("dense_rank() OVER (PARTITION BY column, %[1]s >= %[2]d ORDER BY %[1]s_people DESC, %[1]s "+
			"RANGE BETWEEN CURRENT ROW AND CURRENT ROW) AS %[1]s_rank", node, firstName)
	}
	kept := func(node string) string {
		return fmt.Sprintf("if(%[1]s >= %[2]d AND %[1]s_rank > %[3]d, %[4]d, %[1]s)", node, firstName, s.flow.maxNodes, pathOthers.number())
	}
	return q.
		With("moved", chq.NewQuery().
			Select("arrayConcat([(0, if(arrived, 1, 0), if(pending, 1, 0))], "+steps+") AS moves").
			From("walks")).
		With("counted", chq.NewQuery().
			Select("move.1 AS column", "move.2 AS source", "move.3 AS target", "count() AS people").
			// The function arrayJoin would do too, but ClickHouse's query cache takes no query that has it.
			From("moved ARRAY JOIN moves AS move").
			GroupBy("column", "source", "target")).
		With("summed", chq.NewQuery().
			Select("*", "sum(people) OVER (PARTITION BY column, source) AS source_people", "sum(people) OVER (PARTITION BY column, target) AS target_people").
			From("counted")).
		With("ranked", chq.NewQuery().
			Select("column", "source", "target", "people", rank("source"), rank("target")).
			From("summed")).
		Select("toUInt32(column)", kept("source")+" AS a", kept("target")+" AS b", "sum(people)").
		From("ranked").
		GroupBy("column", "a", "b"), nil
}

// drawn is SQL for whether a walk is on the chart. With a target it has either those who got there or the others.
func (s pathScan) drawn() string {
	switch {
	case s.target == nil:
		return "true"
	case s.spec.GetUserFlow().GetDidNotArrive():
		return "NOT arrived"
	}
	return "arrived"
}

// pathPlace is a node in its column, counted from 0 for the picked event or the start of a session.
type pathPlace struct {
	column uint32
	pathNode
}

// comparePlaces sorts by column, in each the steps by name and then what isn't one.
func comparePlaces(a, b pathPlace) int {
	return cmp.Or(cmp.Compare(a.column, b.column), cmp.Compare(a.role, b.role), cmp.Compare(a.name, b.name))
}

// answer makes nodes and links of the moves.
func (s pathScan) answer(moves []pathMove, names map[uint64]string) *insightsv1.UserFlowResult {
	node := func(number uint64) pathNode {
		if number < firstName {
			return pathNode{role: pathRole(number >> flagBits)}
		}
		if name, ok := names[number]; ok {
			return pathNode{name: name}
		}
		return pathNode{role: pathOthers} // its events are gone since they were counted
	}
	type band struct{ from, to pathPlace }
	var total, arrived, pending int64
	through, ended, bands := map[pathPlace]int64{}, map[pathPlace]int64{}, map[band]int64{}
	for _, m := range moves {
		people := int64(m.people)
		if m.column == 0 {
			total += people
			arrived += int64(m.from) * people
			pending += int64(m.to) * people
			continue
		}
		from, to := pathPlace{m.column - 1, node(m.from)}, pathPlace{m.column, node(m.to)}
		through[from] += people
		switch {
		case to.role == pathEnd:
			ended[from] += people
		case to.role != pathGoesOn:
			bands[band{from, to}] += people
		}
	}
	links := slices.SortedFunc(maps.Keys(bands), func(a, b band) int {
		return cmp.Or(cmp.Compare(bands[b], bands[a]), comparePlaces(a.from, b.from), comparePlaces(a.to, b.to))
	})
	links = links[:min(len(links), int(s.flow.maxLinks))]

	linked := map[pathPlace]bool{}
	for _, l := range links {
		linked[l.from], linked[l.to] = true, true
	}
	var places []pathPlace
	for place := range through {
		// A node without a band has nothing to say, but in the first column it has how many did nothing else.
		if linked[place] || place.column == 0 {
			places = append(places, place)
		}
	}
	slices.SortFunc(places, func(a, b pathPlace) int {
		return cmp.Or(cmp.Compare(s.depth(a), s.depth(b)), cmp.Compare(a.role, b.role), cmp.Compare(through[b], through[a]), cmp.Compare(a.name, b.name))
	})

	result := &insightsv1.UserFlowResult{}
	ids := map[pathPlace]string{}
	nodes := make([]*insightsv1.UserFlowNode, len(places))
	for i, place := range places {
		label, role := s.label(place)
		ids[place] = fmt.Sprintf("%d:%s", s.depth(place), label)
		if place.role != pathStep {
			ids[place] = fmt.Sprintf("%d %s", s.depth(place), role) // no step's name can make the same
		}
		nodes[i] = insightsv1.UserFlowNode_builder{
			Id: proto.String(ids[place]), IsOthers: proto.Bool(place.role == pathOthers), Depth: proto.Int32(s.depth(place)),
			Label: proto.String(label), Role: role.Enum(), Value: proto.Int64(through[place]), Ended: proto.Int64(ended[place]),
		}.Build()
	}
	result.SetNodes(nodes)
	protoLinks := make([]*insightsv1.UserFlowLink, len(links))
	for i, l := range links {
		source, target := l.from, l.to
		if s.backward {
			source, target = target, source
		}
		protoLinks[i] = insightsv1.UserFlowLink_builder{
			Source: proto.String(ids[source]), Target: proto.String(ids[target]), Value: proto.Int64(bands[l]),
		}.Build()
	}
	result.SetLinks(protoLinks)
	result.SetTotal(total)
	if s.target != nil {
		result.SetArrived(arrived)
	}
	if s.picked != nil && !s.backward {
		result.SetPending(pending)
		if final := finalTime(s.to, s.limit, s.now); !s.visit && !final.IsZero() {
			result.SetFinalTime(timestamppb.New(final))
		}
	}
	return result
}

// depth is a place's column on the chart, where time goes from left to right.
func (s pathScan) depth(place pathPlace) int32 {
	if s.backward {
		return s.flow.maxHops - int32(place.column)
	}
	return int32(place.column)
}

// label is what a place is called, and its role for the client.
func (s pathScan) label(place pathPlace) (string, insightsv1.UserFlowNode_Role) {
	switch place.role {
	case pathOthers:
		return userFlowOthersNodeID, insightsv1.UserFlowNode_ROLE_UNSPECIFIED
	case pathPicked:
		if place.column > 0 {
			return s.target.GetKind(), insightsv1.UserFlowNode_ROLE_PICKED
		}
		return s.picked.GetKind(), insightsv1.UserFlowNode_ROLE_PICKED
	case pathCameBack:
		return "$came_back_later", insightsv1.UserFlowNode_ROLE_CAME_BACK_LATER
	case pathMore:
		return "$more_steps", insightsv1.UserFlowNode_ROLE_MORE_STEPS
	case pathArrived:
		return "$arrived", insightsv1.UserFlowNode_ROLE_ARRIVED
	case pathStep, pathEnd, pathGoesOn: // the last two are no nodes
	}
	return place.name, insightsv1.UserFlowNode_ROLE_UNSPECIFIED
}
