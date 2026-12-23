// Package spec holds the types core/email shares with the provider packages in
// internal/deps/email, so those need not import core/email.
package spec

import (
	"context"
	"errors"
	"net/url"
)

type Message struct {
	IdempotencyKey string
	From           string
	ReplyTo        string
	Subject        string
	To             string
	HTMLBody       string
	TextBody       string
	// UnsubscribeURL stays empty on account email, such as a sign-in link or an
	// invite, which nobody can unsubscribe from.
	UnsubscribeURL string
}

// UnsubscribeHeaders returns the two headers behind a mail app's own unsubscribe
// button (RFC 8058), or nil without an https UnsubscribeURL: the RFC needs an
// https link, and Cloudflare refuses an email with a plain http one.
func (m Message) UnsubscribeHeaders() map[string]string {
	u, err := url.Parse(m.UnsubscribeURL)
	if err != nil || u.Scheme != "https" {
		return nil
	}
	return map[string]string{
		"List-Unsubscribe":      "<" + u.String() + ">",
		"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
	}
}

type Provider interface {
	Send(ctx context.Context, msg Message) error
}

// PermanentError wraps an error to signal the failure must not be retried.
type PermanentError struct{ err error }

func NewPermanentError(err error) *PermanentError {
	if err == nil {
		panic("email: nil permanent error")
	}
	return &PermanentError{err: err}
}

func (e *PermanentError) Error() string { return e.err.Error() }
func (e *PermanentError) Unwrap() error { return e.err }

func IsPermanentError(err error) bool {
	var permanent *PermanentError
	return errors.As(err, &permanent)
}
