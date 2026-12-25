// Package alerts serves shared.alerts.v1, a person's choices about a project's alert emails, to the apps they connected.
// /mcp exposes it as list_email_subscriptions and update_email_subscription.
package alerts

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	sharedalertsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/alerts/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// kinds are the kinds of email, in the order that a list has them.
var kinds = []struct {
	api  sharedalertsv1.AlertKind
	core corealerts.Kind
}{
	{sharedalertsv1.AlertKind_ALERT_KIND_TRAFFIC_GAP, corealerts.TrafficGap},
	{sharedalertsv1.AlertKind_ALERT_KIND_TRAFFIC_SOURCE, corealerts.TrafficSource},
	{sharedalertsv1.AlertKind_ALERT_KIND_WEEK_SUMMARY, corealerts.WeekSummary},
}

// Server serves each person's own choices, whatever their role. rpc.AuthzInterceptor keeps the demo accounts from choosing.
type Server struct {
	service *corealerts.Service
	sends   corealerts.Kinds
}

// NewServer takes the kinds of alert email that the deployment sends.
func NewServer(service *corealerts.Service, sends corealerts.Kinds) *Server {
	return &Server{service: service, sends: sends}
}

func (s *Server) ListSubscriptions(
	ctx context.Context,
	_ *connect.Request[sharedalertsv1.ListSubscriptionsRequest],
) (*connect.Response[sharedalertsv1.ListSubscriptionsResponse], error) {
	customer, projectID, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	gets, err := s.service.Subscribed(ctx, customer.ID, projectID)
	if err != nil {
		return nil, subscriptionError(err)
	}
	var subscriptions []*sharedalertsv1.AlertSubscription
	for _, kind := range kinds {
		if s.sends.Has(kind.core) {
			// Whatever they chose, nothing is sent to an address that was never verified.
			subscriptions = append(subscriptions, subscription(kind.api, gets.Has(kind.core) && customer.EmailVerifiedAt.Valid))
		}
	}
	return connect.NewResponse(sharedalertsv1.ListSubscriptionsResponse_builder{Subscriptions: subscriptions}.Build()), nil
}

func (s *Server) UpdateSubscription(
	ctx context.Context,
	req *connect.Request[sharedalertsv1.UpdateSubscriptionRequest],
) (*connect.Response[sharedalertsv1.UpdateSubscriptionResponse], error) {
	customer, projectID, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	kind, subscribed := kindToCore(req.Msg.GetKind()), req.Msg.GetSubscribed()
	// An assistant reads these refusals and passes them on.
	if subscribed && !s.sends.Has(kind) {
		return nil, apperr.FailedPrecondition(apperr.ReasonAlertKindNotSent,
			"This Pug server doesn't send that email, so nothing was changed.")
	}
	if subscribed && !customer.EmailVerifiedAt.Valid {
		return nil, apperr.FailedPrecondition(apperr.ReasonEmailNotVerified,
			"Pug only emails an address its owner has confirmed, and this account's never was, so nothing was changed. "+
				"Ask the person to sign in to Pug once with an email link, then try again.")
	}
	if err := s.service.SetSubscribed(ctx, customer.ID, projectID, kind, subscribed); err != nil {
		return nil, subscriptionError(err)
	}
	return connect.NewResponse(sharedalertsv1.UpdateSubscriptionResponse_builder{
		Subscription: subscription(req.Msg.GetKind(), subscribed),
	}.Build()), nil
}

func subscription(kind sharedalertsv1.AlertKind, subscribed bool) *sharedalertsv1.AlertSubscription {
	return sharedalertsv1.AlertSubscription_builder{Kind: kind.Enum(), Subscribed: proto.Bool(subscribed)}.Build()
}

func kindToCore(kind sharedalertsv1.AlertKind) corealerts.Kind {
	for _, k := range kinds {
		if k.api == kind {
			return k.core
		}
	}
	return ""
}

// caller returns who is asking and about which project. A private key is no person, so it has no choices to read or make.
func caller(ctx context.Context) (*dbread.Customer, string, error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, "", err
	}
	if principal.Customer == nil {
		return nil, "", apperr.PermissionDenied(apperr.ReasonPersonRequired,
			"Each person chooses their own emails, and this connection uses a private key, which belongs to the project and to "+
				"no person. Connect by signing in to Pug instead, or choose them in Pug under Settings > Notifications.")
	}
	return principal.Customer, principal.Project.ID, nil
}

// subscriptionError is what the client sees of the service's err, which the service has logged and recorded. Sign-in
// checked the membership already, so ErrNotMember means it ended since.
func subscriptionError(err error) error {
	if errors.Is(err, corealerts.ErrNotMember) {
		return apperr.PermissionDenied(apperr.ReasonOrgNotAMember, "not a member of this org")
	}
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}
