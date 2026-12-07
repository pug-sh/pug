package storeverify

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

const (
	googleTestEmail = "verifier@pug-example.iam.gserviceaccount.com"
	googleTestID    = "123456789012345678901"

	googleTestTokenResponse    = `{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`
	googleTestIdentityResponse = `{"azp":"123456789012345678901","aud":"123456789012345678901","scope":"https://www.googleapis.com/auth/playdeveloperreporting","expires_in":"3600","access_type":"online"}`
)

func googleTestCredential(t *testing.T) (map[string]string, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"type":           "service_account",
		"client_email":   googleTestEmail,
		"private_key_id": "pug-test-key",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		"token_uri":      "https://untrusted.example/token",
	}, &key.PublicKey
}

func TestGoogleVerifyFindsExactPackageOnLaterPage(t *testing.T) {
	credential, publicKey := googleTestCredential(t)
	verifier, err := NewGoogle(encodeJSON(t, credential))
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	verifier.client.Transport = providerTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		switch requests {
		case 1:
			if req.Method != http.MethodPost || req.URL.String() != "https://oauth2.googleapis.com/token" {
				t.Fatalf("unexpected OAuth request %s %s", req.Method, req.URL)
			}
			if err := req.ParseForm(); err != nil {
				t.Fatal("unable to parse OAuth form")
			}
			if req.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
				t.Fatal("wrong OAuth grant")
			}
			token, err := jwt.Parse(req.PostForm.Get("assertion"), func(*jwt.Token) (any, error) {
				return publicKey, nil
			}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithExpirationRequired())
			if err != nil {
				t.Fatal("invalid Google OAuth assertion")
			}
			claims := token.Claims.(jwt.MapClaims)
			if claims["iss"] != googleTestEmail || claims["aud"] != "https://oauth2.googleapis.com/token" ||
				claims["scope"] != "https://www.googleapis.com/auth/playdeveloperreporting" || claims["sub"] != nil ||
				token.Header["kid"] != "pug-test-key" {
				t.Fatal("Google OAuth assertion differs from assigned principal or expected scope")
			}
			return providerResponse(200, googleTestTokenResponse), nil
		case 2:
			if req.Method != http.MethodPost || req.URL.String() != "https://oauth2.googleapis.com/tokeninfo" ||
				req.Header.Get("Authorization") != "Bearer test-token" {
				t.Fatal("unexpected Google token introspection request")
			}
			return providerResponse(200, googleTestIdentityResponse), nil
		case 3, 4:
			if req.Method != http.MethodGet || req.URL.Scheme != "https" || req.URL.Host != "playdeveloperreporting.googleapis.com" ||
				req.URL.Path != "/v1beta1/apps:search" || req.Header.Get("Authorization") != "Bearer test-token" {
				t.Fatal("unexpected Play Reporting API request")
			}
			if requests == 3 {
				if req.URL.Query().Get("pageToken") != "" {
					t.Fatal("first Play request included a page token")
				}
				return providerResponse(200, `{"apps":[{"name":"apps/com.example.app","packageName":"com.example.app.extra","displayName":"Similar app"}],"nextPageToken":"next+token"}`), nil
			}
			if req.URL.Query().Get("pageToken") != "next+token" {
				t.Fatal("second Play request omitted or altered the page token")
			}
			return providerResponse(200, `{"apps":[{"name":"apps/com.example.app","packageName":"com.example.app","displayName":"Target app"}]}`), nil
		default:
			t.Fatalf("unexpected request %d", requests)
			return nil, nil
		}
	})
	bundleID, err := verifier.Verify(context.Background(), googleTestEmail, googleTestID, "com.example.app")
	if err != nil || bundleID != "" || requests != 4 {
		t.Fatalf("Verify = (%q, %v) after %d requests, want successful Play verification on second page", bundleID, err, requests)
	}
}

func TestGoogleVerifyRejectsWrongPrincipalBeforeConnecting(t *testing.T) {
	credential, _ := googleTestCredential(t)
	verifier, err := NewGoogle(encodeJSON(t, credential))
	if err != nil {
		t.Fatal(err)
	}
	verifier.client.Transport = providerTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("a credential outside the assigned principal made a request")
		return nil, nil
	})
	for _, tc := range []struct {
		name, email, id string
	}{
		{"different email", "other@pug-example.iam.gserviceaccount.com", googleTestID},
		{"unassigned ID", googleTestEmail, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := verifier.Verify(t.Context(), tc.email, tc.id, "com.example.app")
			assertProviderError(t, err, ErrInvalidCredential)
		})
	}
}

func TestGoogleVerifyRejectsUnconfirmedGoogleIdentityBeforePlay(t *testing.T) {
	credential, _ := googleTestCredential(t)
	credential["client_id"] = googleTestID
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"replaced account with same email", 200, `{"azp":"987654321098765432109","email":"verifier@pug-example.iam.gserviceaccount.com"}`, ErrInvalidCredential},
		{"missing authorized party", 200, `{"aud":"123456789012345678901"}`, ErrUnavailable},
		{"token rejected", 400, "secret-marker", ErrInvalidCredential},
		{"introspection unavailable", 503, "secret-marker", ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verifier, err := NewGoogle(encodeJSON(t, credential))
			if err != nil {
				t.Fatal(err)
			}
			playRequests := 0
			verifier.client.Transport = providerTransport(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/token":
					return providerResponse(200, `{"access_token":"secret-marker","token_type":"Bearer","expires_in":3600}`), nil
				case "/tokeninfo":
					if req.Method != http.MethodPost || req.URL.String() != "https://oauth2.googleapis.com/tokeninfo" ||
						req.Header.Get("Authorization") != "Bearer secret-marker" {
						t.Fatal("unexpected Google token introspection request")
					}
					return providerResponse(tc.status, tc.body), nil
				default:
					playRequests++
					return providerResponse(200, `{"apps":[{"name":"apps/com.example.app","packageName":"com.example.app","displayName":"Target app"}]}`), nil
				}
			})
			_, err = verifier.Verify(t.Context(), googleTestEmail, googleTestID, "com.example.app")
			assertProviderError(t, err, tc.want)
			if playRequests != 0 {
				t.Fatal("Play was queried without a confirmed Google identity")
			}
		})
	}
}

func TestNewGoogleRejectsUnsupportedCredentials(t *testing.T) {
	credential, _ := googleTestCredential(t)
	for _, tc := range []struct{ name, field, value string }{
		{"wrong type", "type", "authorized_user"},
		{"missing email", "client_email", ""},
		{"malformed private key", "private_key", "secret-marker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := credential[tc.field]
			credential[tc.field] = tc.value
			t.Cleanup(func() { credential[tc.field] = original })
			_, err := NewGoogle(encodeJSON(t, credential))
			assertProviderError(t, err, ErrInvalidCredential)
		})
	}
}

func TestGoogleVerifyProviderOutcomes(t *testing.T) {
	credential, _ := googleTestCredential(t)
	for _, tc := range []struct {
		name        string
		tokenStatus int
		appsStatus  int
		appsBody    string
		want        error
	}{
		{"target absent", 200, 200, `{"apps":[{"name":"apps/com.example.app","packageName":"com.example.app.extra","displayName":"Similar app"}]}`, ErrNoAccess},
		{"empty list", 200, 200, "{}", ErrNoAccess},
		{"no app permission", 200, 403, "secret-marker", ErrNoAccess},
		{"token rejected", 400, 200, "", ErrInvalidCredential},
		{"token outage", 503, 200, "", ErrUnavailable},
		{"reporting outage", 200, 503, "secret-marker", ErrUnavailable},
		{"reporting rate limit", 200, 429, "secret-marker", ErrUnavailable},
		{"malformed response", 200, 200, "secret-marker", ErrUnavailable},
		{"oversized response", 200, 200, `{"apps":[{"packageName":"com.example.app"}]}` + strings.Repeat(" ", 1<<20), ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verifier, err := NewGoogle(encodeJSON(t, credential))
			if err != nil {
				t.Fatal(err)
			}
			verifier.client.Transport = providerTransport(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/token":
					if tc.tokenStatus == 200 {
						return providerResponse(200, googleTestTokenResponse), nil
					}
					return providerResponse(tc.tokenStatus, "secret-marker"), nil
				case "/tokeninfo":
					return providerResponse(200, googleTestIdentityResponse), nil
				default:
					return providerResponse(tc.appsStatus, tc.appsBody), nil
				}
			})
			_, err = verifier.Verify(t.Context(), googleTestEmail, googleTestID, "com.example.app")
			assertProviderError(t, err, tc.want)
		})
	}
}

func TestGoogleVerifyStopsOnRepeatedPageToken(t *testing.T) {
	credential, _ := googleTestCredential(t)
	verifier, err := NewGoogle(encodeJSON(t, credential))
	if err != nil {
		t.Fatal(err)
	}
	pages := 0
	verifier.client.Transport = providerTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/token":
			return providerResponse(200, googleTestTokenResponse), nil
		case "/tokeninfo":
			return providerResponse(200, googleTestIdentityResponse), nil
		}
		pages++
		if pages > 2 {
			t.Fatal("Play pagination kept requesting a repeated token")
		}
		return providerResponse(200, `{"nextPageToken":"same-page"}`), nil
	})
	_, err = verifier.Verify(t.Context(), googleTestEmail, googleTestID, "com.example.app")
	assertProviderError(t, err, ErrUnavailable)
}

func TestGoogleVerifyDoesNotRedirectOAuthAssertion(t *testing.T) {
	credential, _ := googleTestCredential(t)
	verifier, err := NewGoogle(encodeJSON(t, credential))
	if err != nil {
		t.Fatal(err)
	}
	verifier.client.Transport = providerTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "oauth2.googleapis.com" {
			t.Fatal("Google OAuth request followed a redirect")
		}
		resp := providerResponse(http.StatusTemporaryRedirect, "secret-marker")
		resp.Header.Set("Location", "https://untrusted.example/token")
		return resp, nil
	})
	_, err = verifier.Verify(t.Context(), googleTestEmail, googleTestID, "com.example.app")
	assertProviderError(t, err, ErrUnavailable)
}
