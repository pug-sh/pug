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
// it, for its size and for its page tokens.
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

// buildListFunnel maps a request's funnel condition onto the reader's, and returns nil without one.
func (s *Server) buildListFunnel(c *profilesv1.ProfileListFunnelCondition, projectID string) (*coreprofiles.ListFunnel, error) {
	if c == nil {
		return nil, nil
	}
	if s.insights == nil {
		return nil, errors.New("no insights service")
	}
	return s.insights.FunnelPeople(projectID,
		insightsv1.QueryRequest_builder{Spec: c.GetSpec(), TimeRange: c.GetTimeRange()}.Build(),
		coreinsights.FunnelAt{Min: int(c.GetMinStep()), Max: int(c.GetMaxStep()), Breakdown: c.GetBreakdown()}, time.Now())
}

// readPage reads a page of the list. Beside the first one of a list by funnel it reads what the funnel counts, and returns
// no counts with any other page.
func (s *Server) readPage(ctx context.Context, params coreprofiles.ListParams) ([]coreprofiles.ListedProfile, *profilesv1.ProfileListFunnelCounts, error) {
	if params.Funnel == nil || params.After != nil {
		people, err := s.service.List(ctx, params)
		return people, nil, err
	}
	var people []coreprofiles.ListedProfile
	var counts coreprofiles.FunnelCounts
	eg, ctx := errgroup.WithContext(ctx)
	eg.Go(func() (err error) {
		people, err = s.service.List(ctx, params)
		return err
	})
	eg.Go(func() (err error) {
		counts, err = s.service.CountFunnel(ctx, params.ProjectID, params.Funnel, params.IncludeBots)
		return err
	})
	if err := eg.Wait(); err != nil {
		return nil, nil, err
	}
	return people, profilesv1.ProfileListFunnelCounts_builder{
		Count:                 proto.Int64(counts.Count),
		PersonCount:           proto.Int64(counts.People),
		CookielessPersonCount: proto.Int64(counts.Cookieless),
		CrawlerPersonCount:    proto.Int64(counts.Crawlers),
		DeletedPersonCount:    proto.Int64(counts.Deleted),
	}.Build(), nil
}
