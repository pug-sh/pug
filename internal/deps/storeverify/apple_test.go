package storeverify

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func appleTestKey(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestAppleVerifySignsIndividualTokenForExactApp(t *testing.T) {
	pemKey := appleTestKey(t)
	key, err := jwt.ParseECPrivateKeyFromPEM(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := NewApple("A1B2C3D4E5", pemKey)
	if err != nil {
		t.Fatal(err)
	}
	verifier.client.Transport = providerTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.String() != "https://api.appstoreconnect.apple.com/v1/apps/123" {
			t.Fatalf("unexpected Apple request %s %s", req.Method, req.URL)
		}
		raw, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		if !ok {
			t.Fatal("Apple request omitted the bearer token")
		}
		token, err := jwt.Parse(raw, func(*jwt.Token) (any, error) {
			return &key.PublicKey, nil
		}, jwt.WithValidMethods([]string{"ES256"}), jwt.WithExpirationRequired(), jwt.WithAudience("appstoreconnect-v1"))
		if err != nil {
			t.Fatal("invalid Apple individual token")
		}
		claims := token.Claims.(jwt.MapClaims)
		if token.Header["kid"] != "A1B2C3D4E5" || token.Header["typ"] != "JWT" ||
			claims["sub"] != "user" || claims["iss"] != nil ||
			!reflect.DeepEqual(claims["scope"], []any{"GET /v1/apps/123"}) {
			t.Fatal("Apple token is not bound to the individual key and exact app")
		}
		issuedAt, _ := claims.GetIssuedAt()
		expires, _ := claims.GetExpirationTime()
		if issuedAt == nil || expires == nil || expires.Sub(issuedAt.Time) != 2*time.Minute {
			t.Fatal("Apple token was not issued with a two-minute lifetime")
		}
		return providerResponse(200, `{"data":{"id":"123","type":"apps","attributes":{"bundleId":"com.example.ios","name":"Example"}}}`), nil
	})
	bundleID, err := verifier.Verify(t.Context(), "A1B2C3D4E5", "123")
	if bundleID != "com.example.ios" || err != nil {
		t.Fatalf("Verify = (%q, %v), want com.example.ios", bundleID, err)
	}
}

func TestAppleVerifyRejectsWrongKeyBeforeConnecting(t *testing.T) {
	verifier, err := NewApple("A1B2C3D4E5", appleTestKey(t))
	if err != nil {
		t.Fatal(err)
	}
	verifier.client.Transport = providerTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("a key outside the assigned binding made a request")
		return nil, nil
	})
	_, err = verifier.Verify(t.Context(), "D1E2F3C4B5", "123")
	assertProviderError(t, err, ErrInvalidCredential)
}

func TestNewAppleRejectsMalformedKey(t *testing.T) {
	_, err := NewApple("A1B2C3D4E5", []byte("secret-marker"))
	assertProviderError(t, err, ErrInvalidCredential)
}

func TestAppleVerifyProviderOutcomes(t *testing.T) {
	key := appleTestKey(t)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"wrong app", 200, `{"data":{"id":"1234","type":"apps","attributes":{"bundleId":"com.example.ios"}}}`, ErrUnavailable},
		{"wrong resource type", 200, `{"data":{"id":"123","type":"builds","attributes":{"bundleId":"com.example.ios"}}}`, ErrUnavailable},
		{"missing bundle ID", 200, `{"data":{"id":"123","type":"apps","attributes":{}}}`, ErrUnavailable},
		{"no app permission", 403, "secret-marker", ErrNoAccess},
		{"app hidden", 404, "secret-marker", ErrNoAccess},
		{"key rejected", 401, "secret-marker", ErrInvalidCredential},
		{"provider outage", 503, "secret-marker", ErrUnavailable},
		{"provider rate limit", 429, "secret-marker", ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verifier, err := NewApple("A1B2C3D4E5", key)
			if err != nil {
				t.Fatal(err)
			}
			verifier.client.Transport = providerTransport(func(*http.Request) (*http.Response, error) {
				return providerResponse(tc.status, tc.body), nil
			})
			_, err = verifier.Verify(t.Context(), "A1B2C3D4E5", "123")
			assertProviderError(t, err, tc.want)
		})
	}
}
