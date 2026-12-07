package storeverify

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const appleAPIURL = "https://api.appstoreconnect.apple.com"

type Apple struct {
	client *http.Client
	keyID  string
	key    *ecdsa.PrivateKey
}

// NewApple loads an operator's App Store Connect individual API key.
func NewApple(keyID string, pem []byte) (*Apple, error) {
	key, err := jwt.ParseECPrivateKeyFromPEM(pem)
	if err != nil || key.Curve != elliptic.P256() || strings.TrimSpace(keyID) == "" {
		return nil, ErrInvalidCredential
	}
	return &Apple{client: newProviderClient(), keyID: keyID, key: key}, nil
}

// Verify checks the assigned key's access to the exact App Store Connect app.
func (a *Apple) Verify(ctx context.Context, boundKeyID, appID string) (string, error) {
	if boundKeyID != a.keyID {
		return "", ErrInvalidCredential
	}
	if appID == "" || strings.ContainsFunc(appID, func(ch rune) bool { return ch < '0' || ch > '9' }) {
		return "", ErrNoAccess
	}
	ctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()

	path := "/v1/apps/" + appID
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"sub":   "user",
		"aud":   "appstoreconnect-v1",
		"iat":   now.Unix(),
		"exp":   now.Add(2 * time.Minute).Unix(),
		"scope": []string{http.MethodGet + " " + path},
	})
	token.Header["kid"] = a.keyID
	signed, err := token.SignedString(a.key)
	if err != nil {
		return "", ErrInvalidCredential
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, appleAPIURL+path, nil)
	if err != nil {
		return "", ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+signed)

	var response struct {
		Data struct {
			ID         string `json:"id"`
			Type       string `json:"type"`
			Attributes struct {
				BundleID string `json:"bundleId"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := doJSON(a.client, req, &response, appStatusError); err != nil {
		return "", fmt.Errorf("read App Store Connect app: %w", err)
	}
	bundleID := response.Data.Attributes.BundleID
	if response.Data.ID != appID || response.Data.Type != "apps" || strings.TrimSpace(bundleID) == "" {
		return "", ErrUnavailable
	}
	return bundleID, nil
}
