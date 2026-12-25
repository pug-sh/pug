// Package alerts serves dashboard.alerts.v1.AlertsService.
package alerts

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	alertsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/alerts/v1"
)

// Server serves each person's choices about a project's alert emails, whatever
// their role. rpc.AuthzInterceptor keeps the demo accounts from choosing.
type Server struct {
	service *corealerts.Service
	sends   corealerts.Kinds
}

// NewServer takes the kinds of alert email that the deployment sends.
func NewServer(service *corealerts.Service, sends corealerts.Kinds) *Server {
	return &Server{service: service, sends: sends}
}

func (s *Server) GetSubscription(
	ctx context.Context,
	_ *connect.Request[alertsv1.GetSubscriptionRequest],
) (*connect.Response[alertsv1.GetSubscriptionResponse], error) {
	customerID, projectID, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	gets, err := s.service.Subscribed(ctx, customerID, projectID)
	if err != nil {
		return nil, subscriptionError(err)
	}
	return connect.NewResponse(alertsv1.GetSubscriptionResponse_builder{
		Subscribed:      proto.Bool(gets.TrafficGap),
		DeliveryEnabled: proto.Bool(s.sends.TrafficGap),
		Subscriptions: []*alertsv1.AlertSubscription{
			subscription(alertsv1.AlertKind_ALERT_KIND_TRAFFIC_GAP, gets.TrafficGap, s.sends.TrafficGap),
			subscription(alertsv1.AlertKind_ALERT_KIND_TRAFFIC_SOURCE, gets.TrafficSource, s.sends.TrafficSource),
			subscription(alertsv1.AlertKind_ALERT_KIND_WEEK_SUMMARY, gets.WeekSummary, s.sends.WeekSummary),
		},
	}.Build()), nil
}

func subscription(kind alertsv1.AlertKind, gets, sends bool) *alertsv1.AlertSubscription {
	return alertsv1.AlertSubscription_builder{
		Kind:            kind.Enum(),
		Subscribed:      proto.Bool(gets),
		DeliveryEnabled: proto.Bool(sends),
	}.Build()
}

func (s *Server) UpdateSubscription(
	ctx context.Context,
	req *connect.Request[alertsv1.UpdateSubscriptionRequest],
) (*connect.Response[alertsv1.UpdateSubscriptionResponse], error) {
	customerID, projectID, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	kind, subscribed := corealerts.TrafficGap, req.Msg.GetSubscribed()
	if req.Msg.HasChoice() {
		choice := req.Msg.GetChoice()
		subscribed = choice.GetSubscribed()
		switch choice.GetKind() {
		case alertsv1.AlertKind_ALERT_KIND_TRAFFIC_GAP:
			kind = corealerts.TrafficGap
		case alertsv1.AlertKind_ALERT_KIND_TRAFFIC_SOURCE:
			kind = corealerts.TrafficSource
		case alertsv1.AlertKind_ALERT_KIND_WEEK_SUMMARY:
			kind = corealerts.WeekSummary
		}
	}
	if err := s.service.SetSubscribed(ctx, customerID, projectID, kind, subscribed); err != nil {
		return nil, subscriptionError(err)
	}
	return connect.NewResponse(alertsv1.UpdateSubscriptionResponse_builder{
		Subscribed: proto.Bool(subscribed),
	}.Build()), nil
}

// caller returns who is asking and about which project, or Unauthenticated when
// the request lacks either.
func caller(ctx context.Context) (customerID, projectID string, err error) {
	if _, err := rpc.MustGetPrincipalWithCustomer(ctx); err != nil {
		return "", "", err
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return "", "", err
	}
	return principal.Customer.ID, principal.Project.ID, nil
}

// subscriptionError is what the client sees of the service's err, which the
// service has logged and recorded. Sign-in checked the membership already, so
// ErrNotMember means it ended since.
func subscriptionError(err error) error {
	if errors.Is(err, corealerts.ErrNotMember) {
		return apperr.PermissionDenied(apperr.ReasonOrgNotAMember, "not a member of this org")
	}
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}
