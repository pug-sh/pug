package insights

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// pathNode is a node of a path: what it stands for, and for a step also its name.
type pathNode struct {
	role pathRole
	name string
}

// pathMove is how many people go from a node to the next one, away from the picked event. The picked event is in column 1.
// The move in column 0 is none: it has how many arrived in from's role and how many are pending in to's, as 0 or 1.
type pathMove struct {
	column   uint32
	from, to pathNode
	people   uint64
}

// paths answers a user flow with after or before.
func (e *Executor) paths(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.UserFlowResult, error) {
	s := newPathScan(req, projectID, now)
	q, err := s.moves()
	if err != nil {
		slog.WarnContext(ctx, "failed to build paths query", slogx.Error(err), slog.String("project_id", projectID))
		return nil, &InvalidQueryError{Message: err.Error(), err: err}
	}
	sql, args, err := q.WithQueryCache(analyticsCacheTTL).WithSpillThreshold(insightsSpillThresholdBytes).WithJoinDefaults().Build()
	if err != nil {
		slog.WarnContext(ctx, "failed to build paths query", slogx.Error(err), slog.String("project_id", projectID))
		return nil, &InvalidQueryError{Message: err.Error(), err: err}
	}
	var moves []pathMove
	if err := e.ch.eachRow(ctx, "query paths", projectID, sql, args, func(rows driver.Rows) error {
		var m pathMove
		if err := rows.Scan(&m.column, (*uint8)(&m.from.role), &m.from.name, (*uint8)(&m.to.role), &m.to.name, &m.people); err != nil {
			return err
		}
		moves = append(moves, m)
		return nil
	}); err != nil {
		return nil, queryFailed(fmt.Errorf("paths: %w", err))
	}
	return s.answer(moves), nil
}

// moves counts the walks: a row for each pathMove. ClickHouse ranks the names of each column, since pages with an id in
// their address can have more of them than a server should hold.
func (s pathScan) moves() (*chq.Query, error) {
	q, err := s.walks()
	if err != nil {
		return nil, err
	}
	steps := fmt.Sprintf("arrayZip(arrayEnumerate(nodes), nodes, arrayPushBack(arrayPopFront(nodes), (if(ended, %d, %d), '')))", pathEnd, pathGoesOn)
	if s.target != nil {
		drawn := "arrived"
		if s.spec.GetUserFlow().GetDidNotArrive() {
			drawn = "NOT arrived"
		}
		steps = "if(" + drawn + ", " + steps + ", [])"
	}
	// As many people move on to a name as then go through it, so it has the same rank in both.
	rank := func(node, people string) string {
		return fmt.Sprintf("dense_rank() OVER (PARTITION BY column, %[1]s.1 = %[2]d ORDER BY %[3]s DESC, %[1]s.2)", node, pathStep, people)
	}
	kept := func(node string) string {
		return fmt.Sprintf("if(%[1]s.1 = %[2]d AND %[1]s_rank > %[3]d, (%[4]d, ''), %[1]s)", node, pathStep, s.flow.maxNodes, pathOthers)
	}
	return q.
		With("moved", chq.NewQuery().
			Select("arrayConcat([(0, (toUInt8(arrived), ''), (toUInt8(pending), ''))], "+steps+") AS moves").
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
			Select("*", rank("source", "source_people")+" AS source_rank", rank("target", "target_people")+" AS target_rank").
			From("summed")).
		With("named", chq.NewQuery().
			Select("column", kept("source")+" AS a", kept("target")+" AS b", "people").
			From("ranked")).
		Select("toUInt32(column)", "a.1", "a.2", "b.1", "b.2", "sum(people)").
		From("named").
		GroupBy("column", "a", "b"), nil
}

// pathPlace is a node in its column, counted from 0 for the picked event.
type pathPlace struct {
	column uint32
	pathNode
}

// comparePlaces sorts by column, in each the steps by name and then what isn't one.
func comparePlaces(a, b pathPlace) int {
	return cmp.Or(cmp.Compare(a.column, b.column), cmp.Compare(a.role, b.role), cmp.Compare(a.name, b.name))
}

// answer makes nodes and links of the moves.
func (s pathScan) answer(moves []pathMove) *insightsv1.UserFlowResult {
	type link struct {
		from, to pathPlace
		people   int64
	}
	var total, arrived, pending int64
	var links []link
	through, ended := map[pathPlace]int64{}, map[pathPlace]int64{}
	for _, m := range moves {
		people := int64(m.people)
		if m.column == 0 {
			total += people
			arrived += int64(m.from.role) * people
			pending += int64(m.to.role) * people
			continue
		}
		from := pathPlace{m.column - 1, m.from}
		through[from] += people
		switch {
		case m.to.role == pathEnd:
			ended[from] += people
		case m.to.role != pathGoesOn:
			links = append(links, link{from, pathPlace{m.column, m.to}, people})
		}
	}
	slices.SortFunc(links, func(a, b link) int {
		return cmp.Or(cmp.Compare(b.people, a.people), comparePlaces(a.from, b.from), comparePlaces(a.to, b.to))
	})
	links = links[:min(len(links), int(s.flow.maxLinks))]

	linked := map[pathPlace]bool{}
	for _, l := range links {
		linked[l.from], linked[l.to] = true, true
	}
	var places []pathPlace
	for place := range through {
		// A node without a band has nothing to say, but the picked event has how many did nothing else.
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
			Source: proto.String(ids[source]), Target: proto.String(ids[target]), Value: proto.Int64(l.people),
		}.Build()
	}
	result.SetLinks(protoLinks)
	result.SetTotal(total)
	if s.target != nil {
		result.SetArrived(arrived)
	}
	if !s.backward {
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
