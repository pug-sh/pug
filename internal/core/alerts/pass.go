package alerts

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/deps/postgres"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

const (
	// maxAge is how old a note can be when people are first emailed about it,
	// and how long an email may then wait to be sent.
	maxAge = 24 * time.Hour
	// sendTimeout keeps a provider that hangs from using up the pass.
	sendTimeout = 30 * time.Second
	// storeTimeout bounds storing a try's result, which outlives the pass.
	storeTimeout = 5 * time.Second
	// earlyBy is how much before its time a try may be made. The CronJob
	// starts a few seconds early or late, so a 5 minute wait would often be 10.
	earlyBy = 30 * time.Second
	// chartDays is how much the linked chart shows.
	chartDays = 30
)

// retryWaits are the waits between an email's tries. They are few because only
// Resend knows a repeat: from another provider that takes each email but loses
// its answer, every try is one more copy.
var retryWaits = [...]time.Duration{5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour}

const maxTries = len(retryWaits) + 1

// The states of an alert email.
const (
	statePending  = "pending"
	stateSent     = "sent"
	stateFailed   = "failed"
	stateCanceled = "canceled"
)

// Mailer sends one alert email, and logs and records its own failures.
type Mailer interface {
	SendTrafficGap(ctx context.Context, to string, a coreemail.TrafficGapAlert, idempotencyKey string) error
}

type PassConfig struct {
	// Enabled off, a pass only logs what it would email.
	Enabled bool
	// APIBaseURL serves the unsubscribe page and DashboardBaseURL the app.
	// Neither ends in a slash.
	APIBaseURL, DashboardBaseURL string
}

// Result counts a pass's notes and what became of their emails. Retried ones
// failed and wait for another try, and Failed ones don't.
type Result struct{ Notes, Queued, Sent, Retried, Failed, Canceled int }

// Pass emails everyone who gets a project's alerts about each of its new traffic
// gap notes, once, and tries again what an earlier pass couldn't send. Its error
// says that a read or a write failed, or a send that could have worked. A send
// the provider refused for good is only counted. With cfg.Enabled off it writes
// and sends nothing, and m may be nil.
func (s *Service) Pass(ctx context.Context, m Mailer, cfg PassConfig, now time.Time) (Result, error) {
	var res Result
	notes, err := s.read.ListAlertNotes(ctx, postgres.NewTimestamptz(now.Add(-maxAge)))
	if err != nil {
		return res, recorded(ctx, fmt.Errorf("list notes: %w", err))
	}
	res.Notes = len(notes)
	var errs []error
	for _, n := range notes {
		if err := s.queue(ctx, n, cfg.Enabled, now, &res); err != nil {
			errs = append(errs, err)
		}
	}
	if cfg.Enabled {
		due, err := s.read.ListDueAlertEmails(ctx, postgres.NewTimestamptz(now.Add(earlyBy)))
		if err != nil {
			errs = append(errs, recorded(ctx, fmt.Errorf("list due emails: %w", err)))
		}
		for _, id := range due {
			// One error for a pass out of time, not one for each email left.
			if err := ctx.Err(); err != nil {
				errs = append(errs, recorded(ctx, fmt.Errorf("cut short: %w", err)))
				break
			}
			if err := s.deliver(ctx, m, cfg, id, now, &res); err != nil {
				errs = append(errs, fmt.Errorf("email %s: %w", id, err))
			}
		}
	}
	slog.InfoContext(ctx, "alerts pass", slog.Bool("enabled", cfg.Enabled), slog.Int("notes", res.Notes),
		slog.Int("queued", res.Queued), slog.Int("sent", res.Sent), slog.Int("retried", res.Retried),
		slog.Int("failed", res.Failed), slog.Int("canceled", res.Canceled))
	return res, errors.Join(errs...)
}

// queue stores an email about a note for each person who gets its project's
// alerts, unless they have one.
func (s *Service) queue(ctx context.Context, n dbread.ListAlertNotesRow, enabled bool, now time.Time, res *Result) error {
	rows, err := s.read.ListAlertRecipients(ctx, dbread.ListAlertRecipientsParams{ProjectID: n.ProjectID})
	if err != nil {
		return recorded(ctx, fmt.Errorf("list the recipients of note %s: %w", n.ID, err))
	}
	people, queued := 0, 0
	for _, r := range rows {
		if !getsAlerts(r, TrafficGap) {
			continue
		}
		people++
		if !enabled {
			continue
		}
		added, err := s.write.CreateAlertEmail(ctx, dbwrite.CreateAlertEmailParams{
			ID:               xid.New().String(),
			AnnotationID:     n.ID,
			CustomerID:       r.CustomerID,
			UnsubscribeToken: rand.Text(),
			CreateTime:       postgres.NewTimestamptz(now),
		})
		if err != nil {
			return recorded(ctx, fmt.Errorf("queue an email about note %s: %w", n.ID, err))
		}
		queued += int(added)
		res.Queued += int(added) // Here, since a later one may fail.
	}
	attrs := []any{slog.String("annotation_id", n.ID), slog.String("project_id", n.ProjectID), slog.Int("people", people)}
	switch {
	case !enabled:
		slog.InfoContext(ctx, "alert would be emailed", attrs...)
	case queued > 0:
		slog.InfoContext(ctx, "alert queued", append(attrs, slog.Int("queued", queued))...)
	}
	return nil
}

// getsAlerts reports whether r's person is sent a kind of alert. It leaves out an
// address nobody proved is theirs, and the demo accounts, which nobody reads.
func getsAlerts(r dbread.ListAlertRecipientsRow, kind Kind) bool {
	return kindsOf(r).Has(kind) && r.EmailVerified && !coreauth.IsDemoAccount(r.Email)
}

// deliver makes one try of a due email, or closes it when it shouldn't go any
// more. It reads the email again first: sending the ones before it takes time.
func (s *Service) deliver(ctx context.Context, m Mailer, cfg PassConfig, id string, now time.Time, res *Result) error {
	e, err := s.read.GetPendingAlertEmail(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // Its project was purged, or another pass closed it.
	}
	if err != nil {
		return recorded(ctx, fmt.Errorf("read: %w", err))
	}
	tries := int(e.AttemptCount)
	if tries >= maxTries {
		// Only a last try whose result was never stored leaves it so.
		err := fmt.Errorf("no result from the last of %d tries", maxTries)
		res.Failed++
		return errors.Join(recorded(ctx, err), s.store(ctx, id, stateFailed, err.Error()))
	}
	to, unwanted, err := s.recipient(ctx, e, now)
	if err != nil {
		return err
	}
	if unwanted != "" {
		slog.InfoContext(ctx, "alert canceled", slog.String("alert_email_id", id), slog.String("reason", unwanted))
		res.Canceled++
		return s.store(ctx, id, stateCanceled, unwanted)
	}
	alert, err := gapAlert(ctx, e, cfg)
	if err != nil {
		return recorded(ctx, err)
	}

	// Counted first, or a job that dies while sending would send it every time. The
	// wait starts with the pass: counted from a try made late in one, 5 minutes
	// would miss the next pass and take 10.
	next := now
	if tries < len(retryWaits) {
		next = now.Add(retryWaits[tries])
	}
	counted, err := s.write.StartAlertEmailTry(ctx, dbwrite.StartAlertEmailTryParams{
		ID:              id,
		AttemptCount:    e.AttemptCount,
		NextAttemptTime: postgres.NewTimestamptz(next),
	})
	if err != nil {
		return recorded(ctx, fmt.Errorf("count a try: %w", err))
	}
	if counted == 0 {
		return nil // Another pass made this try.
	}

	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	sendErr := m.SendTrafficGap(sendCtx, to, alert, id)
	if sendErr == nil {
		res.Sent++
		return s.store(ctx, id, stateSent, "")
	}
	// The table holds ids, not addresses, and a provider may name the address. Its
	// words can also hold what Postgres refuses in text.
	reason := strings.ReplaceAll(sendErr.Error(), to, "the recipient")
	reason = strings.ToValidUTF8(strings.ReplaceAll(reason, "\x00", ""), "")
	switch {
	case coreemail.IsPermanentError(sendErr):
		res.Failed++
		return s.store(ctx, id, stateFailed, reason)
	case tries+1 == maxTries:
		res.Failed++
		return errors.Join(sendErr, s.store(ctx, id, stateFailed, reason))
	default:
		res.Retried++
		return errors.Join(sendErr, s.store(ctx, id, statePending, reason))
	}
}

// recipient returns the address an email goes to, or why it is no longer wanted.
func (s *Service) recipient(ctx context.Context, e dbread.GetPendingAlertEmailRow, now time.Time) (to, unwanted string, err error) {
	switch {
	case e.NoteDismissed:
		return "", "the note was dismissed", nil
	case now.Sub(e.CreateTime.Time) > maxAge:
		return "", "no longer news", nil
	}
	rows, err := s.read.ListAlertRecipients(ctx, dbread.ListAlertRecipientsParams{
		ProjectID:  e.ProjectID,
		CustomerID: postgres.NewText(e.CustomerID),
	})
	if err != nil {
		return "", "", recorded(ctx, fmt.Errorf("read the recipient: %w", err))
	}
	if len(rows) == 0 || !getsAlerts(rows[0], TrafficGap) {
		return "", "the person no longer gets this project's alerts", nil
	}
	return rows[0].Email, "", nil
}

// gapAlert is what an email says. Every try must say the same, since Resend
// refuses a repeated key with other content for good. So it leaves out the two
// numbers that extending the note changes, and dates the linked chart by the email.
func gapAlert(ctx context.Context, e dbread.GetPendingAlertEmailRow, cfg PassConfig) (coreemail.TrafficGapAlert, error) {
	d := &annotationsv1.TrafficGapDetails{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(e.Details, d); err != nil {
		return coreemail.TrafficGapAlert{}, fmt.Errorf("decode the details of note %s: %w", e.AnnotationID, err)
	}
	loc, err := tzx.Load(e.ReportingTimezone)
	if err != nil {
		slog.WarnContext(ctx, "a project's reporting zone doesn't load here, so its alert is in UTC",
			slog.String("project_id", e.ProjectID), slogx.Error(err))
		loc = time.UTC
	}
	days := d.GetDailyVisitorCounts()
	var last time.Time
	if d.HasLastVisitorTime() {
		last = d.GetLastVisitorTime().AsTime().In(loc)
	}
	to := e.CreateTime.Time
	return coreemail.TrafficGapAlert{
		ProjectName:              e.ProjectName,
		UsualDailyVisitorCount:   d.GetUsualDailyVisitorCount(),
		FirstWindowVisitorCount:  d.GetFirstWindowVisitorCount(),
		SecondWindowVisitorCount: d.GetSecondWindowVisitorCount(),
		DailyVisitorCounts:       days,
		// The note starts with the second to last of the days.
		FirstDay:        e.StartTime.Time.Add(time.Duration(2-len(days)) * 24 * time.Hour).In(loc),
		LastVisitorTime: last,
		// The app's own link to a note: its chart's window, its buckets, its id.
		ChartURL: fmt.Sprintf("%s/p/%s/overview?tf=%d&tt=%d&gr=%d&note=%s", cfg.DashboardBaseURL, e.ProjectID,
			to.AddDate(0, 0, -chartDays).UnixMilli(), to.UnixMilli(), insightsv1.Granularity_GRANULARITY_DAY, e.AnnotationID),
		UnsubscribeURL: cfg.APIBaseURL + "/alerts/unsubscribe?token=" + e.UnsubscribeToken,
	}, nil
}

// store writes what became of an email, also once the pass is cut short: an
// email that went but isn't stored as sent goes again.
func (s *Service) store(ctx context.Context, id, state, reason string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	if err := s.write.SetAlertEmailState(ctx, dbwrite.SetAlertEmailStateParams{ID: id, State: state, Error: reason}); err != nil {
		return recorded(ctx, fmt.Errorf("store %s: %w", state, err))
	}
	return nil
}
