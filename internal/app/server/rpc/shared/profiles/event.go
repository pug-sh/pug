package profiles

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"

	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
)

// buildListEvent maps a request's event condition onto the reader's. A request
// without one lists everybody, for which it returns nil.
func buildListEvent(c *profilesv1.ProfileListEventCondition, projectID string) (*coreprofiles.ListEvent, error) {
	if c == nil {
		return nil, nil
	}
	where, err := chq.EventCondition([]*commonv1.EventFilter{c.GetEvent()}, projectID)
	if err != nil {
		return nil, err
	}
	dates := chq.Span{From: c.GetTimeRange().GetFrom().AsTime(), To: c.GetTimeRange().GetTo().AsTime()}
	filters, err := chq.EventFilters(c.GetPropertyFilters(), projectID, "", dates)
	if err != nil {
		return nil, err
	}
	event := &coreprofiles.ListEvent{Where: chq.And(where, filters), From: dates.From, To: dates.To}
	if c.HasMeasure() {
		aggregation, err := listEventAggregation(c.GetMeasure().GetAggregation())
		if err != nil {
			return nil, err
		}
		event.Measure = &coreprofiles.ListEventMeasure{Aggregation: aggregation, Property: c.GetMeasure().GetProperty()}
	}
	return event, nil
}

func listEventAggregation(a profilesv1.ProfileListEventAggregation) (coreprofiles.ListEventAggregation, error) {
	switch a {
	case profilesv1.ProfileListEventAggregation_PROFILE_LIST_EVENT_AGGREGATION_SUM:
		return coreprofiles.ListEventSum, nil
	case profilesv1.ProfileListEventAggregation_PROFILE_LIST_EVENT_AGGREGATION_AVG:
		return coreprofiles.ListEventAvg, nil
	case profilesv1.ProfileListEventAggregation_PROFILE_LIST_EVENT_AGGREGATION_MIN:
		return coreprofiles.ListEventMin, nil
	case profilesv1.ProfileListEventAggregation_PROFILE_LIST_EVENT_AGGREGATION_MAX:
		return coreprofiles.ListEventMax, nil
	default:
		return "", fmt.Errorf("unsupported aggregation %s", a)
	}
}

// checkConditionSize refuses a list by event, funnel or path whose filters are
// larger than an insight's spec may be, since ClickHouse wouldn't parse its
// query. It measures only what the query holds, so every page of a list is
// admitted alike.
func checkConditionSize(req *profilesv1.ListRequest) error {
	if !req.HasEventCondition() && !req.HasFunnelCondition() && !req.HasPathCondition() {
		return nil
	}
	return coreinsights.CheckSpecSize(profilesv1.ListRequest_builder{
		EventCondition: req.GetEventCondition(), FunnelCondition: req.GetFunnelCondition(), PathCondition: req.GetPathCondition(),
		FilterGroups: req.GetFilterGroups(),
	}.Build())
}

// conditionDigest names a request's event, funnel or path condition in its page
// tokens, and is empty without one. A digest says whether the next request asks
// for the same list and keeps the condition's filter values, which can be
// personal data, out of the token.
func conditionDigest(req *profilesv1.ListRequest) (string, error) {
	var condition proto.Message
	switch {
	case req.HasEventCondition():
		condition = req.GetEventCondition()
	case req.HasFunnelCondition():
		condition = req.GetFunnelCondition()
	case req.HasPathCondition():
		condition = req.GetPathCondition()
	default:
		return "", nil
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(condition)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return base64.RawURLEncoding.EncodeToString(sum[:12]), nil
}
