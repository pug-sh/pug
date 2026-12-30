package customers

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"golang.org/x/crypto/bcrypt"
)

// ErrPasswordTooLong is returned when a password exceeds bcrypt's 72-byte input
// limit. Proto validation enforces the same bound at the interceptor, so this is
// reached only by direct/non-RPC callers.
var ErrPasswordTooLong = errors.New("password is too long")

// ErrNotFound means that no account has the email.
var ErrNotFound = errors.New("no account has this email")

type Service struct {
	read  *dbread.Queries
	write *dbwrite.Queries
}

func NewService(pgW *pgxpool.Pool) *Service {
	// Reads go to the write pool too: the SSO check must see a Require SSO just turned on.
	return &Service{read: dbread.New(pgW), write: dbwrite.New(pgW)}
}

// SetPassword hashes and stores a password for the given customer (used by the
// authenticated dashboard SetPassword RPC so magic-link accounts can gain a
// password). It overwrites any existing hash. An account whose domain requires SSO
// gets *coreorgs.SSORequiredError, since sign-in would refuse the password anyway.
func (s *Service) SetPassword(ctx context.Context, customerID, password string) error {
	email, err := s.read.GetCustomerEmailByID(ctx, customerID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to get customer email", slogx.Error(err), slog.String("customer_id", customerID))
		telemetry.RecordError(ctx, err)
		return err
	}
	if err := coreorgs.CheckSignInInTx(ctx, s.read, email, ""); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		if errors.Is(err, bcrypt.ErrPasswordTooLong) {
			return ErrPasswordTooLong
		}
		slog.ErrorContext(ctx, "failed to hash password", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	if _, err := s.write.UpdateCustomerPasswordHash(ctx, dbwrite.UpdateCustomerPasswordHashParams{
		ID:           customerID,
		PasswordHash: string(hash),
	}); err != nil {
		slog.ErrorContext(ctx, "failed to update customer password hash", slogx.Error(err), slog.String("customer_id", customerID))
		telemetry.RecordError(ctx, err)
		return err
	}
	return nil
}

// OptOutOfAnalytics ends the events about an account's use of pug, as its owner asked (docs/architecture/self-analytics.md). It
// returns the account as it was before: one that opted out already keeps the time and the actor of then.
func (s *Service) OptOutOfAnalytics(ctx context.Context, email, actor string) (dbread.Customer, error) {
	return s.changeByEmail(ctx, email, func(id string) error {
		return s.write.OptCustomerOutOfAnalytics(ctx, dbwrite.OptCustomerOutOfAnalyticsParams{ID: id, Actor: actor})
	})
}

// OptInToAnalytics takes that back from now on, and returns the account as it was before.
func (s *Service) OptInToAnalytics(ctx context.Context, email string) (dbread.Customer, error) {
	return s.changeByEmail(ctx, email, func(id string) error { return s.write.OptCustomerInToAnalytics(ctx, id) })
}

func (s *Service) changeByEmail(ctx context.Context, email string, change func(id string) error) (dbread.Customer, error) {
	before, err := s.read.GetCustomerByEmail(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) {
		return dbread.Customer{}, ErrNotFound
	}
	if err == nil {
		err = change(before.ID)
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to change whether events are sent about a customer", slogx.Error(err))
		telemetry.RecordError(ctx, err)
	}
	return before, err
}
