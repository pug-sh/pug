// Package alerts emails the people of a project about what pug notices on it,
// and keeps who wants those emails. It is the only writer of
// alert_subscriptions and alert_emails.
package alerts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

var (
	// ErrNotMember is someone outside the project's org. A project that is
	// deleted, or never was, has no members.
	ErrNotMember = errors.New("not a member of the project's org")
	// ErrUnknownToken is an unsubscribe token no email has.
	ErrUnknownToken = errors.New("no alert email has this unsubscribe token")
)

type Service struct {
	read  *dbread.Queries
	write *dbwrite.Queries
}

// NewService reads from the writer too, so that a choice holds from the moment
// it is made.
func NewService(pgW *pgxpool.Pool) *Service {
	return &Service{read: dbread.New(pgW), write: dbwrite.New(pgW)}
}

// Subscribed reports whether a person gets a project's alert emails: the choice
// they made or, without one, true for an admin or a member and false for a
// viewer.
func (s *Service) Subscribed(ctx context.Context, customerID, projectID string) (bool, error) {
	rows, err := s.read.ListAlertRecipients(ctx, dbread.ListAlertRecipientsParams{
		ProjectID:  projectID,
		CustomerID: postgres.NewText(customerID),
	})
	if err != nil {
		return false, recorded(ctx, fmt.Errorf("read alert subscription: %w", err))
	}
	if len(rows) == 0 {
		return false, ErrNotMember
	}
	return rows[0].Subscribed, nil
}

// SetSubscribed stores a person's choice about a project's alert emails, which
// holds whatever role they have later.
func (s *Service) SetSubscribed(ctx context.Context, customerID, projectID string, subscribed bool) error {
	n, err := s.write.SetAlertSubscription(ctx, dbwrite.SetAlertSubscriptionParams{
		CustomerID: customerID,
		ProjectID:  projectID,
		Subscribed: subscribed,
	})
	if err != nil {
		return recorded(ctx, fmt.Errorf("set alert subscription: %w", err))
	}
	if n == 0 {
		return ErrNotMember
	}
	return nil
}

// ProjectByToken returns the name of the project an email's unsubscribe token is
// for. It changes nothing.
func (s *Service) ProjectByToken(ctx context.Context, token string) (name string, err error) {
	if !storable(token) {
		return "", ErrUnknownToken
	}
	name, err = s.read.GetProjectNameByAlertToken(ctx, token)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUnknownToken
	}
	if err != nil {
		return "", recorded(ctx, fmt.Errorf("read project by alert token: %w", err))
	}
	return name, nil
}

// Unsubscribe turns off alert emails for the person and project an email's token
// names, and returns the project. Doing it again changes nothing.
func (s *Service) Unsubscribe(ctx context.Context, token string) (projectID, name string, err error) {
	if !storable(token) {
		return "", "", ErrUnknownToken
	}
	row, err := s.write.UnsubscribeByAlertToken(ctx, token)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrUnknownToken
	}
	if err != nil {
		return "", "", recorded(ctx, fmt.Errorf("unsubscribe by alert token: %w", err))
	}
	return row.ProjectID, row.DisplayName, nil
}

// storable reports whether Postgres can hold s. It refuses text that isn't UTF-8
// or has a NUL, which anyone can put in a link, as an error rather than a miss.
func storable(s string) bool {
	return utf8.ValidString(s) && !strings.Contains(s, "\x00")
}

// recorded logs and records an error where it is found, and returns it.
func recorded(ctx context.Context, err error) error {
	slog.ErrorContext(ctx, "alerts failed", slogx.Error(err))
	telemetry.RecordError(ctx, err)
	return err
}
