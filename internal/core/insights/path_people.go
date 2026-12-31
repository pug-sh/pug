package insights

import (
	"fmt"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// PathNode is a node of a chart, by what UserFlowNode says about it. A step has a label, and what isn't one a role.
type PathNode struct {
	Depth int32
	Label string
	Role  insightsv1.UserFlowNode_Role
}

// PathAt says which people of a user flow with after or before are asked for: those who go through Node. With Next only
// those of them who go on to it, and with Ended only those whose path ends at Node.
type PathAt struct {
	Node, Next PathNode
	Ended      bool
}

// PathPeople returns the people whom the user flow req counts somewhere on its chart, for profiles to list and count. They
// are read from the walks that the chart adds up, so the list and the chart can't disagree about anybody.
func (e *Executor) PathPeople(projectID string, req *insightsv1.QueryRequest, at PathAt, now time.Time) (*profiles.ListInsight, error) {
	s := newPathScan(e.rollup.queryWindow(req), projectID, now)
	people, err := s.walks(chq.NewQuery())
	if err != nil {
		return nil, err
	}
	people.Select("user_key AS person_id", "toUInt64(1) AS tries", "CAST([], 'Array(String)') AS try_values").
		From("walks").
		Where(chq.RawCond(s.drawn()))
	column, err := s.goesThrough(people, at.Node)
	if err != nil {
		return nil, err
	}
	if at.Next != (PathNode{}) {
		if _, err := s.goesThrough(people, at.Next); err != nil {
			return nil, err
		}
	}
	if at.Ended {
		people.Where(chq.RawCond(fmt.Sprintf("ended AND length(nodes) = %d", column)))
	}
	return &profiles.ListInsight{Of: "path", People: people, Settings: withPathSettings}, nil
}

// PathPeople is Executor.PathPeople.
func (s *Service) PathPeople(projectID string, req *insightsv1.QueryRequest, at PathAt, now time.Time) (*profiles.ListInsight, error) {
	return s.executor.PathPeople(projectID, req, at, now)
}

// goesThrough keeps the walks with a node in q, and returns the node's place in them, which counts from 1.
func (s pathScan) goesThrough(q *chq.Query, node PathNode) (int32, error) {
	// ClickHouse takes a place below 1 for one from the end.
	if node.Depth < 0 || node.Depth > s.flow.maxHops {
		return 0, fmt.Errorf("the chart has no column %d", node.Depth)
	}
	column := node.Depth + 1
	if s.backward {
		column = s.flow.maxHops - node.Depth + 1
	}
	is := chq.RawCond(fmt.Sprintf("nodes[%d] = %d", column, pathRoles[node.Role].number()))
	if node.Role == insightsv1.UserFlowNode_ROLE_UNSPECIFIED {
		is = chq.RawCond(fmt.Sprintf("nodes[%d] = %s", column, numberOf("?")), node.Label)
	}
	q.Where(is)
	return column, nil
}

var pathRoles = map[insightsv1.UserFlowNode_Role]pathRole{
	insightsv1.UserFlowNode_ROLE_PICKED:          pathPicked,
	insightsv1.UserFlowNode_ROLE_CAME_BACK_LATER: pathCameBack,
	insightsv1.UserFlowNode_ROLE_MORE_STEPS:      pathMore,
	insightsv1.UserFlowNode_ROLE_ARRIVED:         pathArrived,
}
