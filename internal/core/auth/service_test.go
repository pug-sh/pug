package auth_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/auth"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

type publishedJob struct {
	subject string
	job     *emailworkerv1.EmailJob
}

type stubPublisher struct {
	jobs []publishedJob
}

func (p *stubPublisher) Publish(_ context.Context, subject string, data []byte) error {
	job := &emailworkerv1.EmailJob{}
	if err := proto.Unmarshal(data, job); err != nil {
		return err
	}
	p.jobs = append(p.jobs, publishedJob{subject: subject, job: job})
	return nil
}

func mustNewTestAuthService(t *testing.T, db *testutil.TestPostgres, pub auth.JobPublisher) *auth.Service {
	t.Helper()
	svc, err := auth.NewServiceForTest(context.Background(), db.PgRO, db.PgW, []byte("test-secret-key-for-jwt"), pub)
	if err != nil {
		t.Fatalf("NewServiceForTest: %v", err)
	}
	return svc
}

func TestAuthService(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	db := testutil.SetupPostgres(t)
	jwtKey := []byte("test-secret-key-for-jwt")
	svc := mustNewTestAuthService(t, db, &stubPublisher{})
	write := dbwrite.New(db.PgW)
	ctx := context.Background()

	// Password signup was removed; the supported way to gain a password is the
	// authenticated SetPassword flow. Seed the bcrypt hash directly here to
	// exercise SignInWithEmail without that round-trip.
	hash, err := bcrypt.GenerateFromPassword([]byte("password123"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	if _, err := write.CreateCustomer(ctx, dbwrite.CreateCustomerParams{
		ID: "cust-signin", Email: "test@example.com", DisplayName: "", PictureUri: "", PasswordHash: string(hash),
	}); err != nil {
		t.Fatalf("CreateCustomer: %v", err)
	}

	var signinToken string

	t.Run("SignInWithEmail_valid", func(t *testing.T) {
		session, err := svc.SignInWithEmail(ctx, "test@example.com", "password123")
		if err != nil {
			t.Fatalf("SignInWithEmail: %v", err)
		}
		if session.AccessToken == "" {
			t.Fatal("expected non-empty access token")
		}
		if session.RefreshToken == "" {
			t.Fatal("expected non-empty refresh token")
		}
		signinToken = session.AccessToken
	})

	t.Run("SignInWithEmail_wrongPassword", func(t *testing.T) {
		if _, err := svc.SignInWithEmail(ctx, "test@example.com", "wrong"); !errors.Is(err, auth.ErrInvalidCredentials) {
			t.Fatalf("err = %v, want ErrInvalidCredentials", err)
		}
	})

	// Each demo account holds a matching hash here, as an old seed may have left on
	// the demo user; sign-in refuses both anyway.
	for _, email := range []string{auth.DemoViewerEmail, auth.DemoUserEmail} {
		t.Run("SignInWithEmail_demoAccount_"+email, func(t *testing.T) {
			if _, err := write.CreateCustomer(ctx, dbwrite.CreateCustomerParams{
				ID: "cust-" + email, Email: email, PasswordHash: string(hash),
			}); err != nil {
				t.Fatalf("CreateCustomer: %v", err)
			}
			for _, typed := range []string{email, strings.ToUpper(email)} {
				if _, err := svc.SignInWithEmail(ctx, typed, "password123"); !errors.Is(err, auth.ErrInvalidCredentials) {
					t.Fatalf("%s: err = %v, want ErrInvalidCredentials", typed, err)
				}
			}
		})
	}

	t.Run("JWT_structure", func(t *testing.T) {
		var claims jwt.RegisteredClaims
		parsed, err := jwt.ParseWithClaims(signinToken, &claims, func(tok *jwt.Token) (any, error) {
			if _, ok := tok.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, errors.New("unexpected signing method")
			}
			return jwtKey, nil
		})
		if err != nil {
			t.Fatalf("JWT parse: %v", err)
		}
		if !parsed.Valid {
			t.Fatal("JWT is not valid")
		}
		// aud/iss must match what WithJWTAuth verifies, else every dashboard request 401s.
		if !slices.Contains(claims.Audience, auth.Audience) {
			t.Errorf("audience = %v, want to contain %q", claims.Audience, auth.Audience)
		}
		if claims.Issuer != auth.Issuer {
			t.Errorf("issuer = %q, want %q", claims.Issuer, auth.Issuer)
		}
		// Pin the access token's absolute lifetime. It is not a theft bound (the
		// client holds both tokens in one localStorage), but a regression to a long
		// TTL would turn every leaked JWT into a near-permanent credential: SignOut
		// revokes the refresh family, never an issued JWT. The band is absolute, not
		// a ratio to refreshTokenTTL: package auth_test can read neither constant.
		if claims.ExpiresAt == nil || claims.IssuedAt == nil {
			t.Fatal("access token must carry both iat and exp")
		}
		ttl := claims.ExpiresAt.Sub(claims.IssuedAt.Time)
		if ttl < 23*time.Hour || ttl > 25*time.Hour {
			t.Errorf("access token TTL = %v, want ~24h", ttl)
		}
	})
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// failingPublisher returns an error from every Publish so we can exercise the
// fire-and-forget silent-drop path in RequestMagicLink without involving NATS.
type failingPublisher struct{}

func (failingPublisher) Publish(_ context.Context, _ string, _ []byte) error {
	return errors.New("simulated publish failure")
}

// assertAuthEmailFailureCounter mirrors the orgs-test helper. Lives here
// (not as a shared helper) to keep the test packages independent.
func assertAuthEmailFailureCounter(t *testing.T, reader sdkmetric.Reader, kind string) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("reader.Collect: %v", err)
	}
	const scope = "github.com/pug-sh/pug/internal/core/auth"
	var total int64
	for _, sm := range rm.ScopeMetrics {
		if sm.Scope.Name != scope {
			continue
		}
		for _, m := range sm.Metrics {
			if m.Name != "emails.publish_failure_total" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("emails.publish_failure_total: want Sum[int64], got %T", m.Data)
			}
			for _, dp := range sum.DataPoints {
				if got, ok := dp.Attributes.Value("kind"); ok && got.AsString() == kind {
					total += dp.Value
				}
			}
		}
	}
	if total == 0 {
		t.Fatalf("expected emails.publish_failure_total{kind=%q} > 0", kind)
	}
}

// TestEmailPublishFailureCountersByKind pins the alarm contract: every
// payload-kind path through publishEmailJob must tick
// emails.publish_failure_total with the right {kind} attribute when the
// underlying publish fails.
//
// All sub-tests share one MeterProvider because otel-go's global delegating
// instruments lock to the FIRST SetMeterProvider call; SetMeterProvider in
// each sub-test would silently route ticks to the first sub-test's reader.
// One provider, one reader, sub-tests filter by kind.
func TestEmailPublishFailureCountersByKind(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	reader := sdkmetric.NewManualReader()
	prevProvider := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(prevProvider) })

	db := testutil.SetupPostgres(t)
	svc := mustNewTestAuthService(t, db, failingPublisher{})
	ctx := context.Background()

	t.Run("magic_link", func(t *testing.T) {
		// RequestMagicLink always proceeds to publish regardless of whether an
		// account exists (no account-existence oracle), so no customer setup is
		// needed. The publish fails, the error is swallowed, and the counter
		// must tick with kind="magic_link".
		if err := svc.RequestMagicLink(ctx, "magic-link-publish-failure@example.com"); err != nil {
			t.Fatalf("RequestMagicLink should swallow publish failure, got: %v", err)
		}
		assertAuthEmailFailureCounter(t, reader, "magic_link")
	})

	t.Run("erasure_notice", func(t *testing.T) {
		// Auth never publishes this kind, but the counter names each payload the email job carries.
		svc.PublishEmailJobForTest(ctx, emailworkerv1.EmailJob_builder{
			DispatchId: proto.String("notice-1:admin-1"),
			ErasureNotice: emailworkerv1.ErasureNoticePayload_builder{
				Email:    proto.String("admin@example.com"),
				NoticeId: proto.String("notice-1"),
			}.Build(),
		}.Build())
		assertAuthEmailFailureCounter(t, reader, "erasure_notice")
	})

	t.Run("unknown", func(t *testing.T) {
		// Direct PublishEmailJobForTest call with an EmailJob whose Payload
		// oneof is unset hits the default branch of payloadKindFromJob, whose
		// bucket is the only one that fires on proto drift, so it must be
		// observable to operators.
		svc.PublishEmailJobForTest(ctx, &emailworkerv1.EmailJob{})
		assertAuthEmailFailureCounter(t, reader, "unknown")
	})
}
