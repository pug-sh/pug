// Package spec holds the types core/email shares with the provider packages in
// internal/deps/email, so those need not import core/email.
package spec

import (
	"context"
	"errors"
)

type Message struct {
	IdempotencyKey string
	From           string
	ReplyTo        string
	Subject        string
	To             string
	HTMLBody       string
	TextBody       string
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
