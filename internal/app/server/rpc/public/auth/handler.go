package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/core/affiliates"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coreoauth "github.com/pug-sh/pug/internal/core/auth/oauth"
	"github.com/pug-sh/pug/internal/core/email/secret"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/deps/turnstile"
	authv1 "github.com/pug-sh/pug/internal/gen/proto/public/auth/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"google.golang.org/protobuf/proto"
)

// authService is the coreauth.Service surface the handler depends on, defined
// consumer-side so handlers can be unit-tested with a fake (instead of
// re-implementing the mapping logic in tests).
type authService interface {
	SignInWithEmail(ctx context.Context, email, password string) (coreauth.Session, error)
	RequestMagicLink(ctx context.Context, email, language string) error
	DescribeMagicLink(ctx context.Context, token string) (coreauth.MagicLink, error)
	CompleteMagicLink(ctx context.Context, token, reportingTimezone, affiliateReferral string) (coreauth.Session, error)
	CompleteOIDCSignIn(ctx context.Context, provider coreoauth.ProviderName, code coreoauth.AuthorizationCode, inviteToken, reportingTimezone, affiliateReferral string) (coreauth.Session, error)
	CompleteConnectionSignIn(ctx context.Context, connectionID string, code coreoauth.AuthorizationCode, inviteToken, reportingTimezone, affiliateReferral string) (coreauth.Session, error)
	DiscoverSignIn(ctx context.Context, email string) (coreauth.SignInDiscovery, error)
	ProvidersFor(ctx context.Context, domain string) ([]coreauth.SignInProvider, error)
	RefreshSession(ctx context.Context, refreshToken string) (coreauth.Session, error)
	RevokeSession(ctx context.Context, refreshToken string) error
	DemoSignIn(ctx context.Context) (coreauth.DemoSession, error)
}

type turnstileVerifier interface {
	Verify(ctx context.Context, token string) error
	SiteKey() string
}

type server struct {
	service  authService
	oauthCfg coreoauth.Config
	// Nil turns the Turnstile check off.
	turnstile turnstileVerifier
	// Nil is the affiliate program off: a sent referral is ignored.
	affiliates *affiliates.Service
}

func NewServer(ctx context.Context, pgRO *pgxpool.Pool, pgW *pgxpool.Pool, jwtKey []byte, publisher *natsdeps.NATSClient, demoEnabled bool, ssoCipher *secret.Cipher, ssoClient *http.Client, verifier *turnstile.Verifier, affiliateProgram *affiliates.Service) (*server, error) {
	oauthCfg, err := coreoauth.LoadConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load oauth config: %w", err)
	}
	logExternalProviders(ctx, oauthCfg)

	service, err := coreauth.NewService(ctx, pgRO, pgW, jwtKey, publisher, oauthCfg, demoEnabled)
	if err != nil {
		return nil, err
	}

	s := &server{
		service:    service.WithSSOConnections(ssoCipher, ssoClient),
		oauthCfg:   oauthCfg,
		affiliates: affiliateProgram,
	}
	// A nil *Verifier stored in the interface would not compare equal to nil.
	if verifier != nil {
		s.turnstile = verifier
	}
	return s, nil
}

// Without this, a half-finished config rollout looks like a healthy boot.
func logExternalProviders(ctx context.Context, cfg coreoauth.Config) {
	ids := make([]string, 0, len(cfg.Providers))
	for _, provider := range cfg.Providers {
		ids = append(ids, provider.ID)
	}
	if len(ids) == 0 {
		msg := "no external sign-in providers configured"
		if os.Getenv(legacyGoogleClientIDVar) != "" {
			msg += "; " + legacyGoogleClientIDVar + " is set but no longer read: move Google into PUG_CONFIG_FILE"
		}
		slog.WarnContext(ctx, msg)
		return
	}
	slog.InfoContext(ctx, "external sign-in providers configured", slog.Any("provider_ids", ids))
}

// Removed in favour of PUG_CONFIG_FILE; kept only to warn operators mid-migration.
const legacyGoogleClientIDVar = "PUG_OAUTH_GOOGLE_CLIENT_ID"

var authProviderTypes = map[coreoauth.ProviderType]authv1.AuthProviderType{
	coreoauth.ProviderTypeOIDC: authv1.AuthProviderType_AUTH_PROVIDER_TYPE_OIDC,
}

func (s *server) GetAuthConfig(
	context.Context,
	*connect.Request[authv1.GetAuthConfigRequest],
) (*connect.Response[authv1.GetAuthConfigResponse], error) {
	resp := authv1.GetAuthConfigResponse_builder{Providers: toRPCProviders(s.oauthCfg.Providers)}.Build()
	if s.turnstile != nil {
		resp.SetTurnstileSiteKey(s.turnstile.SiteKey())
	}
	return connect.NewResponse(resp), nil
}

func (s *server) checkTurnstile(ctx context.Context, token string) error {
	if s.turnstile == nil {
		return nil
	}
	err := s.turnstile.Verify(ctx, token)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, turnstile.ErrRejected):
		return apperr.PermissionDenied(apperr.ReasonTurnstileFailed, "verification failed, try again")
	case ctx.Err() != nil:
		return rpc.ConnectCtxErr(ctx.Err())
	default:
		return apperr.Unavailable(apperr.ReasonTurnstileUnavailable, "verification is unavailable, try again shortly")
	}
}

func toRPCProviders(providers []coreoauth.ProviderConfig) []*authv1.AuthProviderConfig {
	out := make([]*authv1.AuthProviderConfig, 0, len(providers))
	for _, provider := range providers {
		if p := toRPCProvider(provider); p != nil {
			out = append(out, p)
		}
	}
	return out
}

func toRPCSignInProviders(providers []coreauth.SignInProvider) []*authv1.AuthProviderConfig {
	out := make([]*authv1.AuthProviderConfig, 0, len(providers))
	for _, provider := range providers {
		p := toRPCProvider(provider.Config)
		if p == nil {
			continue
		}
		if provider.ConnectionID != "" {
			p.ClearId()
			p.SetConnectionId(provider.ConnectionID)
		}
		out = append(out, p)
	}
	return out
}

func toRPCProvider(provider coreoauth.ProviderConfig) *authv1.AuthProviderConfig {
	providerType, ok := authProviderTypes[provider.Type]
	// A type the browser has no flow for must not render a sign-in button.
	if !ok {
		return nil
	}
	return authv1.AuthProviderConfig_builder{
		Id:          proto.String(provider.ID),
		Type:        providerType.Enum(),
		DisplayName: proto.String(provider.DisplayName),
		ClientId:    proto.String(provider.ClientID),
		IssuerUrl:   proto.String(provider.IssuerURL),
		Scopes:      provider.Scopes,
	}.Build()
}

func (s *server) DiscoverSignIn(
	ctx context.Context,
	req *connect.Request[authv1.DiscoverSignInRequest],
) (*connect.Response[authv1.DiscoverSignInResponse], error) {
	d, err := s.service.DiscoverSignIn(ctx, req.Msg.GetEmail())
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return connect.NewResponse(authv1.DiscoverSignInResponse_builder{
		Domain:     proto.String(d.Domain),
		Providers:  toRPCSignInProviders(d.Providers),
		RequireSso: proto.Bool(d.RequireSSO),
	}.Build()), nil
}

// ssoRequiredError maps a Require SSO refusal to code, with the providers that can
// sign the domain in. It returns nil for any other error.
func (s *server) ssoRequiredError(ctx context.Context, err error, code connect.Code) error {
	ssoErr, ok := errors.AsType[*coreorgs.SSORequiredError](err)
	if !ok {
		return nil
	}
	// A failed lookup was recorded where it happened. The refusal still goes out, because a
	// refused refresh has already revoked the session.
	found, lookupErr := s.service.ProvidersFor(ctx, ssoErr.Domain)
	providers := toRPCSignInProviders(found)
	// Nobody on the domain can sign in until the config is fixed or the operator runs
	// `pug domains unenforce`, and the refusal alone looks routine.
	if len(providers) == 0 && lookupErr == nil {
		noProvider := fmt.Errorf("no configured provider can sign in %s, which requires SSO", ssoErr.Domain)
		slog.ErrorContext(ctx, "domain requires sso but no provider can sign it in", slogx.Error(noProvider), slog.String("domain", ssoErr.Domain))
		telemetry.RecordError(ctx, noProvider)
	}
	return apperr.Err(code, apperr.ReasonSSORequired, ssoErr.Domain+" accounts sign in through SSO",
		apperr.Detail(authv1.SSORequired_builder{
			Domain:    proto.String(ssoErr.Domain),
			Providers: providers,
			Invite:    proto.Bool(ssoErr.Invite),
		}.Build()))
}

func (s *server) SignInWithEmail(
	ctx context.Context,
	req *connect.Request[authv1.SignInWithEmailRequest],
) (*connect.Response[authv1.SignInWithEmailResponse], error) {
	if err := s.checkTurnstile(ctx, req.Msg.GetTurnstileToken()); err != nil {
		return nil, err
	}
	session, err := s.service.SignInWithEmail(ctx, req.Msg.GetEmail(), req.Msg.GetPassword())
	if err != nil {
		if ssoErr := s.ssoRequiredError(ctx, err, connect.CodeFailedPrecondition); ssoErr != nil {
			return nil, ssoErr
		}
		if errors.Is(err, coreauth.ErrInvalidCredentials) {
			return nil, apperr.Unauthenticated(apperr.ReasonInvalidCredentials, "invalid credentials")
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return connect.NewResponse(authv1.SignInWithEmailResponse_builder{
		Token:        &session.AccessToken,
		RefreshToken: &session.RefreshToken,
	}.Build()), nil
}

func (s *server) RequestMagicLink(
	ctx context.Context,
	req *connect.Request[authv1.RequestMagicLinkRequest],
) (*connect.Response[authv1.RequestMagicLinkResponse], error) {
	if err := s.checkTurnstile(ctx, req.Msg.GetTurnstileToken()); err != nil {
		return nil, err
	}
	if err := s.service.RequestMagicLink(ctx, req.Msg.GetEmail(), req.Msg.GetLanguage()); err != nil {
		if ssoErr := s.ssoRequiredError(ctx, err, connect.CodeFailedPrecondition); ssoErr != nil {
			return nil, ssoErr
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return connect.NewResponse(&authv1.RequestMagicLinkResponse{}), nil
}

func (s *server) DescribeMagicLink(
	ctx context.Context,
	req *connect.Request[authv1.DescribeMagicLinkRequest],
) (*connect.Response[authv1.DescribeMagicLinkResponse], error) {
	link, err := s.service.DescribeMagicLink(ctx, req.Msg.GetToken())
	if err != nil {
		return nil, magicLinkError(err)
	}
	msg := authv1.DescribeMagicLinkResponse_builder{Email: &link.Email}.Build()
	if invite := link.Invite; invite != nil {
		msg.SetInvitation(authv1.MagicLinkInvitation_builder{
			OrgId:              &invite.OrgID,
			OrgDisplayName:     &invite.OrgDisplayName,
			InviterDisplayName: &invite.InviterDisplayName,
			InviterEmail:       &invite.InviterEmail,
		}.Build())
	}
	res := connect.NewResponse(msg)
	res.Header().Set("Cache-Control", "no-store")
	return res, nil
}

func magicLinkError(err error) error {
	if errors.Is(err, coreauth.ErrInvalidToken) {
		return apperr.Invalid(apperr.ReasonInvalidToken, "invalid or expired link")
	}
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func (s *server) CompleteMagicLink(
	ctx context.Context,
	req *connect.Request[authv1.CompleteMagicLinkRequest],
) (*connect.Response[authv1.CompleteMagicLinkResponse], error) {
	session, err := s.service.CompleteMagicLink(ctx, req.Msg.GetToken(), req.Msg.GetTimezone(), s.affiliates.Referral(req.Msg.GetAffiliateReferral()))
	if err != nil {
		if ssoErr := s.ssoRequiredError(ctx, err, connect.CodeFailedPrecondition); ssoErr != nil {
			return nil, ssoErr
		}
		return nil, magicLinkError(err)
	}
	return connect.NewResponse(authv1.CompleteMagicLinkResponse_builder{
		Token:        &session.AccessToken,
		RefreshToken: &session.RefreshToken,
		JoinedOrgIds: session.JoinedOrgIDs,
	}.Build()), nil
}

func (s *server) CompleteOIDCSignIn(
	ctx context.Context,
	req *connect.Request[authv1.CompleteOIDCSignInRequest],
) (*connect.Response[authv1.CompleteOIDCSignInResponse], error) {
	// A connection's code must come back on its own callback path (sso.md rule 8). This
	// backs the app's check: the server sees only the redirect_uri it is sent.
	callbackPath := "/oauth/callback"
	if id := req.Msg.GetConnectionId(); id != "" {
		callbackPath += "/" + id
	}
	redirectURI, err := validateOIDCRedirectURI(req.Msg.GetRedirectUri(), req.Header().Get("Origin"), callbackPath)
	if err != nil {
		slog.WarnContext(ctx, "rejected oidc redirect uri", slogx.Error(err),
			slog.String("redirect_uri", req.Msg.GetRedirectUri()),
			slog.String("origin", req.Header().Get("Origin")))
		return nil, apperr.Invalid(apperr.ReasonInvalidArgument, "invalid oauth redirect URI") // apperr:exempt
	}

	code := coreoauth.AuthorizationCode{
		Code:         req.Msg.GetCode(),
		CodeVerifier: req.Msg.GetCodeVerifier(),
		RedirectURI:  redirectURI,
		Nonce:        req.Msg.GetNonce(),
	}
	referral := s.affiliates.Referral(req.Msg.GetAffiliateReferral())
	var session coreauth.Session
	if req.Msg.GetConnectionId() != "" {
		session, err = s.service.CompleteConnectionSignIn(ctx, req.Msg.GetConnectionId(), code, req.Msg.GetInviteToken(), req.Msg.GetTimezone(), referral)
	} else {
		session, err = s.service.CompleteOIDCSignIn(ctx, coreoauth.ProviderName(req.Msg.GetProviderId()), code, req.Msg.GetInviteToken(), req.Msg.GetTimezone(), referral)
	}
	if err != nil {
		if ssoErr := s.ssoRequiredError(ctx, err, connect.CodeFailedPrecondition); ssoErr != nil {
			return nil, ssoErr
		}
		return nil, mapOAuthHandlerError(err)
	}
	return connect.NewResponse(authv1.CompleteOIDCSignInResponse_builder{
		Token:        &session.AccessToken,
		RefreshToken: &session.RefreshToken,
		JoinedOrgIds: session.JoinedOrgIDs,
	}.Build()), nil
}

func validateOIDCRedirectURI(rawRedirectURI, requestOrigin, callbackPath string) (string, error) {
	redirectURI, err := url.Parse(rawRedirectURI)
	if err != nil || redirectURI.Scheme == "" || redirectURI.Host == "" || redirectURI.User != nil || redirectURI.RawQuery != "" || redirectURI.Fragment != "" {
		return "", errors.New("redirect URI must be absolute and have no credentials, query, or fragment")
	}
	localhost := redirectURI.Hostname() == "localhost" || redirectURI.Hostname() == "127.0.0.1" || redirectURI.Hostname() == "::1"
	if redirectURI.Scheme != "https" && (redirectURI.Scheme != "http" || !localhost) {
		return "", errors.New("redirect URI must use HTTPS except on localhost")
	}
	if redirectURI.Path != callbackPath {
		return "", errors.New("unexpected callback path")
	}

	if requestOrigin != "" {
		origin, err := url.Parse(requestOrigin)
		if err != nil || origin.Scheme == "" || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
			return "", errors.New("invalid request origin")
		}
		if !sameOrigin(origin, redirectURI) {
			return "", errors.New("request origin does not match redirect URI")
		}
	}
	return redirectURI.String(), nil
}

func sameOrigin(left, right *url.URL) bool {
	return strings.EqualFold(left.Scheme, right.Scheme) &&
		strings.EqualFold(left.Hostname(), right.Hostname()) &&
		effectivePort(left) == effectivePort(right)
}

func effectivePort(value *url.URL) string {
	if port := value.Port(); port != "" {
		return port
	}
	switch strings.ToLower(value.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func (s *server) RefreshSession(
	ctx context.Context,
	req *connect.Request[authv1.RefreshSessionRequest],
) (*connect.Response[authv1.RefreshSessionResponse], error) {
	session, err := s.service.RefreshSession(ctx, req.Msg.GetRefreshToken())
	if err != nil {
		// Unauthenticated, because the frontend ends a session only on that code.
		if ssoErr := s.ssoRequiredError(ctx, err, connect.CodeUnauthenticated); ssoErr != nil {
			return nil, ssoErr
		}
		if errors.Is(err, coreauth.ErrInvalidToken) {
			// Refresh failed, so the client must sign in again. Unauthenticated (not
			// InvalidArgument) so the FE's existing 401 handling clears the session.
			return nil, apperr.Unauthenticated(apperr.ReasonInvalidToken, "session expired")
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return connect.NewResponse(authv1.RefreshSessionResponse_builder{
		Token:        &session.AccessToken,
		RefreshToken: &session.RefreshToken,
	}.Build()), nil
}

func (s *server) SignOut(
	ctx context.Context,
	req *connect.Request[authv1.SignOutRequest],
) (*connect.Response[authv1.SignOutResponse], error) {
	if err := s.service.RevokeSession(ctx, req.Msg.GetRefreshToken()); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return connect.NewResponse(&authv1.SignOutResponse{}), nil
}

func (s *server) DemoSignIn(
	ctx context.Context,
	_ *connect.Request[authv1.DemoSignInRequest],
) (*connect.Response[authv1.DemoSignInResponse], error) {
	demo, err := s.service.DemoSignIn(ctx)
	if err != nil {
		if errors.Is(err, coreauth.ErrDemoUnavailable) {
			// Disabled (PUG_DEMO_ENABLED off) or the demo account isn't seeded.
			// Unavailable, not Unauthenticated: there are no credentials to be wrong.
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("demo sign-in is not available"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return connect.NewResponse(authv1.DemoSignInResponse_builder{
		Token:        &demo.Session.AccessToken,
		RefreshToken: &demo.Session.RefreshToken,
		ProjectId:    &demo.ProjectID,
	}.Build()), nil
}

func mapOAuthHandlerError(err error) error {
	switch {
	case errors.Is(err, coreoauth.ErrOAuthProviderDisabled):
		return apperr.Invalid(apperr.ReasonOAuthProviderDisabled, "oauth provider is not configured")
	case errors.Is(err, coreoauth.ErrUnverifiedEmail):
		// Generic reason intentional: no distinct client action for an unverified IdP
		// email (rare edge), so it maps to plain InvalidArgument.
		return apperr.Invalid(apperr.ReasonInvalidArgument, "email not verified by identity provider") // apperr:exempt
	case errors.Is(err, coreoauth.ErrEmailNotOnConnection):
		return apperr.PermissionDenied(apperr.ReasonSSOConnectionDomainMismatch, "this SSO connection can't sign in that account")
	case errors.Is(err, coreoauth.ErrNonASCIIEmail):
		return apperr.Invalid(apperr.ReasonInvalidArgument, "email addresses with non-ASCII characters are not supported") // apperr:exempt
	case errors.Is(err, coreoauth.ErrProviderUnavailable):
		return apperr.Unavailable(apperr.ReasonOAuthProviderUnavailable, "oauth provider is temporarily unavailable")
	case errors.Is(err, coreauth.ErrInvalidToken):
		return apperr.Invalid(apperr.ReasonInvalidToken, "invalid or expired invite")
	case errors.Is(err, coreauth.ErrInviteWrongEmail):
		return apperr.PermissionDenied(apperr.ReasonInvitationWrongEmail, "this invite was sent to another email address")
	case errors.Is(err, coreoauth.ErrInvalidCredential):
		// A failed/expired credential is an authentication failure, not a
		// malformed request; return Unauthenticated so clients prompt re-auth
		// (mirrors SignInWithEmail). Message stays vague for anti-enumeration.
		return apperr.Unauthenticated(apperr.ReasonOAuthCredentialInvalid, "oauth sign-in failed")
	default:
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
}
