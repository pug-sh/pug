package auth

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/core/affiliates"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coreoauth "github.com/pug-sh/pug/internal/core/auth/oauth"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/deps/turnstile"
	authv1 "github.com/pug-sh/pug/internal/gen/proto/public/auth/v1"
	"google.golang.org/protobuf/proto"
)

// fakeAuthService satisfies authService so the handler's error mapping can be
// unit-tested without a database. Only the methods under test return errors.
type fakeAuthService struct {
	signInErr       error
	magicLinkErr    error
	describeErr     error
	completeErr     error
	completeOIDCErr error
	refreshErr      error
	revokeErr       error
	demoSession     coreauth.DemoSession
	demoErr         error
	onOIDC          func(coreoauth.ProviderName, coreoauth.AuthorizationCode)
	oidcInvite      *string
	session         coreauth.Session
	cfg             coreoauth.Config
	// Set, they replace the providers cfg would give.
	providers    []coreauth.SignInProvider
	providersErr error
	onConnection func(connectionID string)
	onEmail      func()
	discovery    coreauth.SignInDiscovery
	// Set, it receives the affiliate referral each sign-in was given.
	referral *string
	// Set, it receives the language a magic link was asked for in.
	language *string
}

func (f fakeAuthService) gotReferral(referral string) {
	if f.referral != nil {
		*f.referral = referral
	}
}

func (f fakeAuthService) SignInWithEmail(context.Context, string, string) (coreauth.Session, error) {
	if f.onEmail != nil {
		f.onEmail()
	}
	return coreauth.Session{}, f.signInErr
}
func (f fakeAuthService) RequestMagicLink(_ context.Context, _, language string) error {
	if f.onEmail != nil {
		f.onEmail()
	}
	if f.language != nil {
		*f.language = language
	}
	return f.magicLinkErr
}
func (f fakeAuthService) DescribeMagicLink(context.Context, string) (coreauth.MagicLink, error) {
	return coreauth.MagicLink{}, f.describeErr
}
func (f fakeAuthService) CompleteMagicLink(_ context.Context, _, _, referral string) (coreauth.Session, error) {
	f.gotReferral(referral)
	return f.session, f.completeErr
}
func (f fakeAuthService) CompleteOIDCSignIn(_ context.Context, provider coreoauth.ProviderName, code coreoauth.AuthorizationCode, inviteToken, _, referral string) (coreauth.Session, error) {
	f.gotReferral(referral)
	if f.onOIDC != nil {
		f.onOIDC(provider, code)
	}
	if f.oidcInvite != nil {
		*f.oidcInvite = inviteToken
	}
	return f.session, f.completeOIDCErr
}
func (f fakeAuthService) CompleteConnectionSignIn(_ context.Context, connectionID string, _ coreoauth.AuthorizationCode, _, _, referral string) (coreauth.Session, error) {
	f.gotReferral(referral)
	if f.onConnection != nil {
		f.onConnection(connectionID)
	}
	return f.session, f.completeOIDCErr
}
func (f fakeAuthService) DiscoverSignIn(context.Context, string) (coreauth.SignInDiscovery, error) {
	return f.discovery, nil
}
func (f fakeAuthService) ProvidersFor(_ context.Context, domain string) ([]coreauth.SignInProvider, error) {
	if f.providers != nil || f.providersErr != nil {
		return f.providers, f.providersErr
	}
	var out []coreauth.SignInProvider
	for _, p := range f.cfg.ProvidersFor(domain) {
		out = append(out, coreauth.SignInProvider{Config: p})
	}
	return out, nil
}
func (f fakeAuthService) RefreshSession(context.Context, string) (coreauth.Session, error) {
	return coreauth.Session{}, f.refreshErr
}
func (f fakeAuthService) RevokeSession(context.Context, string) error {
	return f.revokeErr
}
func (f fakeAuthService) DemoSignIn(context.Context) (coreauth.DemoSession, error) {
	return f.demoSession, f.demoErr
}

// TestSignInCredentialErrorMapping drives the real handler with a service that
// returns ErrInvalidCredentials and asserts it maps to the single, non-enumerating
// ReasonInvalidCredentials. Because it calls s.SignInWithEmail (not a copy of the
// mapping logic), a regression that distinguished "no such user" from "wrong
// password" would actually fail this test.
func TestSignInCredentialErrorMapping(t *testing.T) {
	s := &server{service: fakeAuthService{signInErr: coreauth.ErrInvalidCredentials}}

	_, err := s.SignInWithEmail(context.Background(), connect.NewRequest(&authv1.SignInWithEmailRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}

	var ae *apperr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("expected *apperr.Error, got %T", err)
	}
	if ae.Code() != connect.CodeUnauthenticated {
		t.Errorf("code = %v, want Unauthenticated", ae.Code())
	}
	if ae.Reason() != apperr.ReasonInvalidCredentials {
		t.Errorf("reason = %q, want %q", ae.Reason(), apperr.ReasonInvalidCredentials)
	}
	// Anti-enumeration: no reason may distinguish account existence from a bad password.
	if ae.Reason() == "EMAIL_NOT_FOUND" || ae.Reason() == "WRONG_PASSWORD" {
		t.Errorf("reason %q breaks anti-enumeration: must not distinguish user-not-found from wrong-password", ae.Reason())
	}
}

// TestCompleteMagicLinkInvalidTokenMapping pins that an invalid/expired magic-link
// token maps to apperr Invalid / ReasonInvalidToken (CodeInvalidArgument), not a
// CodeInternal.
func TestCompleteMagicLinkInvalidTokenMapping(t *testing.T) {
	s := &server{service: fakeAuthService{completeErr: coreauth.ErrInvalidToken}}

	_, err := s.CompleteMagicLink(context.Background(), connect.NewRequest(&authv1.CompleteMagicLinkRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}

	var ae *apperr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("expected *apperr.Error, got %T", err)
	}
	if ae.Code() != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", ae.Code())
	}
	if ae.Reason() != apperr.ReasonInvalidToken {
		t.Errorf("reason = %q, want %q", ae.Reason(), apperr.ReasonInvalidToken)
	}
}

func TestMagicLinkInternalErrorDoesNotLeak(t *testing.T) {
	leak := errors.New("db exploded with secret detail")
	s := &server{service: fakeAuthService{describeErr: leak, completeErr: leak}}
	_, looked := s.DescribeMagicLink(t.Context(), connect.NewRequest(&authv1.DescribeMagicLinkRequest{}))
	_, used := s.CompleteMagicLink(t.Context(), connect.NewRequest(&authv1.CompleteMagicLinkRequest{}))
	for name, err := range map[string]error{"DescribeMagicLink": looked, "CompleteMagicLink": used} {
		ce, ok := errors.AsType[*connect.Error](err)
		if !ok || ce.Code() != connect.CodeInternal || ce.Message() != "internal error" {
			t.Errorf("%s: err = %v, want CodeInternal and nothing but \"internal error\"", name, err)
		}
	}
}

// Drives the real handler for every sentinel it maps. ErrProviderUnavailable in
// particular must stay Unavailable: collapsing it into the default would tell a
// user their credential was bad during an IdP outage.
func TestCompleteOIDCErrorMapping(t *testing.T) {
	for _, tt := range []struct {
		name   string
		err    error
		code   connect.Code
		reason apperr.Reason
	}{
		{"invalid credential", coreoauth.ErrInvalidCredential, connect.CodeUnauthenticated, apperr.ReasonOAuthCredentialInvalid},
		{"provider disabled", coreoauth.ErrOAuthProviderDisabled, connect.CodeInvalidArgument, apperr.ReasonOAuthProviderDisabled},
		{"unverified email", coreoauth.ErrUnverifiedEmail, connect.CodeInvalidArgument, apperr.ReasonInvalidArgument},
		{"non-ASCII email", coreoauth.ErrNonASCIIEmail, connect.CodeInvalidArgument, apperr.ReasonInvalidArgument},
		{"provider unavailable", coreoauth.ErrProviderUnavailable, connect.CodeUnavailable, apperr.ReasonOAuthProviderUnavailable},
		{"invalid invite", coreauth.ErrInvalidToken, connect.CodeInvalidArgument, apperr.ReasonInvalidToken},
		{"invite for another email", coreauth.ErrInviteWrongEmail, connect.CodePermissionDenied, apperr.ReasonInvitationWrongEmail},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &server{service: fakeAuthService{completeOIDCErr: tt.err}}

			_, err := s.CompleteOIDCSignIn(context.Background(), validCompleteOIDCRequest())
			var ae *apperr.Error
			if !errors.As(err, &ae) {
				t.Fatalf("expected *apperr.Error, got %T (%v)", err, err)
			}
			if ae.Code() != tt.code {
				t.Errorf("code = %v, want %v", ae.Code(), tt.code)
			}
			if ae.Reason() != tt.reason {
				t.Errorf("reason = %q, want %q", ae.Reason(), tt.reason)
			}
		})
	}
}

func TestCompleteOIDCInternalErrorDoesNotLeak(t *testing.T) {
	s := &server{service: fakeAuthService{completeOIDCErr: coreoauth.ErrIdentityResolutionFailed}}

	_, err := s.CompleteOIDCSignIn(context.Background(), validCompleteOIDCRequest())
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("code = %v, want Internal", connect.CodeOf(err))
	}
	if strings.Contains(err.Error(), coreoauth.ErrIdentityResolutionFailed.Error()) {
		t.Errorf("sentinel leaked to client: %v", err)
	}
}

func validCompleteOIDCRequest() *connect.Request[authv1.CompleteOIDCSignInRequest] {
	req := connect.NewRequest(authv1.CompleteOIDCSignInRequest_builder{
		ProviderId:   proto.String("company_sso"),
		Code:         proto.String("authorization-code"),
		CodeVerifier: proto.String("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~"),
		RedirectUri:  proto.String("https://pug.example.com/oauth/callback"),
		Nonce:        proto.String("request-nonce"),
	}.Build())
	req.Header().Set("Origin", "https://pug.example.com")
	return req
}

func TestCompleteOIDCForwardsAuthorizationCodeValues(t *testing.T) {
	var gotProvider coreoauth.ProviderName
	var gotCode coreoauth.AuthorizationCode
	var gotInvite string
	s := &server{service: fakeAuthService{onOIDC: func(provider coreoauth.ProviderName, code coreoauth.AuthorizationCode) {
		gotProvider, gotCode = provider, code
	}, oidcInvite: &gotInvite}}
	req := validCompleteOIDCRequest()
	req.Msg.SetInviteToken("invite-token")

	if _, err := s.CompleteOIDCSignIn(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if gotProvider != "company_sso" || gotCode.Code != "authorization-code" || gotCode.CodeVerifier != "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~" || gotCode.RedirectURI != "https://pug.example.com/oauth/callback" || gotCode.Nonce != "request-nonce" {
		t.Fatalf("provider = %q, code = %+v", gotProvider, gotCode)
	}
	if gotInvite != "invite-token" {
		t.Fatalf("invite token = %q", gotInvite)
	}
}

// Every refused path carries the domain and the providers that can sign it in, so the
// frontend can offer them. Refresh is Unauthenticated: the frontend ends a session only
// on that code.
func TestSSORequiredMapping(t *testing.T) {
	cfg := coreoauth.Config{Providers: []coreoauth.ProviderConfig{
		{ID: "google", Type: coreoauth.ProviderTypeOIDC, DisplayName: "Google", ClientID: "g", IssuerURL: "https://accounts.google.com"},
		{ID: "okta", Type: coreoauth.ProviderTypeOIDC, DisplayName: "Acme SSO", ClientID: "o", IssuerURL: "https://acme.okta.com", EmailDomains: []string{"acme.com"}},
		{ID: "other", Type: coreoauth.ProviderTypeOIDC, DisplayName: "Other", ClientID: "x", IssuerURL: "https://login.example.com"},
	}}
	for _, tt := range []struct {
		domain    string
		invite    bool
		providers []string
	}{
		{"acme.com", true, []string{"okta"}},
		{"globex.com", false, []string{"google"}},
	} {
		refused := &coreorgs.SSORequiredError{Domain: tt.domain, Invite: tt.invite}
		s := &server{service: fakeAuthService{
			cfg:       cfg,
			signInErr: refused, magicLinkErr: refused, completeErr: refused, completeOIDCErr: refused, refreshErr: refused,
		}}
		for name, call := range map[string]func() error{
			"SignInWithEmail": func() error {
				_, err := s.SignInWithEmail(context.Background(), connect.NewRequest(&authv1.SignInWithEmailRequest{}))
				return err
			},
			"RequestMagicLink": func() error {
				_, err := s.RequestMagicLink(context.Background(), connect.NewRequest(&authv1.RequestMagicLinkRequest{}))
				return err
			},
			"CompleteMagicLink": func() error {
				_, err := s.CompleteMagicLink(context.Background(), connect.NewRequest(&authv1.CompleteMagicLinkRequest{}))
				return err
			},
			"CompleteOIDCSignIn": func() error {
				_, err := s.CompleteOIDCSignIn(context.Background(), validCompleteOIDCRequest())
				return err
			},
			"RefreshSession": func() error {
				_, err := s.RefreshSession(context.Background(), connect.NewRequest(&authv1.RefreshSessionRequest{}))
				return err
			},
		} {
			want := connect.CodeFailedPrecondition
			if name == "RefreshSession" {
				want = connect.CodeUnauthenticated
			}
			err := call()
			ae, ok := errors.AsType[*apperr.Error](err)
			if !ok || ae.Code() != want || ae.Reason() != apperr.ReasonSSORequired {
				t.Fatalf("%s(%s): err = %v, want %v / SSO_REQUIRED", name, tt.domain, err, want)
			}
			var detail *authv1.SSORequired
			for _, d := range ae.Details() {
				if sr, ok := d.(*authv1.SSORequired); ok {
					detail = sr
				}
			}
			var ids []string
			for _, p := range detail.GetProviders() {
				ids = append(ids, p.GetId())
			}
			if detail.GetDomain() != tt.domain || detail.GetInvite() != tt.invite || !slices.Equal(ids, tt.providers) {
				t.Fatalf("%s(%s): detail = %v, want invite %v and providers %v", name, tt.domain, detail, tt.invite, tt.providers)
			}
		}
	}
}

// A domain no configured provider can sign in is still refused, with none to offer.
func TestSSORequiredWithNoProviderForTheDomain(t *testing.T) {
	cfg := coreoauth.Config{Providers: []coreoauth.ProviderConfig{
		{ID: "okta", Type: coreoauth.ProviderTypeOIDC, DisplayName: "Acme SSO", ClientID: "o", IssuerURL: "https://acme.okta.com", EmailDomains: []string{"acme.com"}},
	}}
	s := &server{service: fakeAuthService{cfg: cfg, signInErr: &coreorgs.SSORequiredError{Domain: "globex.com"}}}
	_, err := s.SignInWithEmail(context.Background(), connect.NewRequest(&authv1.SignInWithEmailRequest{}))
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Reason() != apperr.ReasonSSORequired {
		t.Fatalf("err = %v, want SSO_REQUIRED", err)
	}
	detail, ok := ae.Details()[0].(*authv1.SSORequired)
	if !ok || detail.GetDomain() != "globex.com" || len(detail.GetProviders()) != 0 {
		t.Fatalf("details = %v, want globex.com with no providers", ae.Details())
	}
}

// The detail lists the domain's connection by connection_id. A failed lookup still
// refuses with the same code, because a refused refresh has already revoked the session.
func TestSSORequiredWithAConnection(t *testing.T) {
	refused := &coreorgs.SSORequiredError{Domain: "acme.com"}
	conn := coreauth.SignInProvider{ConnectionID: "db0bnpqvh7le8fq2jqug", Config: coreoauth.ProviderConfig{
		Type: coreoauth.ProviderTypeOIDC, DisplayName: "Acme SSO", ClientID: "c", IssuerURL: "https://acme.okta.com",
	}}
	s := &server{service: fakeAuthService{refreshErr: refused, providers: []coreauth.SignInProvider{conn}}}
	_, err := s.RefreshSession(context.Background(), connect.NewRequest(&authv1.RefreshSessionRequest{}))
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("err = %v, want Unauthenticated", err)
	}
	p := ae.Details()[0].(*authv1.SSORequired).GetProviders()
	if len(p) != 1 || p[0].GetConnectionId() != "db0bnpqvh7le8fq2jqug" || p[0].HasId() {
		t.Fatalf("providers = %v, want the connection", p)
	}

	s = &server{service: fakeAuthService{refreshErr: refused, providersErr: errors.New("db down")}}
	_, err = s.RefreshSession(context.Background(), connect.NewRequest(&authv1.RefreshSessionRequest{}))
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code() != connect.CodeUnauthenticated || ae.Reason() != apperr.ReasonSSORequired {
		t.Fatalf("failed lookup: err = %v, want Unauthenticated / SSO_REQUIRED", err)
	}
}

func TestCompleteOIDCRejectsMismatchedRedirectOrigin(t *testing.T) {
	// onOIDC fails the test so a refactor that validated *after* the exchange,
	// minting a session for an attacker-controlled redirect, can't stay green.
	s := &server{service: fakeAuthService{onOIDC: func(coreoauth.ProviderName, coreoauth.AuthorizationCode) {
		t.Fatal("service must not be called for a rejected redirect URI")
	}}}
	req := connect.NewRequest(authv1.CompleteOIDCSignInRequest_builder{RedirectUri: proto.String("https://pug.example.com/oauth/callback")}.Build())
	req.Header().Set("Origin", "https://attacker.example.com")

	_, err := s.CompleteOIDCSignIn(context.Background(), req)
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeInvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
}

func TestValidateOIDCRedirectURI(t *testing.T) {
	for _, tt := range []struct {
		name     string
		redirect string
		origin   string
		valid    bool
	}{
		{"remote https", "https://pug.example.com/oauth/callback", "https://pug.example.com", true},
		{"explicit default redirect port", "https://pug.example.com:443/oauth/callback", "https://pug.example.com", true},
		{"explicit default origin port", "https://pug.example.com/oauth/callback", "https://pug.example.com:443", true},
		{"localhost http", "http://localhost:3000/oauth/callback", "http://localhost:3000", true},
		{"remote http", "http://pug.example.com/oauth/callback", "http://pug.example.com", false},
		{"wrong path", "https://pug.example.com/other", "https://pug.example.com", false},
		{"query", "https://pug.example.com/oauth/callback?next=evil", "https://pug.example.com", false},
		{"origin mismatch", "https://pug.example.com/oauth/callback", "https://attacker.example.com", false},
		// A non-browser caller omits Origin entirely; the IdP's registered
		// redirect URI, not this check, is what pins the host.
		{"absent origin", "https://pug.example.com/oauth/callback", "", true},
		{"malformed origin", "https://pug.example.com/oauth/callback", "https://pug.example.com/path", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := validateOIDCRedirectURI(tt.redirect, tt.origin, "/oauth/callback")
			if (err == nil) != tt.valid {
				t.Fatalf("err = %v, valid = %v", err, tt.valid)
			}
		})
	}
}

func TestGetAuthConfigReturnsOnlyPublicProviderSettings(t *testing.T) {
	s := &server{oauthCfg: coreoauth.Config{Providers: []coreoauth.ProviderConfig{
		{
			ID:           "google",
			Type:         coreoauth.ProviderTypeOIDC,
			DisplayName:  "Google",
			ClientID:     "google-client",
			ClientSecret: "must-never-be-returned",
			IssuerURL:    "https://accounts.google.com",
			Scopes:       []string{"openid", "profile", "email"},
		},
		{
			ID:          "company_sso",
			Type:        coreoauth.ProviderTypeOIDC,
			DisplayName: "Company SSO",
			ClientID:    "pug",
			IssuerURL:   "https://login.example.com/realms/main",
			Scopes:      []string{"openid", "profile", "email"},
		},
	}}}

	response, err := s.GetAuthConfig(context.Background(), connect.NewRequest(&authv1.GetAuthConfigRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	providers := response.Msg.GetProviders()
	if len(providers) != 2 {
		t.Fatalf("providers = %d, want 2", len(providers))
	}
	google, oidc := providers[0], providers[1]
	if google.GetId() != "google" || google.GetDisplayName() != "Google" || google.GetClientId() != "google-client" || google.GetIssuerUrl() != "https://accounts.google.com" || google.GetType() != authv1.AuthProviderType_AUTH_PROVIDER_TYPE_OIDC {
		t.Fatalf("google provider = %+v", google)
	}
	if oidc.GetId() != "company_sso" || oidc.GetDisplayName() != "Company SSO" || oidc.GetType() != authv1.AuthProviderType_AUTH_PROVIDER_TYPE_OIDC {
		t.Fatalf("oidc provider = %+v", oidc)
	}
	if oidc.GetClientId() != "pug" || oidc.GetIssuerUrl() == "" || strings.Join(oidc.GetScopes(), " ") != "openid profile email" {
		t.Fatalf("public browser settings missing: %+v", oidc)
	}
}

func TestCompleteOIDCUnverifiedEmailMapping(t *testing.T) {
	s := &server{service: fakeAuthService{completeOIDCErr: coreoauth.ErrUnverifiedEmail}}

	_, err := s.CompleteOIDCSignIn(context.Background(), validCompleteOIDCRequest())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("expected *apperr.Error, got %T", err)
	}
	if ae.Code() != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", ae.Code())
	}
	if ae.Reason() != apperr.ReasonInvalidArgument {
		t.Errorf("reason = %q, want %q", ae.Reason(), apperr.ReasonInvalidArgument)
	}
}

// TestRefreshSessionInvalidTokenMapping pins that an invalid/expired/revoked/reused
// refresh token maps to Unauthenticated / ReasonInvalidToken, deliberately
// DIFFERENT from CompleteMagicLink (which maps the same sentinel to InvalidArgument),
// because the FE's 401 handler is what clears the session on a failed refresh.
func TestRefreshSessionInvalidTokenMapping(t *testing.T) {
	s := &server{service: fakeAuthService{refreshErr: coreauth.ErrInvalidToken}}

	_, err := s.RefreshSession(context.Background(), connect.NewRequest(&authv1.RefreshSessionRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("expected *apperr.Error, got %T", err)
	}
	if ae.Code() != connect.CodeUnauthenticated {
		t.Errorf("code = %v, want Unauthenticated", ae.Code())
	}
	if ae.Reason() != apperr.ReasonInvalidToken {
		t.Errorf("reason = %q, want %q", ae.Reason(), apperr.ReasonInvalidToken)
	}
}

// TestRefreshSessionInternalError pins that an unexpected (non-sentinel) error maps
// to a generic CodeInternal without leaking the underlying error string.
func TestRefreshSessionInternalError(t *testing.T) {
	s := &server{service: fakeAuthService{refreshErr: errors.New("db exploded with secret detail")}}

	_, err := s.RefreshSession(context.Background(), connect.NewRequest(&authv1.RefreshSessionRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *connect.Error, got %T", err)
	}
	if ce.Code() != connect.CodeInternal {
		t.Errorf("code = %v, want Internal", ce.Code())
	}
	if strings.Contains(ce.Message(), "secret detail") {
		t.Errorf("internal error leaked underlying message: %q", ce.Message())
	}
}

// TestSignOut pins that revoke failures surface as CodeInternal and success returns
// an empty response with no error.
func TestSignOut(t *testing.T) {
	t.Run("error maps to Internal", func(t *testing.T) {
		s := &server{service: fakeAuthService{revokeErr: errors.New("revoke failed")}}
		_, err := s.SignOut(context.Background(), connect.NewRequest(&authv1.SignOutRequest{}))
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		var ce *connect.Error
		if !errors.As(err, &ce) {
			t.Fatalf("expected *connect.Error, got %T", err)
		}
		if ce.Code() != connect.CodeInternal {
			t.Errorf("code = %v, want Internal", ce.Code())
		}
	})

	t.Run("success returns empty response", func(t *testing.T) {
		s := &server{service: fakeAuthService{}}
		resp, err := s.SignOut(context.Background(), connect.NewRequest(&authv1.SignOutRequest{}))
		if err != nil {
			t.Fatalf("SignOut: %v", err)
		}
		if resp == nil || resp.Msg == nil {
			t.Fatal("expected non-nil response")
		}
	})
}

// TestDemoSignInUnavailableMapping pins that the demo login being off/unseeded
// (ErrDemoUnavailable) maps to CodeUnavailable (not Unauthenticated, since there
// are no credentials to be wrong) without leaking the sentinel string.
func TestDemoSignInUnavailableMapping(t *testing.T) {
	s := &server{service: fakeAuthService{demoErr: coreauth.ErrDemoUnavailable}}

	_, err := s.DemoSignIn(context.Background(), connect.NewRequest(&authv1.DemoSignInRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *connect.Error, got %T", err)
	}
	if ce.Code() != connect.CodeUnavailable {
		t.Errorf("code = %v, want Unavailable", ce.Code())
	}
	if errors.Is(err, coreauth.ErrDemoUnavailable) {
		t.Error("handler leaked internal sentinel ErrDemoUnavailable to the client")
	}
}

// TestDemoSignInInternalError pins that an unexpected (non-sentinel) error maps
// to a generic CodeInternal without leaking the underlying error string.
func TestDemoSignInInternalError(t *testing.T) {
	s := &server{service: fakeAuthService{demoErr: errors.New("db exploded with secret detail")}}

	_, err := s.DemoSignIn(context.Background(), connect.NewRequest(&authv1.DemoSignInRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *connect.Error, got %T", err)
	}
	if ce.Code() != connect.CodeInternal {
		t.Errorf("code = %v, want Internal", ce.Code())
	}
	if strings.Contains(ce.Message(), "secret detail") {
		t.Errorf("internal error leaked underlying message: %q", ce.Message())
	}
}

// TestDemoSignInSuccess pins that a minted demo session is echoed verbatim into
// the response: access token, refresh token, and the project id the client must
// send back as x-project-id.
func TestDemoSignInSuccess(t *testing.T) {
	s := &server{service: fakeAuthService{demoSession: coreauth.DemoSession{
		Session:   coreauth.Session{AccessToken: "access-tok", RefreshToken: "refresh-tok"},
		ProjectID: "proj-demo",
	}}}

	resp, err := s.DemoSignIn(context.Background(), connect.NewRequest(&authv1.DemoSignInRequest{}))
	if err != nil {
		t.Fatalf("DemoSignIn: %v", err)
	}
	if got := resp.Msg.GetToken(); got != "access-tok" {
		t.Errorf("token = %q, want %q", got, "access-tok")
	}
	if got := resp.Msg.GetRefreshToken(); got != "refresh-tok" {
		t.Errorf("refresh token = %q, want %q", got, "refresh-tok")
	}
	if got := resp.Msg.GetProjectId(); got != "proj-demo" {
		t.Errorf("project id = %q, want %q", got, "proj-demo")
	}
}

func TestSignInResponsesCarryJoinedOrgs(t *testing.T) {
	joined := []string{"org-a", "org-b"}
	s := &server{service: fakeAuthService{session: coreauth.Session{AccessToken: "a", RefreshToken: "r", JoinedOrgIDs: joined}}}

	oidc, err := s.CompleteOIDCSignIn(context.Background(), validCompleteOIDCRequest())
	if err != nil {
		t.Fatal(err)
	}
	if got := oidc.Msg.GetJoinedOrgIds(); strings.Join(got, ",") != "org-a,org-b" {
		t.Fatalf("oidc joined_org_ids = %v", got)
	}
	link, err := s.CompleteMagicLink(context.Background(), connect.NewRequest(authv1.CompleteMagicLinkRequest_builder{Token: proto.String("t")}.Build()))
	if err != nil {
		t.Fatal(err)
	}
	if got := link.Msg.GetJoinedOrgIds(); strings.Join(got, ",") != "org-a,org-b" {
		t.Fatalf("magic link joined_org_ids = %v", got)
	}
}

func TestCompleteOIDCWithAConnection(t *testing.T) {
	var gotConn string
	s := &server{service: fakeAuthService{
		onOIDC: func(coreoauth.ProviderName, coreoauth.AuthorizationCode) {
			t.Fatal("a connection sign-in must not use a config provider")
		},
		onConnection: func(id string) { gotConn = id },
	}}
	req := validCompleteOIDCRequest()
	req.Msg.ClearProviderId()
	req.Msg.SetConnectionId("db0bnpqvh7le8fq2jqug")
	// The shared callback, or another connection's, would let another provider's code
	// reach the connection (mix-up).
	if _, err := s.CompleteOIDCSignIn(context.Background(), req); !isInvalidArgument(err) || gotConn != "" {
		t.Fatalf("connection on the shared callback: err = %v, connection = %q; want InvalidArgument", err, gotConn)
	}
	req.Msg.SetRedirectUri("https://pug.example.com/oauth/callback/c00bnpqvh7le8fq2jqug")
	if _, err := s.CompleteOIDCSignIn(context.Background(), req); !isInvalidArgument(err) || gotConn != "" {
		t.Fatalf("connection on another connection's callback: err = %v, connection = %q; want InvalidArgument", err, gotConn)
	}
	req.Msg.SetRedirectUri("https://pug.example.com/oauth/callback/db0bnpqvh7le8fq2jqug")
	if _, err := s.CompleteOIDCSignIn(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if gotConn != "db0bnpqvh7le8fq2jqug" {
		t.Fatalf("connection = %q", gotConn)
	}
	provider := validCompleteOIDCRequest()
	if req.Msg.HasRedirectUri() {
		provider.Msg.SetRedirectUri(req.Msg.GetRedirectUri())
	} else {
		provider.Msg.ClearRedirectUri()
	}
	if _, err := s.CompleteOIDCSignIn(context.Background(), provider); !isInvalidArgument(err) {
		t.Fatalf("provider on a connection's callback: err = %v, want InvalidArgument", err)
	}

	s = &server{service: fakeAuthService{completeOIDCErr: coreoauth.ErrEmailNotOnConnection}}
	_, err := s.CompleteOIDCSignIn(context.Background(), req)
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Code() != connect.CodePermissionDenied || ae.Reason() != apperr.ReasonSSOConnectionDomainMismatch {
		t.Fatalf("err = %v, want PermissionDenied / SSO_CONNECTION_DOMAIN_MISMATCH", err)
	}
}

func isInvalidArgument(err error) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Code() == connect.CodeInvalidArgument
}

// A connection is sent with connection_id and no id, so the browser can't mistake it for a config provider.
func TestDiscoverSignInReturnsTheConnection(t *testing.T) {
	s := &server{service: fakeAuthService{discovery: coreauth.SignInDiscovery{
		Domain:     "acme.com",
		RequireSSO: true,
		Providers: []coreauth.SignInProvider{
			{ConnectionID: "db0bnpqvh7le8fq2jqug", Config: coreoauth.ProviderConfig{Type: coreoauth.ProviderTypeOIDC, DisplayName: "Acme SSO", ClientID: "c", IssuerURL: "https://acme.okta.com"}},
			{Config: coreoauth.ProviderConfig{ID: "okta", Type: coreoauth.ProviderTypeOIDC, DisplayName: "Okta", ClientID: "o", IssuerURL: "https://okta.example.com"}},
		},
	}}}
	resp, err := s.DiscoverSignIn(context.Background(), connect.NewRequest(authv1.DiscoverSignInRequest_builder{Email: proto.String("bob@acme.com")}.Build()))
	if err != nil {
		t.Fatal(err)
	}
	p := resp.Msg.GetProviders()
	if resp.Msg.GetDomain() != "acme.com" || !resp.Msg.GetRequireSso() || len(p) != 2 {
		t.Fatalf("response = %v", resp.Msg)
	}
	if p[0].HasId() || p[0].GetConnectionId() != "db0bnpqvh7le8fq2jqug" || p[0].GetDisplayName() != "Acme SSO" {
		t.Fatalf("connection = %v", p[0])
	}
	if p[1].GetId() != "okta" || p[1].HasConnectionId() {
		t.Fatalf("config provider = %v", p[1])
	}
}

func TestRequestMagicLinkPassesTheLanguage(t *testing.T) {
	var got string
	s := &server{service: fakeAuthService{language: &got}}
	req := authv1.RequestMagicLinkRequest_builder{Email: proto.String("bob@acme.com"), Language: proto.String("pt-BR")}.Build()
	if _, err := s.RequestMagicLink(t.Context(), connect.NewRequest(req)); err != nil {
		t.Fatal(err)
	}
	if got != "pt-BR" {
		t.Errorf("language = %q, want pt-BR", got)
	}
}

type fakeTurnstile struct {
	err   error
	token *string
}

func (f fakeTurnstile) Verify(_ context.Context, token string) error {
	if f.token != nil {
		*f.token = token
	}
	return f.err
}
func (fakeTurnstile) SiteKey() string { return "site-key" }

func TestTurnstileGuardsEmailSignIn(t *testing.T) {
	// The service fails, so a request that reaches it maps to Internal.
	reached := errors.New("service reached")
	var ran bool
	svc := fakeAuthService{signInErr: reached, magicLinkErr: reached, onEmail: func() { ran = true }}
	rpcs := map[string]func(context.Context, *server, string) error{
		"SignInWithEmail": func(ctx context.Context, s *server, token string) error {
			_, err := s.SignInWithEmail(ctx, connect.NewRequest(authv1.SignInWithEmailRequest_builder{TurnstileToken: proto.String(token)}.Build()))
			return err
		},
		"RequestMagicLink": func(ctx context.Context, s *server, token string) error {
			_, err := s.RequestMagicLink(ctx, connect.NewRequest(authv1.RequestMagicLinkRequest_builder{TurnstileToken: proto.String(token)}.Build()))
			return err
		},
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for name, call := range rpcs {
		var token string
		cases := []struct {
			name     string
			ctx      context.Context
			token    string
			verifier turnstileVerifier
			code     connect.Code
			reason   apperr.Reason
		}{
			{name: "off", token: "tok", code: connect.CodeInternal},
			{name: "accepted", token: "tok", verifier: fakeTurnstile{token: &token}, code: connect.CodeInternal},
			{name: "no token", verifier: fakeTurnstile{err: turnstile.ErrRejected}, code: connect.CodePermissionDenied, reason: apperr.ReasonTurnstileFailed},
			{name: "rejected", token: "tok", verifier: fakeTurnstile{err: turnstile.ErrRejected}, code: connect.CodePermissionDenied, reason: apperr.ReasonTurnstileFailed},
			{name: "unavailable", token: "tok", verifier: fakeTurnstile{err: errors.New("siteverify down")}, code: connect.CodeUnavailable, reason: apperr.ReasonTurnstileUnavailable},
			{name: "siteverify timeout", token: "tok", verifier: fakeTurnstile{err: context.DeadlineExceeded}, code: connect.CodeUnavailable, reason: apperr.ReasonTurnstileUnavailable},
			{name: "caller gone", ctx: gone, token: "tok", verifier: fakeTurnstile{err: context.Canceled}, code: connect.CodeCanceled},
		}
		for _, tc := range cases {
			ctx := tc.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			ran = false
			err := call(ctx, &server{service: svc, turnstile: tc.verifier}, tc.token)
			if ran != (tc.code == connect.CodeInternal) {
				t.Errorf("%s %s: service ran = %v", name, tc.name, ran)
			}
			code, reason := connect.CodeOf(err), apperr.Reason("")
			if ae, ok := errors.AsType[*apperr.Error](err); ok {
				code, reason = ae.Code(), ae.Reason()
			}
			if code != tc.code || reason != tc.reason {
				t.Errorf("%s %s: err = %v (%v, %q), want %v, %q", name, tc.name, err, code, reason, tc.code, tc.reason)
			}
		}
		if token != "tok" {
			t.Errorf("%s: verifier got token %q, want the request's", name, token)
		}
	}
}

func TestGetAuthConfigReturnsTheTurnstileSiteKey(t *testing.T) {
	for _, tc := range []struct {
		verifier turnstileVerifier
		want     *string
	}{
		{},
		{verifier: fakeTurnstile{}, want: proto.String("site-key")},
	} {
		s := &server{turnstile: tc.verifier}
		resp, err := s.GetAuthConfig(t.Context(), connect.NewRequest(&authv1.GetAuthConfigRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if got := proto.ValueOrNil(resp.Msg.HasTurnstileSiteKey(), resp.Msg.GetTurnstileSiteKey); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("turnstile_site_key = %v, want %v", got, tc.want)
		}
	}
}

func TestNewServerTurnstile(t *testing.T) {
	t.Setenv("PUG_CONFIG_FILE", "")
	for _, v := range []*turnstile.Verifier{nil, turnstile.New("site", "secret")} {
		s, err := NewServer(t.Context(), nil, nil, []byte("key"), nil, false, nil, nil, v, nil)
		if err != nil {
			t.Fatal(err)
		}
		if on := s.turnstile != nil; on != (v != nil) {
			t.Errorf("verifier set %v: check on = %v", v != nil, on)
		}
	}
}

func TestCompleteSignInForwardsTheReferralOnlyWhileTheProgramIsOn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		program *affiliates.Service
		sent    string
		want    string
	}{
		{"off", nil, "ref-1", ""},
		{"on", affiliates.NewService(nil), "ref-1", "ref-1"},
		{"not a referral id", affiliates.NewService(nil), "ref 1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := "unset"
			s := &server{service: fakeAuthService{referral: &got}, affiliates: tc.program}
			if _, err := s.CompleteMagicLink(t.Context(), connect.NewRequest(authv1.CompleteMagicLinkRequest_builder{
				Token: proto.String("token"), AffiliateReferral: proto.String(tc.sent),
			}.Build())); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("magic link referral = %q, want %q", got, tc.want)
			}

			got = "unset"
			req := validCompleteOIDCRequest()
			req.Msg.SetAffiliateReferral(tc.sent)
			if _, err := s.CompleteOIDCSignIn(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("oidc referral = %q, want %q", got, tc.want)
			}
		})
	}
}
