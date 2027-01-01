package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	coreoauth "github.com/pug-sh/pug/internal/core/auth/oauth"
	"github.com/pug-sh/pug/internal/core/email/secret"
	"github.com/pug-sh/pug/internal/core/emailaction"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/rs/xid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/proto"
)

// emailPublishFailureCounter is incremented whenever an email job is created
// (token committed, customer/invitation row committed) but the subsequent
// NATS publish errors. Operators should alert on a non-zero rate: it means
// users are seeing "check your email" responses for emails that were never
// queued. The {kind} attribute lets ops bucket failures by payload type.
var emailPublishFailureCounter metric.Int64Counter

func init() {
	meter := otel.Meter("github.com/pug-sh/pug/internal/core/auth")
	// Panic on init failure: without this counter, every subsequent
	// Add() is a no-op and the only alarm for silent email drops is gone.
	// Fail loud at startup rather than silently lose the alerting signal.
	c, err := meter.Int64Counter(
		"emails.publish_failure_total",
		metric.WithDescription("Email jobs whose tx committed but NATS publish failed; indicates user-visible silent drops."),
	)
	if err != nil {
		panic("auth: failed to register emails.publish_failure_total counter: " + err.Error())
	}
	emailPublishFailureCounter = c
}

var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrInvalidToken       = errors.New("invalid or expired token")
	ErrInviteWrongEmail   = errors.New("invite was sent to another email address")
)

const (
	// Audience and Issuer are baked into every session JWT by generateJWT and
	// verified by the auth middleware (rpc.WithJWTAuth). Exported so the issuing
	// and verifying sides share one source of truth and cannot drift.
	Audience = "pug/dashboard"
	Issuer   = "pug/auth"

	magicLinkTTL = 15 * time.Minute

	// accessTokenTTL is the lifetime of the session JWT. It is deliberately NOT
	// tuned as a theft bound: the dashboard keeps both tokens in the same
	// localStorage, so whoever can steal the JWT also holds the refresh token
	// below. What it really bounds is how long an already-exfiltrated JWT
	// outlives SignOut, since WithJWTAuth verifies the signature without
	// consulting the refresh family. Role changes and member removal take effect
	// at any TTL: authorization resolves per-request from org_members, never
	// from a claim.
	//
	// The number is therefore set by refresh cost, not leak risk. Every refresh
	// is a FOR UPDATE-locked tx that inserts a row and rotates the token within
	// its family, and racing rotations are what trip reuse-detection. 24h puts
	// that at ~once per active user per day. Keep it far below refreshTokenTTL.
	// Nothing enforces that ratio; service_test.go pins this constant's absolute
	// value at ~24h.
	accessTokenTTL = 24 * time.Hour
	// refreshTokenTTL is the sliding lifetime of a refresh token. Every refresh
	// issues a fresh one, so a user active at least once per window stays signed
	// in indefinitely; one fully idle for the whole window must sign in again.
	refreshTokenTTL = 90 * 24 * time.Hour
	// refreshReuseGrace forgives a used refresh token presented again this soon
	// after its rotation, while its replacement is unused: the rotation's answer
	// never reached the client. Longer gives a stolen copy more room.
	refreshReuseGrace = time.Minute

	refreshAutoJoinTimeout = 5 * time.Second
)

// Session is the token pair returned by every sign-in path (password, magic link,
// OAuth) and by RefreshSession. AccessToken is the short-lived JWT sent as the
// bearer; RefreshToken is the long-lived opaque secret exchanged for a new pair.
type Session struct {
	AccessToken  string
	RefreshToken string
	// JoinedOrgIDs are the orgs this sign-in joined. RefreshSession leaves it empty.
	JoinedOrgIDs []string
}

type JobPublisher interface {
	Publish(ctx context.Context, subject string, data []byte) error
}

type Service struct {
	read      *dbread.Queries
	write     *dbwrite.Queries
	pgW       *pgxpool.Pool
	jwtKey    []byte
	publisher JobPublisher
	oauth     *coreoauth.Service
	oauthCfg  coreoauth.Config
	ssoCipher *secret.Cipher
	// demoEnabled gates DemoSignIn, the credential-less viewer login. It mirrors
	// PUG_DEMO_ENABLED so the public demo login is only mintable on a demo
	// deployment; everywhere else DemoSignIn returns ErrDemoUnavailable.
	demoEnabled bool
}

func NewService(ctx context.Context, pgRO *pgxpool.Pool, pgW *pgxpool.Pool, jwtKey []byte, publisher JobPublisher, oauthCfg coreoauth.Config, demoEnabled bool) (*Service, error) {
	registry, err := coreoauth.NewRegistryFromConfig(oauthCfg, coreoauth.DefaultHTTPClient())
	if err != nil {
		return nil, err
	}
	oauthSvc := coreoauth.NewService(oauthCfg, registry)

	return &Service{
		read:        dbread.New(pgRO),
		write:       dbwrite.New(pgW),
		pgW:         pgW,
		jwtKey:      jwtKey,
		publisher:   publisher,
		oauth:       oauthSvc,
		oauthCfg:    oauthCfg,
		demoEnabled: demoEnabled,
	}, nil
}

func (s *Service) SignInWithEmail(ctx context.Context, email, password string) (Session, error) {
	// Neither demo account signs in with a password. That leaves the viewer only
	// DemoSignIn, so PUG_DEMO_ENABLED off locks it out. The demo user's password was
	// once published, and an old database may still hold its hash.
	if IsDemoAccount(email) {
		return Session{}, ErrInvalidCredentials
	}
	// Before the account lookup, so SSO_REQUIRED says nothing about whether one exists.
	if err := coreorgs.CheckSignInInTx(ctx, dbread.New(s.pgW), email, ""); err != nil {
		return Session{}, err
	}
	customer, err := s.read.GetCustomerByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Session{}, ErrInvalidCredentials
		}
		slog.ErrorContext(ctx, "failed to get customer by email", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}

	if customer.PasswordHash == "" {
		// Passwordless (magic-link) account: no password set. Treat as invalid
		// credentials rather than letting bcrypt fail on an empty hash (which
		// returns ErrHashTooShort, not ErrMismatchedHashAndPassword).
		return Session{}, ErrInvalidCredentials
	}

	err = bcrypt.CompareHashAndPassword([]byte(customer.PasswordHash), []byte(password))
	if err != nil {
		if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
			return Session{}, ErrInvalidCredentials
		}
		slog.ErrorContext(ctx, "failed to compare password hash", slogx.Error(err), slog.String("customer_id", customer.ID))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}

	return s.issueSession(ctx, customer.ID)
}

// RequestMagicLink issues and emails a single-use magic link for the given
// email. Whether an account exists never changes its result (no
// account-existence oracle); CompleteMagicLink creates the account on first use.
func (s *Service) RequestMagicLink(ctx context.Context, email, language string) error {
	if err := coreorgs.CheckSignInInTx(ctx, dbread.New(s.pgW), email, ""); err != nil {
		return err
	}
	customerID := ""
	tokenEmail := email
	if customer, err := s.read.GetCustomerByEmailOptional(ctx, email); err == nil {
		customerID = customer.ID
		tokenEmail = customer.Email
	} else if !errors.Is(err, pgx.ErrNoRows) {
		slog.ErrorContext(ctx, "failed to look up magic-link customer", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}

	rawToken, err := newActionToken()
	if err != nil {
		slog.ErrorContext(ctx, "failed to generate magic-link token", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	return s.issueActionTokenAndPublish(ctx, issueActionTokenInput{
		CustomerID: customerID,
		Email:      tokenEmail,
		Purpose:    emailaction.PurposeMagicLink.String(),
		TTL:        magicLinkTTL,
		RawToken:   rawToken,
		Job: emailworkerv1.EmailJob_builder{
			MagicLink: emailworkerv1.MagicLinkPayload_builder{
				Email:    proto.String(tokenEmail),
				Token:    proto.String(rawToken),
				Language: proto.String(language),
			}.Build(),
		}.Build(),
	})
}

// CompleteMagicLink validates a single-use magic-link token, ensures an account
// exists for the token's email (creating a passwordless one on first use), marks
// the email verified, consumes the token, and returns a session JWT. It ignores
// any caller session: the token alone decides identity.
//
// When the token carries an org_invitation_id (invite branch), the new or
// existing account joins the invited org with its role; no default org is
// created. When org_invitation_id is NULL (plain branch), a newly-created
// account receives a default org + project, unless its email's domain restricts
// org creation.
func (s *Service) CompleteMagicLink(ctx context.Context, token, reportingTimezone, affiliateReferral string) (Session, error) {
	tx, err := s.pgW.Begin(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed to begin magic-link transaction", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}
	defer func() {
		if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			slog.ErrorContext(ctx, "failed rolling back magic-link transaction", slogx.Error(rbErr))
			telemetry.RecordError(ctx, rbErr)
		}
	}()

	r := dbread.New(tx)
	w := dbwrite.New(tx)

	// FOR UPDATE locks the token row so concurrent redemptions of the same token
	// (double-click, prefetch + click) serialize on it: the first to commit
	// consumes the token, and the rest re-read zero rows and fall into the
	// ErrInvalidToken path below rather than racing ahead to a duplicate-customer
	// unique violation that would surface as CodeInternal.
	emailToken, err := w.GetValidEmailActionTokenByHashForUpdate(ctx, hashToken(token))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Session{}, ErrInvalidToken
		}
		slog.ErrorContext(ctx, "failed to look up magic-link token", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}

	// token_hash is unique, so the lookup above is purpose-agnostic. Gate on
	// purpose here so this endpoint only redeems login and invite tokens; a
	// token minted for any other purpose (e.g. a future password-change flow)
	// is rejected rather than silently consumed as a login.
	var isInvite bool
	switch emailaction.Purpose(emailToken.Purpose) {
	case emailaction.PurposeMagicLink:
		isInvite = false
	case emailaction.PurposeOrgInvite:
		isInvite = true
	default:
		return Session{}, ErrInvalidToken
	}
	// A refusal rolls back, so an invite's token stays redeemable through CompleteOIDCSignIn.
	if err := coreorgs.CheckSignInInTx(ctx, r, emailToken.Email, ""); err != nil {
		if ssoErr, ok := errors.AsType[*coreorgs.SSORequiredError](err); ok {
			ssoErr.Invite = isInvite
		}
		return Session{}, err
	}

	customerID := ""
	createdNew := false
	if existing, err := r.GetCustomerByEmailOptional(ctx, emailToken.Email); err == nil {
		customerID = existing.ID
	} else if errors.Is(err, pgx.ErrNoRows) {
		customerID = xid.New().String()
		createdNew = true
		if _, err := w.CreateCustomer(ctx, dbwrite.CreateCustomerParams{
			ID: customerID, Email: emailToken.Email, DisplayName: "", PictureUri: "", PasswordHash: "",
		}); err != nil {
			slog.ErrorContext(ctx, "failed to create magic-link customer", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return Session{}, err
		}
	} else {
		slog.ErrorContext(ctx, "failed to look up magic-link customer", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}

	signup := Signup{CustomerID: customerID, CreatedNew: createdNew, ReportingTimezone: reportingTimezone, AffiliateReferral: affiliateReferral}
	if isInvite {
		signup.OrgInvitationID = emailToken.OrgInvitationID.String
	}
	// An email link proves no domain, so it never auto-joins.
	joined, err := FinishSignup(ctx, r, w, signup)
	if err != nil {
		return Session{}, err // recorded at its detect site
	}

	if _, err := w.ConsumeEmailActionToken(ctx, emailToken.ID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Session{}, ErrInvalidToken
		}
		slog.ErrorContext(ctx, "failed to consume magic-link token", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}
	if err := FinalizeVerifiedCustomer(ctx, w, customerID); err != nil {
		slog.ErrorContext(ctx, "failed to mark email verified on magic-link", slogx.Error(err), slog.String("customer_id", customerID))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}
	// Issue the refresh token inside the provisioning tx so a brand-new account and
	// its first session commit atomically: no customer is ever created without a
	// usable session, and a failed insert rolls the whole sign-up back.
	session, err := s.issueSessionTx(ctx, w, customerID, "")
	if err != nil {
		return Session{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		slog.ErrorContext(ctx, "failed to commit magic-link transaction", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}
	session.JoinedOrgIDs = joined
	return session, nil
}

// CompleteOIDCSignIn signs in through a provider. An inviteToken from an invite link
// that SSO_REQUIRED refused accepts that invite.
func (s *Service) CompleteOIDCSignIn(ctx context.Context, provider coreoauth.ProviderName, code coreoauth.AuthorizationCode, inviteToken, reportingTimezone, affiliateReferral string) (Session, error) {
	ident, err := s.oauth.ExchangeCode(ctx, provider, code)
	if err != nil {
		return Session{}, err
	}
	return s.completeOIDC(ctx, ident, nil, inviteToken, reportingTimezone, affiliateReferral)
}

// CompleteConnectionSignIn signs in through an org's SSO connection. It reads the
// connection at every sign-in, so an edit takes effect on every server at once.
func (s *Service) CompleteConnectionSignIn(ctx context.Context, connectionID string, code coreoauth.AuthorizationCode, inviteToken, reportingTimezone, affiliateReferral string) (Session, error) {
	if s.ssoCipher == nil {
		return Session{}, coreoauth.ErrOAuthProviderDisabled
	}
	conn, err := coreorgs.SSOConnectionForSignIn(ctx, dbread.New(s.pgW), s.ssoCipher, connectionID)
	if errors.Is(err, coreorgs.ErrSSOConnectionNotFound) {
		return Session{}, coreoauth.ErrOAuthProviderDisabled
	}
	if err != nil {
		return Session{}, err
	}
	ident, err := s.oauth.ExchangeConnectionCode(ctx, conn, code)
	if err != nil {
		return Session{}, err
	}
	return s.completeOIDC(ctx, ident, &conn, inviteToken, reportingTimezone, affiliateReferral)
}

// conn is the connection the code was exchanged through, or nil for a config provider.
func (s *Service) completeOIDC(ctx context.Context, ident *coreoauth.Identity, conn *coreoauth.Connection, inviteToken, reportingTimezone, affiliateReferral string) (Session, error) {
	session, err := s.completeExternalIdentity(ctx, ident, conn, inviteToken, reportingTimezone, affiliateReferral)
	// The refusal rolls back, so the invite is still good for another provider.
	if ssoErr, ok := errors.AsType[*coreorgs.SSORequiredError](err); ok {
		ssoErr.Invite = inviteToken != ""
	}
	return session, err
}

func (s *Service) completeExternalIdentity(ctx context.Context, ident *coreoauth.Identity, conn *coreoauth.Connection, inviteToken, reportingTimezone, affiliateReferral string) (Session, error) {
	var session Session
	var joined []string
	provenDomain := ident.ProvenDomain()
	// The token's own email; the check in the tx covers the account sub resolves to.
	if err := coreorgs.CheckSignInInTx(ctx, dbread.New(s.pgW), ident.Email(), provenDomain); err != nil {
		return Session{}, err
	}
	_, _, err := coreoauth.WithIdentityTx(ctx, s.pgW, ident, func(ctx context.Context, r *dbread.Queries, w *dbwrite.Queries, customerID string, createdNew bool) error {
		if conn != nil {
			if err := coreorgs.SSOConnectionUnchangedInTx(ctx, r, w, *conn); err != nil {
				return err
			}
		}
		email, err := r.GetCustomerEmailByID(ctx, customerID)
		if err != nil {
			slog.ErrorContext(ctx, "failed to get customer email on oidc sign-in", slogx.Error(err), slog.String("customer_id", customerID))
			telemetry.RecordError(ctx, err)
			return err
		}
		// Sign-in resolves sub before email, so the account can be on another domain than the token's email.
		if !ident.AllowsAccount(email) {
			slog.WarnContext(ctx, "sso connection sign-in refused: account not on a listed domain",
				slog.String("provider", string(ident.Provider())), slog.String("customer_id", customerID))
			return coreoauth.ErrEmailNotOnConnection
		}
		if err := coreorgs.CheckSignInInTx(ctx, r, email, provenDomain); err != nil {
			return err
		}
		invitationID := ""
		if inviteToken != "" {
			if invitationID, err = redeemInviteTokenInTx(ctx, w, inviteToken, email); err != nil {
				return err
			}
		}
		joined, err = FinishSignup(ctx, r, w, Signup{
			CustomerID:        customerID,
			CreatedNew:        createdNew,
			OrgInvitationID:   invitationID,
			ProvenDomain:      provenDomain,
			ReportingTimezone: reportingTimezone,
			AffiliateReferral: affiliateReferral,
		})
		if err != nil {
			return err // recorded at its detect site
		}
		if err := coreorgs.MarkSSOSeenInTx(ctx, w, provenDomain); err != nil {
			return err
		}
		if err := FinalizeVerifiedCustomer(ctx, w, customerID); err != nil {
			slog.ErrorContext(ctx, "failed to mark email verified on oidc sign-in", slogx.Error(err), slog.String("customer_id", customerID))
			telemetry.RecordError(ctx, err)
			return err
		}
		// Issue the session inside the identity tx so the refresh token commits
		// atomically with sign-up/link (same rationale as magic link).
		session, err = s.issueSessionTx(ctx, w, customerID, provenDomain)
		return err
	})
	if err != nil {
		// resolve.go records its own mechanism errors and the callback above
		// records FinalizeVerifiedCustomer / issueSessionTx; this wrapper only translates.
		return Session{}, err
	}
	session.JoinedOrgIDs = joined
	return session, nil
}

// redeemInviteTokenInTx consumes an invite link's token for the account signing in, and
// returns its invitation. A magic link is addressed to the invite's email; an SSO
// account has to match it.
func redeemInviteTokenInTx(ctx context.Context, w *dbwrite.Queries, rawToken, accountEmail string) (string, error) {
	token, err := w.GetValidEmailActionTokenByHashForUpdate(ctx, hashToken(rawToken))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrInvalidToken
		}
		slog.ErrorContext(ctx, "failed to look up invite token", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return "", err
	}
	if emailaction.Purpose(token.Purpose) != emailaction.PurposeOrgInvite {
		return "", ErrInvalidToken
	}
	if !strings.EqualFold(token.Email, accountEmail) {
		return "", ErrInviteWrongEmail
	}
	if _, err := w.ConsumeEmailActionToken(ctx, token.ID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrInvalidToken
		}
		slog.ErrorContext(ctx, "failed to consume invite token", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return "", err
	}
	return token.OrgInvitationID.String, nil
}

type issueActionTokenInput struct {
	CustomerID string
	Email      string
	Purpose    string
	TTL        time.Duration
	RawToken   string
	Job        *emailworkerv1.EmailJob
}

func (s *Service) issueActionTokenAndPublish(ctx context.Context, input issueActionTokenInput) error {
	tx, err := s.pgW.Begin(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed to begin issue action token transaction", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			slog.ErrorContext(ctx, "failed rolling back issue action token transaction", slogx.Error(rollbackErr))
			telemetry.RecordError(ctx, rollbackErr)
		}
	}()

	w := dbwrite.New(tx)
	if input.CustomerID != "" {
		if _, err := w.InvalidateActiveEmailActionTokensByCustomer(ctx, dbwrite.InvalidateActiveEmailActionTokensByCustomerParams{
			CustomerID: postgres.NewOptionalText(input.CustomerID),
			Purpose:    input.Purpose,
		}); err != nil {
			slog.ErrorContext(ctx, "failed to invalidate customer email action tokens", slogx.Error(err), slog.String("customer_id", input.CustomerID), slog.String("purpose", input.Purpose))
			telemetry.RecordError(ctx, err)
			return err
		}
	}
	if _, err := w.InvalidateActiveEmailActionTokensByEmail(ctx, dbwrite.InvalidateActiveEmailActionTokensByEmailParams{
		Email:   input.Email,
		Purpose: input.Purpose,
	}); err != nil {
		slog.ErrorContext(ctx, "failed to invalidate email action tokens by email", slogx.Error(err), slog.String("email", input.Email), slog.String("purpose", input.Purpose))
		telemetry.RecordError(ctx, err)
		return err
	}
	tokenID := xid.New().String()
	if _, err := w.CreateEmailActionToken(ctx, dbwrite.CreateEmailActionTokenParams{
		ID:              tokenID,
		CustomerID:      postgres.NewOptionalText(input.CustomerID),
		Email:           input.Email,
		Purpose:         input.Purpose,
		TokenHash:       hashToken(input.RawToken),
		OrgInvitationID: postgres.NewOptionalText(""),
		ExpiresAt:       postgres.NewTimestamptz(time.Now().Add(input.TTL)),
	}); err != nil {
		slog.ErrorContext(ctx, "failed to create email action token", slogx.Error(err), slog.String("email", input.Email), slog.String("purpose", input.Purpose))
		telemetry.RecordError(ctx, err)
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		slog.ErrorContext(ctx, "failed to commit issue action token transaction", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}

	// The token row id is the job's dispatch id, so the provider idempotency key
	// is fresh per issuance without carrying the raw token.
	if input.Job != nil {
		input.Job.SetDispatchId(tokenID)
	}
	s.publishEmailJob(ctx, input.Job)
	return nil
}

func (s *Service) publishEmailJob(ctx context.Context, job *emailworkerv1.EmailJob) {
	if s.publisher == nil || job == nil {
		return
	}
	data, err := proto.Marshal(job)
	if err != nil {
		slog.ErrorContext(ctx, "failed to marshal email job", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		emailPublishFailureCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", payloadKindFromJob(ctx, job))))
		return
	}
	if err := s.publisher.Publish(ctx, nats.MiscEmailJobsSubject, data); err != nil {
		slog.ErrorContext(ctx, "failed to publish email job", slogx.Error(err), slog.String("subject", nats.MiscEmailJobsSubject))
		telemetry.RecordError(ctx, err)
		emailPublishFailureCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", payloadKindFromJob(ctx, job))))
	}
}

func payloadKindFromJob(ctx context.Context, job *emailworkerv1.EmailJob) string {
	payload := job.WhichPayload()
	switch payload {
	case emailworkerv1.EmailJob_OrgMemberInvite_case:
		return "org_member_invite"
	case emailworkerv1.EmailJob_MagicLink_case:
		return "magic_link"
	case emailworkerv1.EmailJob_EndpointNews_case:
		return "endpoint_news"
	case emailworkerv1.EmailJob_Payload_not_set_case:
	}
	// Unknown payload type means the EmailJob proto grew a new oneof case
	// that this switch hasn't been updated to handle. The counter still
	// records the failure under kind="unknown", but the warn log is the
	// signal to add the missing case here.
	slog.WarnContext(ctx, "unknown email job payload kind; counter falling back to 'unknown'",
		slog.String("payload_type", payload.String()))
	return "unknown"
}

type accessClaims struct {
	jwt.RegisteredClaims
	// The refresh family id.
	SessionID string `json:"sid"`
}

func (s *Service) generateJWT(customerID, familyID string) (string, error) {
	now := time.Now()
	claims := accessClaims{
		Audience:  jwt.ClaimStrings{Audience},
		ExpiresAt: jwt.NewNumericDate(now.Add(accessTokenTTL)),
		ID:        xid.New().String(),
		IssuedAt:  jwt.NewNumericDate(now),
		Issuer:    Issuer,
		Subject:   customerID,
		SessionID: familyID,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	tokenString, err := token.SignedString(s.jwtKey)
	if err != nil {
		return "", err
	}

	return tokenString, nil
}

// issueSession mints an access JWT + a fresh-family refresh token using the
// pool-backed queries, as a standalone insert. For callers issuing a session
// outside any provisioning transaction, currently only password sign-in.
// (Magic link and OAuth issue inside their provisioning tx via issueSessionTx.)
func (s *Service) issueSession(ctx context.Context, customerID string) (Session, error) {
	return s.issueSessionTx(ctx, s.write, customerID, "")
}

// issueSessionTx is issueSession parameterized over a *dbwrite.Queries so it can
// run inside an existing transaction (magic link / OAuth sign-up) and commit the
// refresh token atomically with account provisioning. Each call starts a NEW
// rotation family, which remembers the domain an SSO sign-in proved.
func (s *Service) issueSessionTx(ctx context.Context, w *dbwrite.Queries, customerID, provenDomain string) (Session, error) {
	familyID := xid.New().String()
	accessToken, err := s.generateJWT(customerID, familyID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to generate access token", slogx.Error(err), slog.String("customer_id", customerID))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}
	refreshToken, err := s.createRefreshToken(ctx, w, customerID, familyID, provenDomain)
	if err != nil {
		return Session{}, err
	}
	return Session{AccessToken: accessToken, RefreshToken: refreshToken}, nil
}

// createRefreshToken generates an opaque refresh token, persists only its hash in
// the given family, and returns the plaintext (shown to the client once). The
// token is crypto-random for the same reason magic-link tokens are: it is the
// sole secret needed to mint sessions.
func (s *Service) createRefreshToken(ctx context.Context, w *dbwrite.Queries, customerID, familyID, provenDomain string) (string, error) {
	rawToken, err := newActionToken()
	if err != nil {
		slog.ErrorContext(ctx, "failed to generate refresh token", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return "", err
	}
	if _, err := w.CreateRefreshToken(ctx, dbwrite.CreateRefreshTokenParams{
		ID:           xid.New().String(),
		CustomerID:   customerID,
		FamilyID:     familyID,
		TokenHash:    hashToken(rawToken),
		ExpiresAt:    postgres.NewTimestamptz(time.Now().Add(refreshTokenTTL)),
		ProvenDomain: postgres.NewOptionalText(provenDomain),
	}); err != nil {
		slog.ErrorContext(ctx, "failed to create refresh token", slogx.Error(err), slog.String("customer_id", customerID))
		telemetry.RecordError(ctx, err)
		return "", err
	}
	return rawToken, nil
}

// RefreshSession exchanges a valid refresh token for a new access+refresh pair,
// rotating (consuming) the presented token. It implements reuse-detection: a
// token that was ALREADY consumed being presented again means the chain was
// replayed (a leaked/stolen token, or a buggy client double-refreshing), so the
// whole rotation family is revoked and the request rejected. Neither the
// attacker nor the legitimate client can refresh again; both must sign in
// afresh. The exception is a token back within refreshReuseGrace whose
// replacement is unused: that replacement is rotated instead. Returns
// ErrInvalidToken for unknown/expired/revoked/reused tokens.
func (s *Service) RefreshSession(ctx context.Context, refreshToken string) (Session, error) {
	tx, err := s.pgW.Begin(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed to begin refresh transaction", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}
	defer func() {
		if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			slog.ErrorContext(ctx, "failed rolling back refresh transaction", slogx.Error(rbErr))
			telemetry.RecordError(ctx, rbErr)
		}
	}()

	w := dbwrite.New(tx)

	// FOR UPDATE serializes concurrent refreshes of the same token. The lookup is
	// deliberately unfiltered (it returns consumed/revoked rows) so reuse can be
	// detected below rather than masked as "not found".
	row, err := w.GetRefreshTokenByHashForUpdate(ctx, hashToken(refreshToken))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Session{}, ErrInvalidToken
		}
		slog.ErrorContext(ctx, "failed to look up refresh token", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}

	if row.ConsumedAt.Valid {
		replacement, found, err := unusedReplacement(ctx, w, row)
		if err != nil {
			return Session{}, err
		}
		if !found {
			// Reuse detected: kill the whole family and commit the revocation.
			if _, err := w.RevokeRefreshTokenFamily(ctx, row.FamilyID); err != nil {
				slog.ErrorContext(ctx, "failed to revoke reused refresh token family", slogx.Error(err), slog.String("customer_id", row.CustomerID))
				telemetry.RecordError(ctx, err)
				return Session{}, err
			}
			if err := tx.Commit(ctx); err != nil {
				slog.ErrorContext(ctx, "failed to commit refresh token family revocation", slogx.Error(err))
				telemetry.RecordError(ctx, err)
				return Session{}, err
			}
			slog.WarnContext(ctx, "refresh token reuse detected; revoked family",
				slog.String("customer_id", row.CustomerID), slog.String("family_id", row.FamilyID))
			return Session{}, ErrInvalidToken
		}
		// Rotating the replacement, not minting beside it, keeps one live token in the family.
		slog.InfoContext(ctx, "refresh token reused within grace; rotating its replacement",
			slog.String("customer_id", row.CustomerID), slog.String("family_id", row.FamilyID))
		row = replacement
	}

	// Already revoked (sign-out or a prior family kill) or expired.
	if row.RevokedAt.Valid || !row.ExpiresAt.Time.After(time.Now()) {
		return Session{}, ErrInvalidToken
	}

	if err := checkRefreshInTx(ctx, dbread.New(tx), row.CustomerID, row.ProvenDomain.String); err != nil {
		// Revoked, because the frontend drops a refused token: only a copy held elsewhere
		// could use it once Require SSO is off. A failed revoke still refuses.
		if ssoErr, ok := errors.AsType[*coreorgs.SSORequiredError](err); ok {
			slog.WarnContext(ctx, "refresh refused: domain requires sso; revoking family",
				slog.String("customer_id", row.CustomerID), slog.String("family_id", row.FamilyID), slog.String("domain", ssoErr.Domain))
			if _, revokeErr := w.RevokeRefreshTokenFamily(ctx, row.FamilyID); revokeErr != nil {
				slog.ErrorContext(ctx, "failed to revoke sso-refused refresh token family", slogx.Error(revokeErr), slog.String("customer_id", row.CustomerID))
				telemetry.RecordError(ctx, revokeErr)
			} else if commitErr := tx.Commit(ctx); commitErr != nil {
				slog.ErrorContext(ctx, "failed to commit sso-refused refresh token family revocation", slogx.Error(commitErr))
				telemetry.RecordError(ctx, commitErr)
			}
		}
		return Session{}, err
	}

	// Generate the access token before mutating state: a signing failure then
	// leaves the presented token unconsumed and the client can retry cleanly.
	accessToken, err := s.generateJWT(row.CustomerID, row.FamilyID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to generate access token on refresh", slogx.Error(err), slog.String("customer_id", row.CustomerID))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}

	if _, err := w.ConsumeRefreshToken(ctx, row.ID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Lost the race to a concurrent refresh of the same token.
			return Session{}, ErrInvalidToken
		}
		slog.ErrorContext(ctx, "failed to consume refresh token", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}

	newRefresh, err := s.createRefreshToken(ctx, w, row.CustomerID, row.FamilyID, row.ProvenDomain.String)
	if err != nil {
		return Session{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		slog.ErrorContext(ctx, "failed to commit refresh transaction", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return Session{}, err
	}

	if row.ProvenDomain.Valid {
		s.autoJoinOnRefresh(ctx, row.CustomerID, row.ProvenDomain.String)
	}
	return Session{AccessToken: accessToken, RefreshToken: newRefresh}, nil
}

// checkRefreshInTx refuses a session whose sign-in didn't prove its account's domain,
// when that domain requires SSO. The demo viewer needs no credentials at all, so it is
// exempt; a refresh token doesn't record how it was issued, so its account tells.
func checkRefreshInTx(ctx context.Context, r *dbread.Queries, customerID, provenDomain string) error {
	email, err := r.GetCustomerEmailByID(ctx, customerID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to get customer email on refresh", slogx.Error(err), slog.String("customer_id", customerID))
		telemetry.RecordError(ctx, err)
		return err
	}
	if strings.EqualFold(email, DemoViewerEmail) {
		return nil
	}
	return coreorgs.CheckSignInInTx(ctx, r, email, provenDomain)
}

// unusedReplacement locks the token that replaced a used one, when the used one is
// back within refreshReuseGrace and nothing has used its replacement since. found
// is false for any other reuse.
func unusedReplacement(ctx context.Context, w *dbwrite.Queries, used dbwrite.RefreshToken) (dbwrite.RefreshToken, bool, error) {
	// A family revoke that raced the used token's rotation can have missed the
	// replacement, so a revoked token gets no grace.
	if used.RevokedAt.Valid || time.Since(used.ConsumedAt.Time) >= refreshReuseGrace {
		return dbwrite.RefreshToken{}, false, nil
	}
	replacement, err := w.GetUnusedRefreshTokenReplacementForUpdate(ctx, dbwrite.GetUnusedRefreshTokenReplacementForUpdateParams{
		FamilyID:   used.FamilyID,
		ConsumedAt: used.ConsumedAt,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return dbwrite.RefreshToken{}, false, nil
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to look up refresh token replacement", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return dbwrite.RefreshToken{}, false, err
	}
	return replacement, true, nil
}

// autoJoinOnRefresh only logs: a failed refresh leaves the frontend with every request failing.
// It doesn't mark sso_seen_at, because the session's proof may be months old.
func (s *Service) autoJoinOnRefresh(ctx context.Context, customerID, provenDomain string) {
	// The refresh already committed, so a client hanging up must not cancel this.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshAutoJoinTimeout)
	defer cancel()
	if _, err := FinishSignup(ctx, dbread.New(s.pgW), dbwrite.New(s.pgW), Signup{CustomerID: customerID, ProvenDomain: provenDomain}); err != nil {
		slog.WarnContext(ctx, "auto-join skipped at session refresh", slogx.Error(err),
			slog.String("customer_id", customerID), slog.String("domain", provenDomain))
	}
}

// RevokeSession revokes the rotation family of the presented refresh token:
// the sign-out path. It is intentionally forgiving: an unknown, expired, or
// already-revoked token revokes nothing and still returns nil, so logging out
// with a stale token never surfaces an error to the client.
func (s *Service) RevokeSession(ctx context.Context, refreshToken string) error {
	if refreshToken == "" {
		return nil
	}
	if _, err := s.write.RevokeRefreshTokenFamilyByHash(ctx, hashToken(refreshToken)); err != nil {
		slog.ErrorContext(ctx, "failed to revoke refresh token family on sign-out", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	return nil
}

// newActionToken returns a 32-byte cryptographically-random token, hex-encoded
// (64 chars). This is the sole secret an attacker would need to redeem a
// magic link, so it must come from crypto/rand,
// not a monotonic ID generator like xid.
func newActionToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
