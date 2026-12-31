package profiles

import (
	"context"
	"errors"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
)

// fillIn returns req with the events that the saved events in its funnel stand for now. What the list goes by is then all in
// it, for its size and for its page tokens. A path has no saved events.
func (s *Server) fillIn(ctx context.Context, projectID string, req *profilesv1.ListRequest) (*profilesv1.ListRequest, error) {
	if s.insights == nil {
		return req, nil
	}
	spec, names, err := s.insights.FillIn(ctx, projectID, req.GetFunnelCondition().GetSpec())
	if err != nil || len(names) == 0 {
		return req, err
	}
	req = proto.CloneOf(req)
	req.GetFunnelCondition().SetSpec(spec)
	return req, nil
}

// chartOf returns the chart that a request's funnel or path condition is about, and nil without one.
func chartOf(req *profilesv1.ListRequest) *insightsv1.QueryRequest {
	switch {
	case req.HasFunnelCondition():
		return insightsv1.QueryRequest_builder{Spec: req.GetFunnelCondition().GetSpec(), TimeRange: req.GetFunnelCondition().GetTimeRange()}.Build()
	case req.HasPathCondition():
		return insightsv1.QueryRequest_builder{Spec: req.GetPathCondition().GetSpec(), TimeRange: req.GetPathCondition().GetTimeRange()}.Build()
	}
	return nil
}

// buildListInsight maps a request's funnel or path condition onto the reader's, and returns nil without one.
func (s *Server) buildListInsight(req *profilesv1.ListRequest, projectID string) (*coreprofiles.ListInsight, error) {
	chart := chartOf(req)
	if chart == nil {
		return nil, nil
	}
	if s.insights == nil {
		return nil, errors.New("no insights service")
	}
	if c := req.GetPathCondition(); c != nil {
		return s.insights.PathPeople(projectID, chart,
			coreinsights.PathAt{Node: pathNode(c.GetNode()), Next: pathNode(c.GetNextNode()), Ended: c.GetEnded()}, time.Now())
	}
	c := req.GetFunnelCondition()
	return s.insights.FunnelPeople(projectID, chart,
		coreinsights.FunnelAt{Min: int(c.GetMinStep()), Max: int(c.GetMaxStep()), Breakdown: c.GetBreakdown()}, time.Now())
}

// pathNode is empty for a node that isn't set.
func pathNode(n *profilesv1.ProfileListPathCondition_Node) coreinsights.PathNode {
	return coreinsights.PathNode{Depth: n.GetDepth(), Label: n.GetLabel(), Role: n.GetRole()}
}

// readPage reads a page of the list. Beside the first one of a list by an insight it reads what that counts, and returns no
// counts with any other page.
func (s *Server) readPage(ctx context.Context, params coreprofiles.ListParams) ([]coreprofiles.ListedProfile, *coreprofiles.InsightCounts, error) {
	if params.Insight == nil || params.After != nil {
		people, err := s.service.List(ctx, params)
		return people, nil, err
	}
	var people []coreprofiles.ListedProfile
	var counts coreprofiles.InsightCounts
	eg, ctx := errgroup.WithContext(ctx)
	eg.Go(func() (err error) {
		people, err = s.service.List(ctx, params)
		return err
	})
	eg.Go(func() (err error) {
		counts, err = s.service.CountInsight(ctx, params.ProjectID, params.Insight, params.IncludeBots)
		return err
	})
	if err := eg.Wait(); err != nil {
		return nil, nil, err
	}
	return people, &counts, nil
}

// setCounts puts what an insight counts, if this page has it, into the field that the request's condition has for it.
func setCounts(resp *profilesv1.ListResponse, req *profilesv1.ListRequest, counts *coreprofiles.InsightCounts) {
	switch {
	case counts == nil:
	case req.HasPathCondition():
		resp.SetPathCounts(profilesv1.ProfileListPathCounts_builder{
			PersonCount:           proto.Int64(counts.People),
			CookielessPersonCount: proto.Int64(counts.Cookieless),
			CrawlerPersonCount:    proto.Int64(counts.Crawlers),
			DeletedPersonCount:    proto.Int64(counts.Deleted),
		}.Build())
	default:
		resp.SetFunnelCounts(profilesv1.ProfileListFunnelCounts_builder{
			Count:                 proto.Int64(counts.Count),
			PersonCount:           proto.Int64(counts.People),
			CookielessPersonCount: proto.Int64(counts.Cookieless),
			CrawlerPersonCount:    proto.Int64(counts.Crawlers),
			DeletedPersonCount:    proto.Int64(counts.Deleted),
		}.Build())
	}
}
