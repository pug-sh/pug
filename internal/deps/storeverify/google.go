package storeverify

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	googleOAuthEndpoint         = "https://oauth2.googleapis.com/token"
	googleIntrospectionEndpoint = "https://oauth2.googleapis.com/tokeninfo"
	playAppsURL                 = "https://playdeveloperreporting.googleapis.com/v1beta1/apps:search"
	playScope                   = "https://www.googleapis.com/auth/playdeveloperreporting"
	maxPlayAppPages             = 32
)

type Google struct {
	client *http.Client
	email  string
	keyID  string
	key    *rsa.PrivateKey
}

// NewGoogle loads an operator's Google service account credential.
func NewGoogle(credential []byte) (*Google, error) {
	var file struct {
		Type       string `json:"type"`
		Email      string `json:"client_email"`
		KeyID      string `json:"private_key_id"`
		PrivateKey string `json:"private_key"`
	}
	if err := json.Unmarshal(credential, &file); err != nil || file.Type != "service_account" ||
		strings.TrimSpace(file.Email) == "" {
		return nil, ErrInvalidCredential
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(file.PrivateKey))
	if err != nil {
		return nil, ErrInvalidCredential
	}
	return &Google{
		client: newProviderClient(), email: file.Email, keyID: file.KeyID, key: key,
	}, nil
}

// Verify checks for the exact Play package accessible to the assigned account.
// verifierID is the immutable Google IAM service account unique ID. Play uses
// the package name as its app ID and has no separate bundle ID.
func (g *Google) Verify(ctx context.Context, verifierEmail, verifierID, appID string) (string, error) {
	if verifierEmail != g.email || verifierID == "" {
		return "", ErrInvalidCredential
	}
	if appID == "" {
		return "", ErrNoAccess
	}
	ctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()

	token, err := g.accessToken(ctx)
	if err != nil {
		return "", fmt.Errorf("exchange Google OAuth token: %w", err)
	}

	if err := g.checkVerifierID(ctx, token, verifierID); err != nil {
		return "", fmt.Errorf("confirm Google service account identity: %w", err)
	}

	query := url.Values{"pageSize": {"1000"}}
	seenTokens := make(map[string]struct{})
	for range maxPlayAppPages {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, playAppsURL+"?"+query.Encode(), nil)
		if err != nil {
			return "", ErrUnavailable
		}
		req.Header.Set("Authorization", "Bearer "+token)

		var page *playAppPage
		if err := doJSON(g.client, req, &page, appStatusError); err != nil {
			return "", fmt.Errorf("search Play Developer Reporting apps: %w", err)
		}
		if page == nil {
			return "", ErrUnavailable
		}
		for _, app := range page.Apps {
			if app.PackageName == appID {
				return "", nil
			}
		}
		if page.NextPageToken == "" {
			return "", ErrNoAccess
		}
		if _, repeated := seenTokens[page.NextPageToken]; repeated {
			return "", ErrUnavailable
		}
		seenTokens[page.NextPageToken] = struct{}{}
		query.Set("pageToken", page.NextPageToken)
	}
	return "", ErrUnavailable
}

type playAppPage struct {
	Apps []struct {
		PackageName string `json:"packageName"`
	} `json:"apps"`
	NextPageToken string `json:"nextPageToken"`
}

func (g *Google) accessToken(ctx context.Context) (string, error) {
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":   g.email,
		"aud":   googleOAuthEndpoint,
		"scope": playScope,
		"iat":   now.Unix(),
		"exp":   now.Add(5 * time.Minute).Unix(),
	})
	if g.keyID != "" {
		token.Header["kid"] = g.keyID
	}
	assertion, err := token.SignedString(g.key)
	if err != nil {
		return "", ErrInvalidCredential
	}

	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, googleOAuthEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	var response struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err := doJSON(g.client, req, &response, tokenStatusError); err != nil {
		return "", err
	}
	if response.AccessToken == "" || !strings.EqualFold(response.TokenType, "Bearer") {
		return "", ErrUnavailable
	}
	return response.AccessToken, nil
}

func (g *Google) checkVerifierID(ctx context.Context, token, verifierID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, googleIntrospectionEndpoint, nil)
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	req.Header.Set("Authorization", "Bearer "+token)

	var info struct {
		AuthorizedParty string `json:"azp"`
	}
	if err := doJSON(g.client, req, &info, tokenStatusError); err != nil {
		return err
	}
	if info.AuthorizedParty == "" {
		return ErrUnavailable
	}
	if info.AuthorizedParty != verifierID {
		return ErrInvalidCredential
	}
	return nil
}

func tokenStatusError(status int) error {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return ErrInvalidCredential
	default:
		return ErrUnavailable
	}
}
