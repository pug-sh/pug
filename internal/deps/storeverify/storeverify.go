// Package storeverify checks an assigned verifier's access to a store app.
package storeverify

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

var (
	ErrNoAccess          = errors.New("verifier has no access to the store app")
	ErrInvalidCredential = errors.New("store verifier credential is invalid or does not match the assignment")
	ErrUnavailable       = errors.New("store verification is unavailable")
)

const (
	verifyTimeout    = 15 * time.Second
	maxResponseBytes = 1 << 20
)

func newProviderClient() *http.Client {
	return &http.Client{
		Timeout: verifyTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func doJSON(client *http.Client, req *http.Request, result any, statusError func(int) error) error {
	resp, err := client.Do(req)
	if err != nil {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return fmt.Errorf("%w: %w", ErrUnavailable, ctxErr)
		}
		return ErrUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w (HTTP %d)", statusError(resp.StatusCode), resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(body) > maxResponseBytes || json.Unmarshal(body, result) != nil {
		return ErrUnavailable
	}
	return nil
}

func appStatusError(status int) error {
	switch status {
	case http.StatusUnauthorized:
		return ErrInvalidCredential
	case http.StatusForbidden, http.StatusNotFound:
		return ErrNoAccess
	default:
		return ErrUnavailable
	}
}
