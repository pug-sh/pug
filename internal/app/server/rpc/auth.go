package rpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/pug-sh/pug/internal/apperr"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coremcpgrants "github.com/pug-sh/pug/internal/core/mcpgrants"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	HeaderAPIKey     = "x-api-key"
	QueryAPIKey      = "api_key"
	HeaderProjectID  = "x-project-id"
	bearerPrefix     = "Bearer "
	publicKeyPrefix  = "pub_"
	privateKeyPrefix = "prv_"
)

// AuthType indicates which authentication method was used
type AuthType string

const (
	AuthTypeJWT        AuthType = "jwt"
	AuthTypePublicKey  AuthType = "pub_key"
	AuthTypePrivateKey AuthType = "priv_key"
	AuthTypeMCPToken   AuthType = "mcp_token"
)

// Principal represents the authenticated entity.
// Customer is set for JWT auth. Project is set for API key auth and JWT auth with x-project-id header.
// An MCP access token sets the person who approved the connection, and on a /mcp tool
// call the x-project-id project, once the grant is found to read it.
type Principal struct {
	AuthType     AuthType
	Customer     *dbread.Customer
	Project      *dbread.Project
	JWTID        string // JWT ID (jti claim), set for JWT auth
	SessionID    string // Refresh family id (sid claim), set for JWT auth; absent from older JWTs
	MaskedAPIKey string // Masked API key suffix (e.g. "...d456"), set for API key auth
	GrantID      string // MCP grant id, set for MCP token auth
	ClientHost   string // Host of the app the grant was approved for, set for MCP token auth
	ClientName   string // What that app called itself at approval, set for MCP token auth
	FullAccess   bool   // The grant covers what pug adds after its approval, set for MCP token auth
	EndpointName string // The project's own name that the call came by, as data.example.com, set for SDK auth
}

// maskKey returns "...XXXX" showing only the last 4 characters of an API key,
// or "***" if the key is 4 characters or shorter.
func maskKey(key string) string {
	if len(key) > 4 {
		return "..." + key[len(key)-4:]
	}
	return "***"
}

// NormalizeBearerAPIKey ensures a private API key presented as an
// `Authorization: Bearer prv_...` credential (the only header form many MCP
// clients can send) is also readable from the x-api-key header the API-key auth
// funcs expect. It returns the effective *private* key, or "" if the request
// carries none. This keeps the "Bearer" scheme string and the private-key prefix
// owned solely by package rpc.
//
// It MUTATES req.Header in place when it promotes a Bearer token: that side effect
// is the whole mechanism by which the downstream WithMCPAuth sees the key.
//
// x-api-key, if present, always wins: a Bearer must never be able to override an
// explicit x-api-key, or anything that can inject an Authorization header (a proxy,
// a misconfigured gateway) could swap the caller onto a different project's key.
// Otherwise the Bearer scheme is matched case-insensitively (RFC 9110 §11.1, via
// authn.BearerToken).
//
// Either way the key is returned only when it carries the private-key prefix. A
// public key is extractable from client apps, so it must never become the effective
// credential: callers stash this value in the request context and later re-inject
// it as the credential on in-process calls, and it fails closed at the auth boundary
// regardless. A non-private or absent credential is left in place, untouched, for
// that boundary to reject.
func NormalizeBearerAPIKey(req *http.Request) string {
	if key := req.Header.Get(HeaderAPIKey); key != "" {
		if !strings.HasPrefix(key, privateKeyPrefix) {
			return ""
		}
		return key
	}

	token, ok := authn.BearerToken(req)
	if !ok || !strings.HasPrefix(token, privateKeyPrefix) {
		return ""
	}
	req.Header.Set(HeaderAPIKey, token)

	return token
}

// MCPAccessToken returns an MCP access token sent as a bearer.
func MCPAccessToken(req *http.Request) (string, bool) {
	token, ok := authn.BearerToken(req)
	return token, ok && strings.HasPrefix(token, coremcpgrants.AccessTokenPrefix)
}

type loopbackKey struct{}

// WithLoopback marks a /mcp tool call re-entering the mux in-process: the only
// request WithDualAuth takes an MCP access token on. A network request can't set it.
func WithLoopback(ctx context.Context) context.Context {
	return context.WithValue(ctx, loopbackKey{}, true)
}

func fromLoopback(ctx context.Context) bool {
	marked, _ := ctx.Value(loopbackKey{}).(bool)
	return marked
}

// mcpTokenLookup resolves an MCP access token, as *mcpgrants.Service does. A dead
// token is ErrInvalidToken, a project the grant doesn't read ErrProjectNotFound, and
// the lookup logs and records any other failure.
type mcpTokenLookup interface {
	ResolveAccessToken(ctx context.Context, token string) (coremcpgrants.Access, error)
	ResolveProject(ctx context.Context, grantID, projectID string) (dbread.Project, error)
}

// resolveMCPTokenPrincipal acts as the person who approved the connection, so the
// role gate runs as it does for their dashboard.
func resolveMCPTokenPrincipal(ctx context.Context, tokens mcpTokenLookup, token string) (*Principal, error) {
	access, err := tokens.ResolveAccessToken(ctx, token)
	switch {
	case errors.Is(err, coremcpgrants.ErrInvalidToken):
		return nil, unauthenticated(ctx, "invalid access token")
	case err != nil:
		return nil, unavailable(ctx, "failed to validate access token")
	}
	return &Principal{
		AuthType:   AuthTypeMCPToken,
		Customer:   &access.Customer,
		GrantID:    access.GrantID,
		ClientHost: access.ClientHost,
		ClientName: access.ClientName,
		FullAccess: access.FullAccess,
	}, nil
}

// withMCPProject sets the project a /mcp tool call names, if the grant reads it.
func withMCPProject(ctx context.Context, tokens mcpTokenLookup, principal *Principal, projectID string) (*Principal, error) {
	if projectID == "" {
		return principal, nil
	}
	// As in WithSDKAuth: Postgres errors on invalid UTF-8 or a NUL rather than finding no rows.
	if !utf8.ValidString(projectID) || strings.ContainsRune(projectID, 0) {
		return nil, unauthenticated(ctx, "project not found or access denied")
	}
	project, err := tokens.ResolveProject(ctx, principal.GrantID, projectID)
	switch {
	case errors.Is(err, coremcpgrants.ErrProjectNotFound):
		return nil, unauthenticated(ctx, "project not found or access denied")
	case err != nil:
		return nil, unavailable(ctx, "failed to verify project access")
	}
	principal.Project = &project
	return principal, nil
}

// resolvePrivateKeyPrincipal resolves an already-prefix-validated private
// ("prv_") API key to its project and builds the matching Principal (AuthType
// private, Project set, Customer nil). pgx.ErrNoRows becomes an "invalid API
// key" rejection; any other DB failure becomes Unavailable (the repo
// logs/records those at source). Shared by the private-key paths of
// WithDualAuth and WithMCPAuth.
func resolvePrivateKeyPrincipal(ctx context.Context, repo projectKeyLookup, apiKey string) (*Principal, error) {
	project, err := repo.GetProjectByPrivateApiKey(ctx, apiKey)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, unauthenticated(ctx, "invalid API key")
		}
		// Repo logs + records non-ErrNoRows DB failures at source.
		return nil, unavailable(ctx, "failed to validate API key")
	}
	return &Principal{
		AuthType:     AuthTypePrivateKey,
		Project:      &project,
		MaskedAPIKey: maskKey(apiKey),
	}, nil
}

// projectKeyLookup abstracts resolving an API key to its project for auth functions.
// Implementations must return pgx.ErrNoRows when no project matches the key, and must
// log + record non-ErrNoRows DB failures at source per CLAUDE.md (the auth boundary
// only translates errors).
//
// InvalidateProjectKeys is required as a structural marker so the sqlc-generated
// *dbread.Queries cannot accidentally satisfy this interface; its presence ensures
// callers wire a repo that respects the log-at-source contract.
type projectKeyLookup interface {
	GetProjectByPublicApiKey(ctx context.Context, key string) (dbread.Project, error)
	GetProjectByPrivateApiKey(ctx context.Context, key string) (dbread.Project, error)
	InvalidateProjectKeys(ctx context.Context, projectID string, tokens ...string)
}

// ProjectKeyLookup is the exported view of projectKeyLookup. It lets a package
// that mounts an API-key-authenticated endpoint (mcp.Mount) name the dependency
// it needs to build its own auth func, without package rpc having to hand out an
// authn.AuthFunc that the caller could then apply to the wrong endpoint.
type ProjectKeyLookup = projectKeyLookup

// unauthenticated builds an auth-rejection error carrying the standard error
// details (reason + correlation id). Auth runs in the authn middleware, OUTSIDE
// the Connect interceptor chain, so ErrorInterceptor never sees these errors;
// sourcing the details here keeps auth failures consistent with handler errors
// (every failure returns an error_id). authn serializes *connect.Error details
// via connect.NewErrorWriter, so the client receives them.
func unauthenticated(ctx context.Context, msg string) error {
	cerr := connect.NewError(connect.CodeUnauthenticated, errors.New(msg)) // apperr:exempt (must be a *connect.Error: authn writes it outside the interceptor chain, so an *apperr.Error would not be translated)
	attachDetails(ctx, cerr, apperr.ReasonUnauthenticated)
	return cerr
}

// unavailable is for a credential that could not be checked, as when Postgres is
// down. Clients take a 401 as a bad credential (the SDK drops the batch, the app
// tries a session refresh); on Unavailable the SDK keeps the batch and retries it.
func unavailable(ctx context.Context, msg string) error {
	cerr := connect.NewError(connect.CodeUnavailable, errors.New(msg))
	attachDetails(ctx, cerr, apperr.ReasonUnavailable)
	return cerr
}

// ownName returns the host of a request if it is a name on the customer's own
// domain that the project has, and "" if it isn't.
func ownName(project dbread.Project, host string) string {
	name, _, _ := strings.Cut(strings.ToLower(host), ":")
	if !slices.Contains(project.Names, name) {
		return ""
	}
	return name
}

// WithSDKAuth authenticates via API key from the x-api-key header
// or api_key query parameter (fallback for beacon requests).
// Accepts both public (pub_) and private (prv_) keys. Public keys are accepted
// via header or query parameter; private keys are header-only.
// Unlike WithDualAuth, there is no JWT fallback: Customer is always nil.
func WithSDKAuth(repo projectKeyLookup) authn.AuthFunc {
	return func(ctx context.Context, req *http.Request) (any, error) {
		apiKey := req.Header.Get(HeaderAPIKey)
		// Fallback to query param for beacon requests, which cannot set headers.
		if apiKey == "" {
			apiKey = req.URL.Query().Get(QueryAPIKey)
			if apiKey != "" && !strings.HasPrefix(apiKey, publicKeyPrefix) {
				return nil, unauthenticated(ctx, "beacon requests only support public API keys")
			}
		}
		if apiKey == "" {
			return nil, unauthenticated(ctx, "x-api-key header not present")
		}
		// Postgres fails a lookup of invalid UTF-8 or a NUL with an error rather than
		// no rows, which would answer a bad key with a retryable Unavailable.
		if !utf8.ValidString(apiKey) || strings.ContainsRune(apiKey, 0) {
			return nil, unauthenticated(ctx, "invalid API key")
		}

		var project dbread.Project
		var err error
		var authType AuthType
		switch {
		case strings.HasPrefix(apiKey, publicKeyPrefix):
			authType = AuthTypePublicKey
			project, err = repo.GetProjectByPublicApiKey(ctx, apiKey)
		case strings.HasPrefix(apiKey, privateKeyPrefix):
			authType = AuthTypePrivateKey
			project, err = repo.GetProjectByPrivateApiKey(ctx, apiKey)
		default:
			return nil, unauthenticated(ctx, "invalid API key")
		}
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, unauthenticated(ctx, "invalid API key")
			}
			// Repo logs + records non-ErrNoRows DB failures at source.
			return nil, unavailable(ctx, "failed to validate API key")
		}

		slog.DebugContext(ctx, "SDK auth succeeded", slog.String("auth_type", string(authType)), slog.String("project_id", project.ID))

		return &Principal{
			AuthType:     authType,
			Project:      &project,
			MaskedAPIKey: maskKey(apiKey),
			EndpointName: ownName(project, req.Host),
		}, nil
	}
}

// WithJWTAuth authenticates via JWT in the Authorization header.
// Optionally accepts x-project-id header to populate Project; verifies the
// customer is a member of the project's org via GetProjectByIDAndOrgMember.
func WithJWTAuth(jwtKey []byte, queries *dbread.Queries) authn.AuthFunc {
	return func(ctx context.Context, req *http.Request) (any, error) {
		authHeader := req.Header.Get("Authorization")
		if authHeader == "" {
			return nil, unauthenticated(ctx, "Authorization header not present")
		}

		if !strings.HasPrefix(authHeader, bearerPrefix) {
			return nil, unauthenticated(ctx, "Authorization header must start with Bearer")
		}

		token := strings.TrimPrefix(authHeader, bearerPrefix)
		if token == "" {
			return nil, unauthenticated(ctx, "Bearer token is empty")
		}

		parsedJWT, err := jwt.Parse(token, func(t *jwt.Token) (any, error) {
			if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, authn.Errorf("unexpected signing method: %v", t.Header["alg"])
			}
			return jwtKey, nil
		},
			// Defense in depth: pin the algorithm (the keyfunc already rejects
			// non-HMAC, but WithValidMethods stops a forged header before the
			// keyfunc runs) and require the aud/iss/exp our issuer sets, so a
			// token minted for a different audience or signed without an expiry
			// is rejected rather than silently accepted.
			jwt.WithValidMethods([]string{"HS256"}),
			jwt.WithIssuer(coreauth.Issuer),
			jwt.WithAudience(coreauth.Audience),
			jwt.WithExpirationRequired(),
		)
		if err != nil {
			return nil, unauthenticated(ctx, "invalid authorization")
		}

		if !parsedJWT.Valid {
			return nil, unauthenticated(ctx, "invalid authorization")
		}

		customerID, err := parsedJWT.Claims.GetSubject()
		if err != nil {
			slog.ErrorContext(ctx, "unable to get subject from JWT", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, unauthenticated(ctx, "invalid token claims")
		}

		var jwtID, sessionID string
		if claims, ok := parsedJWT.Claims.(jwt.MapClaims); !ok {
			slog.WarnContext(ctx, "JWT claims are not MapClaims, cannot extract jti", slog.String("claims_type", fmt.Sprintf("%T", parsedJWT.Claims)))
		} else {
			if raw, exists := claims["jti"]; exists {
				if s, ok := raw.(string); ok {
					jwtID = s
				} else {
					slog.WarnContext(ctx, "jti claim is not a string", slog.String("jti_type", fmt.Sprintf("%T", raw)))
				}
			}
			sessionID, _ = claims["sid"].(string)
		}

		customer, err := queries.GetCustomerByID(ctx, customerID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, unauthenticated(ctx, "invalid authorization")
			}
			slog.ErrorContext(ctx, "unable to get customer", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, unavailable(ctx, "failed to verify authorization")
		}

		principal := &Principal{
			AuthType:  AuthTypeJWT,
			Customer:  &customer,
			JWTID:     jwtID,
			SessionID: sessionID,
		}

		// Optionally populate Project if x-project-id header is provided
		if projectID := req.Header.Get(HeaderProjectID); projectID != "" {
			project, err := queries.GetProjectByIDAndOrgMember(ctx, dbread.GetProjectByIDAndOrgMemberParams{
				ID:         projectID,
				CustomerID: customerID,
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil, unauthenticated(ctx, "project not found or access denied")
				}
				slog.ErrorContext(ctx, "unable to get project", slogx.Error(err))
				telemetry.RecordError(ctx, err)
				return nil, unavailable(ctx, "failed to verify project access")
			}
			principal.Project = &project
		}

		return principal, nil
	}
}

// WithDualAuth authenticates via private API key if x-api-key header is present; otherwise falls back to JWT.
// Unlike WithSDKAuth, this only accepts private keys (not public) and falls back to JWT, populating Customer.
// An MCP access token is taken only on a /mcp tool call (WithLoopback), so it works at /mcp alone.
// Such a call names its project in x-project-id: a token reads it if its grant does,
// and a key only if it is the key's own.
func WithDualAuth(jwtKey []byte, queries *dbread.Queries, repo projectKeyLookup, tokens mcpTokenLookup) authn.AuthFunc {
	jwtAuth := WithJWTAuth(jwtKey, queries)

	return func(ctx context.Context, req *http.Request) (any, error) {
		if apiKey := req.Header.Get(HeaderAPIKey); apiKey != "" {
			if !strings.HasPrefix(apiKey, privateKeyPrefix) {
				return nil, unauthenticated(ctx, "invalid API key")
			}
			principal, err := resolvePrivateKeyPrincipal(ctx, repo, apiKey)
			if err != nil {
				return nil, err
			}
			// Loopback only: the API has always ignored x-project-id beside a key.
			if id := req.Header.Get(HeaderProjectID); fromLoopback(ctx) && id != "" && id != principal.Project.ID {
				return nil, unauthenticated(ctx, "project not found or access denied")
			}
			return principal, nil
		}
		if token, ok := MCPAccessToken(req); ok {
			if !fromLoopback(ctx) {
				return nil, unauthenticated(ctx, "an MCP access token works only at /mcp")
			}
			principal, err := resolveMCPTokenPrincipal(ctx, tokens, token)
			if err != nil {
				return nil, err
			}
			return withMCPProject(ctx, tokens, principal, req.Header.Get(HeaderProjectID))
		}
		return jwtAuth(ctx, req)
	}
}

// WithMCPAuth is the auth boundary for /mcp: a private key in x-api-key, or an MCP
// access token (tokens is a nil *mcpgrants.Service, taking none, while OAuth is off).
// Never a dashboard JWT (a full session, writes included) or a public key (extractable).
func WithMCPAuth(repo projectKeyLookup, tokens mcpTokenLookup) authn.AuthFunc {
	return func(ctx context.Context, req *http.Request) (any, error) {
		if apiKey := req.Header.Get(HeaderAPIKey); apiKey != "" {
			if !strings.HasPrefix(apiKey, privateKeyPrefix) {
				return nil, unauthenticated(ctx, "invalid API key")
			}
			return resolvePrivateKeyPrincipal(ctx, repo, apiKey)
		}
		if token, ok := MCPAccessToken(req); ok {
			return resolveMCPTokenPrincipal(ctx, tokens, token)
		}
		return nil, unauthenticated(ctx, "API key or access token not present")
	}
}

// getPrincipalFromContext extracts the Principal from context.
func getPrincipalFromContext(ctx context.Context) (*Principal, error) {
	info := authn.GetInfo(ctx)

	if principal, ok := info.(*Principal); ok {
		return principal, nil
	}

	return nil, authn.Errorf("context value is not a Principal type: %T", info)
}

// MustGetPrincipalWithCustomer extracts the Principal and ensures Customer is set.
// Use this for dashboard handlers that require JWT auth context.
func MustGetPrincipalWithCustomer(ctx context.Context) (*Principal, error) {
	principal, err := getPrincipalFromContext(ctx)
	if err != nil {
		slog.DebugContext(ctx, "principal extraction failed", slogx.Error(err))
		return nil, apperr.Unauthenticated(apperr.ReasonUnauthenticated, "unauthenticated")
	}

	if principal.Customer == nil {
		slog.DebugContext(ctx, "customer not set in principal")
		return nil, apperr.Unauthenticated(apperr.ReasonUnauthenticated, "unauthenticated")
	}

	return principal, nil
}

// MustGetPrincipalWithProject extracts the Principal and ensures Project is set.
// Use this for SDK and shared handlers that require a project context.
func MustGetPrincipalWithProject(ctx context.Context) (*Principal, error) {
	principal, err := getPrincipalFromContext(ctx)
	if err != nil {
		slog.DebugContext(ctx, "principal extraction failed", slogx.Error(err))
		return nil, apperr.Unauthenticated(apperr.ReasonUnauthenticated, "unauthenticated")
	}

	if principal.Project == nil {
		slog.DebugContext(ctx, "project not set in principal")
		return nil, projectRequired(principal)
	}

	return principal, nil
}

// projectRequired refuses a call that needs a project from a principal without
// one.
func projectRequired(principal *Principal) error {
	// A model reads this, and a /mcp tool call names its project in project_id.
	if principal.AuthType == AuthTypeMCPToken {
		return apperr.Unauthenticated(apperr.ReasonUnauthenticated,
			"project_id is required: list_projects names the projects you can read")
	}
	return apperr.Unauthenticated(apperr.ReasonUnauthenticated, "unauthenticated")
}
