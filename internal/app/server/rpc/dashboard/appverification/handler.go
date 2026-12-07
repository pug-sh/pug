package appverification

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/core/appverification"
	appverificationv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/appverification/v1"
)

const defaultPageSize = 50

type Server struct {
	service *appverification.Service
}

func NewServer(service *appverification.Service) *Server {
	return &Server{service: service}
}

func (s *Server) Create(ctx context.Context, req *connect.Request[appverificationv1.CreateRequest]) (*connect.Response[appverificationv1.CreateResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	provider := storeProvider(req.Msg.GetProvider())
	claim, err := s.service.Create(ctx, principal.Project.OrgID, principal.Project.ID, principal.Customer.ID, provider, req.Msg.GetAppIdOrUrl())
	if err != nil {
		return nil, claimError(err)
	}
	return connect.NewResponse(appverificationv1.CreateResponse_builder{Claim: toProto(claim)}.Build()), nil
}

func (s *Server) Get(ctx context.Context, req *connect.Request[appverificationv1.GetRequest]) (*connect.Response[appverificationv1.GetResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	claim, err := s.service.Get(ctx, principal.Project.OrgID, principal.Project.ID, req.Msg.GetClaimId(), principal.Customer.ID)
	if err != nil {
		return nil, claimError(err)
	}
	return connect.NewResponse(appverificationv1.GetResponse_builder{Claim: toProto(claim)}.Build()), nil
}

func (s *Server) List(ctx context.Context, req *connect.Request[appverificationv1.ListRequest]) (*connect.Response[appverificationv1.ListResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	pageSize := int(req.Msg.GetPageSize())
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	claims, err := s.service.List(ctx, principal.Project.OrgID, principal.Project.ID, req.Msg.GetPageToken(), principal.Customer.ID, pageSize+1)
	if err != nil {
		return nil, claimError(err)
	}
	resp := &appverificationv1.ListResponse{}
	if len(claims) > pageSize {
		claims = claims[:pageSize]
		resp.SetNextPageToken(claims[pageSize-1].ID)
	}
	for _, claim := range claims {
		resp.SetClaims(append(resp.GetClaims(), toProto(claim)))
	}
	return connect.NewResponse(resp), nil
}

func (s *Server) Revoke(ctx context.Context, req *connect.Request[appverificationv1.RevokeRequest]) (*connect.Response[appverificationv1.RevokeResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	claim, err := s.service.Revoke(ctx, principal.Project.OrgID, principal.Project.ID, req.Msg.GetClaimId(), principal.Customer.ID)
	if err != nil {
		return nil, claimError(err)
	}
	return connect.NewResponse(appverificationv1.RevokeResponse_builder{Claim: toProto(claim)}.Build()), nil
}

func claimError(err error) error {
	switch {
	case errors.Is(err, appverification.ErrInvalidInput):
		return apperr.Invalid(apperr.ReasonAppClaimInvalidInput, "invalid app claim request")
	case errors.Is(err, appverification.ErrNotFound):
		return apperr.NotFound(apperr.ReasonAppClaimNotFound, "app claim not found")
	case errors.Is(err, appverification.ErrForbidden):
		return apperr.PermissionDenied(apperr.ReasonOrgRoleForbidden, "your role does not permit this action")
	case errors.Is(err, appverification.ErrConflict):
		return apperr.AlreadyExists(apperr.ReasonAppClaimConflict, "the store app has already been verified")
	case errors.Is(err, appverification.ErrInvalidState):
		return apperr.FailedPrecondition(apperr.ReasonAppClaimInvalidState, "the app claim does not allow this action in its current state")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return rpc.ConnectCtxErr(err)
	default:
		// The service records storage failures with their cause.
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}

func storeProvider(provider appverificationv1.StoreProvider) appverification.Provider {
	switch provider {
	case appverificationv1.StoreProvider_STORE_PROVIDER_GOOGLE_PLAY:
		return appverification.GooglePlay
	case appverificationv1.StoreProvider_STORE_PROVIDER_APP_STORE_CONNECT:
		return appverification.AppStoreConnect
	default:
		return ""
	}
}

func toProto(claim appverification.Claim) *appverificationv1.AppClaim {
	result := appverificationv1.AppClaim_builder{
		Id:         proto.String(claim.ID),
		ProjectId:  proto.String(claim.ProjectID),
		AppId:      proto.String(claim.AppID),
		CreateTime: timestamppb.New(claim.CreatedAt),
		ExpireTime: timestamppb.New(claim.ExpiresAt),
	}.Build()
	switch claim.Provider {
	case appverification.GooglePlay:
		result.SetProvider(appverificationv1.StoreProvider_STORE_PROVIDER_GOOGLE_PLAY)
	case appverification.AppStoreConnect:
		result.SetProvider(appverificationv1.StoreProvider_STORE_PROVIDER_APP_STORE_CONNECT)
	}
	switch claim.State {
	case appverification.PendingVerifier:
		result.SetState(appverificationv1.ClaimState_CLAIM_STATE_PENDING_VERIFIER)
	case appverification.AwaitingStoreAccess:
		result.SetState(appverificationv1.ClaimState_CLAIM_STATE_AWAITING_STORE_ACCESS)
		result.SetStoreInvitation(invitation(claim.Provider, claim.InviteEmail))
	case appverification.Verified:
		result.SetState(appverificationv1.ClaimState_CLAIM_STATE_VERIFIED)
	case appverification.Expired:
		result.SetState(appverificationv1.ClaimState_CLAIM_STATE_EXPIRED)
	case appverification.Revoked:
		result.SetState(appverificationv1.ClaimState_CLAIM_STATE_REVOKED)
	}
	if claim.BundleID != "" {
		result.SetBundleId(claim.BundleID)
	}
	if !claim.VerifiedAt.IsZero() {
		result.SetVerifyTime(timestamppb.New(claim.VerifiedAt))
	}
	return result
}

func invitation(provider appverification.Provider, email string) *appverificationv1.StoreInvitation {
	if email == "" {
		return nil
	}
	var instructions string
	switch provider {
	case appverification.GooglePlay:
		instructions = "In Google Play Console, invite this email from Users and permissions. Under App permissions, select this app and grant View app information (read-only). Leave account-wide permissions unselected."
	case appverification.AppStoreConnect:
		instructions = "In App Store Connect, invite this email from Users and Access. Use the role provided by Pug for this verification and limit access to this app. Apple invitations expire after three days and can be resent while the claim is active."
	default:
		return nil
	}
	return appverificationv1.StoreInvitation_builder{Email: proto.String(email), Instructions: proto.String(instructions)}.Build()
}
