package auth_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	authrpc "github.com/pug-sh/pug/internal/app/server/rpc/public/auth"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/authz"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/deps/postgres"
	authv1 "github.com/pug-sh/pug/internal/gen/proto/public/auth/v1"
	"github.com/pug-sh/pug/internal/gen/proto/public/auth/v1/authv1connect"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

const (
	inviterName  = "Nina Berg"
	inviterEmail = "nina@example.com"
	inviteeEmail = "dana@example.com"
	orgName      = "Acme"
)

// sentJobs keeps the last email job, which holds the link's token.
type sentJobs struct{ last emailworkerv1.EmailJob }

func (s *sentJobs) Publish(_ context.Context, _ string, data []byte) error {
	return proto.Unmarshal(data, &s.last)
}

// linkServer serves AuthService as the server does, and records its logs and spans. Its
// read replica is closed: a link may be too new for one.
type linkServer struct {
	db      *testutil.TestPostgres
	http    *httptest.Server
	client  authv1connect.AuthServiceClient
	orgs    *coreorgs.Service
	links   *coreauth.Service
	sent    *sentJobs
	org     string
	inviter string
	logs    *bytes.Buffer
	spans   *tracetest.InMemoryExporter
}

func newLinkServer(t *testing.T) *linkServer {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	s := &linkServer{db: testutil.SetupPostgres(t), sent: &sentJobs{}, logs: &bytes.Buffer{}, spans: tracetest.NewInMemoryExporter()}

	oldLogs, oldTracer := slog.Default(), otel.GetTracerProvider()
	slog.SetDefault(slog.New(slog.NewTextHandler(s.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(s.spans))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		slog.SetDefault(oldLogs)
		otel.SetTracerProvider(oldTracer)
	})

	// The server's own pool, which traces its queries.
	pgW, err := postgres.NewWriterPool(t.Context(), &postgres.Config{URL: s.db.PgW.Config().ConnString()})
	if err != nil {
		t.Fatalf("NewWriterPool: %v", err)
	}
	t.Cleanup(pgW.Close)
	replica, err := pgxpool.NewWithConfig(t.Context(), s.db.PgRO.Config())
	if err != nil {
		t.Fatalf("open the replica: %v", err)
	}
	replica.Close()

	server, err := authrpc.NewServer(t.Context(), replica, pgW, []byte("jwt-key"), nil, false, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	s.orgs = coreorgs.NewService(s.db.PgRO, s.db.PgW, s.sent)
	if s.links, err = coreauth.NewServiceForTest(t.Context(), s.db.PgRO, s.db.PgW, []byte("jwt-key"), s.sent); err != nil {
		t.Fatalf("NewServiceForTest: %v", err)
	}
	authorizer, err := authz.NewAuthorizer()
	if err != nil {
		t.Fatalf("NewAuthorizer: %v", err)
	}
	tracing, err := otelconnect.NewInterceptor(otelconnect.WithTracerProvider(tp))
	if err != nil {
		t.Fatalf("otelconnect.NewInterceptor: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle(authv1connect.NewAuthServiceHandler(server, rpc.HandlerOptions(tracing, authorizer, s.orgs)))
	s.http = httptest.NewServer(mux)
	t.Cleanup(s.http.Close)
	s.client = authv1connect.NewAuthServiceClient(s.http.Client(), s.http.URL)

	s.inviter = xid.New().String()
	w := dbwrite.New(s.db.PgW)
	if _, err := w.CreateCustomer(t.Context(), dbwrite.CreateCustomerParams{ID: s.inviter, Email: inviterEmail, DisplayName: inviterName}); err != nil {
		t.Fatalf("CreateCustomer: %v", err)
	}
	if _, err := w.MarkCustomerEmailVerified(t.Context(), s.inviter); err != nil {
		t.Fatalf("MarkCustomerEmailVerified: %v", err)
	}
	org, err := s.orgs.CreateOrgWithDefaults(t.Context(), s.inviter, orgName, "")
	if err != nil {
		t.Fatalf("CreateOrgWithDefaults: %v", err)
	}
	s.org = org.ID
	return s
}

func (s *linkServer) signInLink(t *testing.T) string {
	t.Helper()
	if err := s.links.RequestMagicLink(t.Context(), inviteeEmail, ""); err != nil {
		t.Fatalf("RequestMagicLink: %v", err)
	}
	return s.sent.last.GetMagicLink().GetToken()
}

// invite returns a new invite's id and its link's token.
func (s *linkServer) invite(t *testing.T) (id, token string) {
	t.Helper()
	dispatch, err := s.orgs.InviteMemberWithRole(t.Context(), s.org, s.inviter, xid.New().String()+"-"+inviteeEmail, coreorgs.RoleMember, "")
	if err != nil {
		t.Fatalf("InviteMemberWithRole: %v", err)
	}
	return dispatch.Invitation.ID, dispatch.RawToken
}

func (s *linkServer) look(t *testing.T, token string) (*connect.Response[authv1.DescribeMagicLinkResponse], error) {
	t.Helper()
	return s.client.DescribeMagicLink(t.Context(), connect.NewRequest(authv1.DescribeMagicLinkRequest_builder{Token: &token}.Build()))
}

func (s *linkServer) use(t *testing.T, token string) error {
	t.Helper()
	_, err := s.client.CompleteMagicLink(t.Context(), connect.NewRequest(authv1.CompleteMagicLinkRequest_builder{Token: &token}.Build()))
	return err
}

func (s *linkServer) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	tag, err := s.db.PgW.Exec(t.Context(), sql, args...)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("%s: %d rows, %v", sql, tag.RowsAffected(), err)
	}
}

func hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// told is all that a refusal tells the caller, without the ids and the time of the request.
func told(t *testing.T, err error) string {
	t.Helper()
	refusal, ok := errors.AsType[*connect.Error](err)
	if !ok {
		t.Fatalf("err = %v, want a refusal", err)
	}
	header := refusal.Meta().Clone()
	header.Del("Date")
	lines := []string{refusal.Error(), fmt.Sprint(header)}
	for _, detail := range refusal.Details() {
		message, err := detail.Value()
		if err != nil {
			t.Fatalf("detail %s: %v", detail.Type(), err)
		}
		switch message := message.(type) {
		case *errdetails.ErrorInfo:
			message.Metadata = nil
		case *errdetails.RequestInfo:
			message.RequestId = ""
		}
		lines = append(lines, detail.Type()+": "+fmt.Sprint(message))
	}
	return strings.Join(lines, "\n")
}

func TestDescribeMagicLinkSaysWhatALinkIsFor(t *testing.T) {
	s := newLinkServer(t)
	signIn := s.signInLink(t)
	_, invite := s.invite(t)

	res, err := s.look(t, signIn)
	if err != nil {
		t.Fatalf("look at a sign-in link: %v", err)
	}
	if res.Msg.GetEmail() != inviteeEmail || res.Msg.HasInvitation() {
		t.Errorf("a sign-in link says %v, want %s and no invitation", res.Msg, inviteeEmail)
	}
	if got := res.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	res, err = s.look(t, invite)
	if err != nil {
		t.Fatalf("look at an invite: %v", err)
	}
	got := res.Msg.GetInvitation()
	if !strings.HasSuffix(res.Msg.GetEmail(), inviteeEmail) || got.GetOrgId() != s.org || got.GetOrgDisplayName() != orgName ||
		got.GetInviterDisplayName() != inviterName || got.GetInviterEmail() != inviterEmail {
		t.Errorf("an invite says %v, want one from %s (%s) to %s", res.Msg, inviterName, inviterEmail, orgName)
	}
}

// By GET the token would stand in addresses.
func TestDescribeMagicLinkIsNotAGet(t *testing.T) {
	s := newLinkServer(t)
	query := url.Values{"connect": {"v1"}, "encoding": {"json"}, "message": {`{"token":"` + s.signInLink(t) + `"}`}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.http.URL+authv1connect.AuthServiceDescribeMagicLinkProcedure+"?"+query.Encode(), nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	res, err := s.http.Client().Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET is answered with %s, want 405", res.Status)
	}
}

// Looking at a link refuses what using it refuses, and both say the same whatever became
// of the link, or whether there ever was one.
func TestEveryRefusedLinkGetsTheSameAnswer(t *testing.T) {
	s := newLinkServer(t)
	refusal := func(t *testing.T, token string) string {
		t.Helper()
		_, err := s.look(t, token)
		look, use := told(t, err), told(t, s.use(t, token))
		if look != use {
			t.Errorf("looking says\n%s\nand using says\n%s", look, use)
		}
		return look
	}
	want := refusal(t, "no-such-link")
	if !strings.Contains(want, "INVALID_TOKEN") {
		t.Fatalf("an invented link is refused with\n%s\nwant INVALID_TOKEN", want)
	}

	for name, link := range map[string]func(*testing.T) string{
		"a sign-in link that was used": func(t *testing.T) string {
			token := s.signInLink(t)
			if err := s.use(t, token); err != nil {
				t.Fatalf("CompleteMagicLink: %v", err)
			}
			return token
		},
		"a sign-in link with a newer one after it": func(t *testing.T) string {
			token := s.signInLink(t)
			s.signInLink(t)
			return token
		},
		"a sign-in link that ran out": func(t *testing.T) string {
			token := s.signInLink(t)
			s.exec(t, "update email_action_tokens set expires_at = now() - interval '1 second' where token_hash = $1", hash(token))
			return token
		},
		"a token for something else": func(t *testing.T) string {
			token := s.signInLink(t)
			s.exec(t, "update email_action_tokens set purpose = 'something_else' where token_hash = $1", hash(token))
			return token
		},
		"an invite that was used": func(t *testing.T) string {
			_, token := s.invite(t)
			if err := s.use(t, token); err != nil {
				t.Fatalf("CompleteMagicLink: %v", err)
			}
			return token
		},
		"an invite that was withdrawn": func(t *testing.T) string {
			id, token := s.invite(t)
			if err := s.orgs.RevokeInvite(t.Context(), s.org, id); err != nil {
				t.Fatalf("RevokeInvite: %v", err)
			}
			return token
		},
		"an invite that was sent again": func(t *testing.T) string {
			id, token := s.invite(t)
			if _, err := s.orgs.ResendInvite(t.Context(), s.org, id, ""); err != nil {
				t.Fatalf("ResendInvite: %v", err)
			}
			return token
		},
		"an invite that ran out before its token": func(t *testing.T) string {
			id, token := s.invite(t)
			s.exec(t, "update org_invitations set expires_at = now() - interval '1 second' where id = $1", id)
			return token
		},
		"an invite that was accepted without its token": func(t *testing.T) string {
			id, token := s.invite(t)
			s.exec(t, "update org_invitations set status = 'INVITATION_STATUS_ACCEPTED' where id = $1", id)
			return token
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := refusal(t, link(t)); got != want {
				t.Errorf("it is refused with\n%s\nand an invented link with\n%s", got, want)
			}
		})
	}
}

func TestLookingAtALinkRecordsNothingOfIt(t *testing.T) {
	s := newLinkServer(t)
	signIn := s.signInLink(t)
	open, openToken := s.invite(t)
	withdrawn, withdrawnToken := s.invite(t)
	if err := s.orgs.RevokeInvite(t.Context(), s.org, withdrawn); err != nil {
		t.Fatalf("RevokeInvite: %v", err)
	}
	ranOut, ranOutToken := s.invite(t)
	s.exec(t, "update org_invitations set expires_at = now() - interval '1 second' where id = $1", ranOut)

	s.logs.Reset()
	s.spans.Reset()
	tokens := []string{signIn, openToken, withdrawnToken, ranOutToken, "no-such-link"}
	for i, token := range tokens {
		if _, err := s.look(t, token); (err == nil) != (i < 2) {
			t.Fatalf("look %d: %v", i, err)
		}
	}
	s.http.Close() // Waits for the server, so nothing writes a log anymore.
	spans, err := json.Marshal(s.spans.GetSpans())
	if err != nil {
		t.Fatalf("marshal the spans: %v", err)
	}
	recorded := s.logs.String() + string(spans)
	if logged := strings.Count(s.logs.String(), "AuthService/DescribeMagicLink"); logged != len(tokens) {
		t.Fatalf("%d of %d looks are in the logs:\n%s", logged, len(tokens), s.logs)
	}
	if !strings.Contains(string(spans), "GetValidEmailActionTokenByHash") {
		t.Fatalf("the queries aren't in the spans:\n%s", spans)
	}

	secrets := map[string]string{
		"the sender's name": inviterName, "the sender's address": inviterEmail, "the sender's id": s.inviter,
		"the address of the link": inviteeEmail, "the organization's name": orgName, "the organization's id": s.org,
	}
	for i, token := range tokens {
		secrets[fmt.Sprintf("token %d", i)] = token
		secrets[fmt.Sprintf("the hash of token %d", i)] = hash(token)
	}
	for i, id := range []string{open, withdrawn, ranOut} {
		secrets[fmt.Sprintf("the id of invite %d", i)] = id
	}
	for what, secret := range secrets {
		if strings.Contains(recorded, secret) {
			t.Errorf("%s is in the logs or the spans:\n%s", what, recorded)
		}
	}
}
