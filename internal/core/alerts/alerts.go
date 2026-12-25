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
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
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

// Kind is a kind of alert email: the origin, as annotations.origin stores it, of
// the notes it is about, or WeekSummary, which is about no note.
type Kind string

const (
	// TrafficGap says that the project's visitors fell far below usual.
	TrafficGap Kind = "ORIGIN_TRAFFIC_GAP"
	// TrafficSource says that a source sends it far more visitors than usual.
	TrafficSource Kind = "ORIGIN_TRAFFIC_SOURCE"
	// WeekSummary says how last week went, when something stood out in it.
	WeekSummary Kind = "WEEK_SUMMARY"
)

// UnsubscribePath is where the server answers the unsubscribe links of a kind. A
// release from before there were kinds stops the traffic gap emails for any token
// it is given, so another kind's links lead where it has no page.
func (k Kind) UnsubscribePath() string {
	switch k {
	case TrafficSource:
		return "/alerts/unsubscribe/traffic-source"
	case WeekSummary:
		return "/alerts/unsubscribe/week-summary"
	case TrafficGap:
	}
	return "/alerts/unsubscribe"
}

// Kinds are the kinds of alert email that a person gets, or that a deployment
// sends, which the settings in its tags say.
type Kinds struct {
	TrafficGap    bool `env:"PUG_ALERT_EMAILS_ENABLED,default=false"`
	TrafficSource bool `env:"PUG_TRAFFIC_SOURCE_EMAILS_ENABLED,default=false"`
	WeekSummary   bool `env:"PUG_WEEKLY_EMAILS_ENABLED,default=false"`
}

// Has reports whether kind is one of k.
func (k Kinds) Has(kind Kind) bool {
	switch kind {
	case TrafficGap:
		return k.TrafficGap
	case TrafficSource:
		return k.TrafficSource
	case WeekSummary:
		return k.WeekSummary
	}
	return false
}

// Alert is what an email's unsubscribe token stands for.
type Alert struct {
	Kind                   Kind
	ProjectID, ProjectName string
}

type Service struct {
	read  *dbread.Queries
	write *dbwrite.Queries
	notes *coreannotations.Service
}

// NewService reads from the writer too, so that a choice holds from the moment
// it is made.
func NewService(pgW *pgxpool.Pool) *Service {
	return &Service{read: dbread.New(pgW), write: dbwrite.New(pgW), notes: coreannotations.NewService(pgW)}
}

// Subscribed returns the kinds of a project's alert emails that a person gets.
// Each is the choice they made. Without one, the two alerts are on for an admin or
// a member and off for a viewer, and the weekly email is off for everyone.
func (s *Service) Subscribed(ctx context.Context, customerID, projectID string) (Kinds, error) {
	rows, err := s.read.ListAlertRecipients(ctx, dbread.ListAlertRecipientsParams{
		ProjectID:  projectID,
		CustomerID: postgres.NewText(customerID),
	})
	if err != nil {
		return Kinds{}, recorded(ctx, fmt.Errorf("read alert subscription: %w", err))
	}
	if len(rows) == 0 {
		return Kinds{}, ErrNotMember
	}
	return kindsOf(rows[0]), nil
}

func kindsOf(r dbread.ListAlertRecipientsRow) Kinds {
	return Kinds{TrafficGap: r.TrafficGapSubscribed, TrafficSource: r.TrafficSourceSubscribed, WeekSummary: r.WeekSummarySubscribed}
}

// SetSubscribed stores a person's choice about one kind of a project's alert
// emails, which holds whatever role they have later. The other kinds stay as
// they are.
func (s *Service) SetSubscribed(ctx context.Context, customerID, projectID string, kind Kind, subscribed bool) error {
	params := dbwrite.SetAlertSubscriptionParams{CustomerID: customerID, ProjectID: projectID}
	choice := pgtype.Bool{Bool: subscribed, Valid: true}
	switch kind {
	case TrafficGap:
		params.TrafficGap = choice
	case TrafficSource:
		params.TrafficSource = choice
	case WeekSummary:
		params.WeekSummary = choice
	}
	n, err := s.write.SetAlertSubscription(ctx, params)
	if err != nil {
		return recorded(ctx, fmt.Errorf("set alert subscription: %w", err))
	}
	if n == 0 {
		return ErrNotMember
	}
	return nil
}

// AlertByToken returns what an email's unsubscribe token stands for. It changes
// nothing.
func (s *Service) AlertByToken(ctx context.Context, token string) (Alert, error) {
	if !storable(token) {
		return Alert{}, ErrUnknownToken
	}
	row, err := s.read.GetAlertByToken(ctx, token)
	if errors.Is(err, pgx.ErrNoRows) {
		return Alert{}, ErrUnknownToken
	}
	if err != nil {
		return Alert{}, recorded(ctx, fmt.Errorf("read alert by token: %w", err))
	}
	return Alert{Kind: Kind(row.Kind), ProjectID: row.ProjectID, ProjectName: row.ProjectName}, nil
}

// Unsubscribe turns off the kind of alert email that a token's email is, or every
// kind, for the person and project the token names. Doing it again changes
// nothing.
func (s *Service) Unsubscribe(ctx context.Context, token string, every bool) (Alert, error) {
	if !storable(token) {
		return Alert{}, ErrUnknownToken
	}
	row, err := s.write.UnsubscribeByAlertToken(ctx, dbwrite.UnsubscribeByAlertTokenParams{
		UnsubscribeToken: token,
		EveryKind:        every,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Alert{}, ErrUnknownToken
	}
	if err != nil {
		return Alert{}, recorded(ctx, fmt.Errorf("unsubscribe by alert token: %w", err))
	}
	return Alert{Kind: Kind(row.Kind), ProjectID: row.ProjectID, ProjectName: row.ProjectName}, nil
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
