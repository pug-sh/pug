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
	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/deps/postgres"
	commonreleasesv1 "github.com/pug-sh/pug/internal/gen/proto/common/releases/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

const (
	// maxAge is how old a note or a week can be when people are first emailed
	// about it, and how long the email may then wait to be sent. One about a surge
	// has sourceMaxWait.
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
	SendTrafficSource(ctx context.Context, to string, a coreemail.TrafficSourceAlert, idempotencyKey string) error
	SendWeekSummary(ctx context.Context, to string, a coreemail.WeekSummary, idempotencyKey string) error
}

type PassConfig struct {
	// Sends are the kinds to email. Of any other, a pass only logs what it would.
	Sends Kinds
	// APIBaseURL serves the unsubscribe page and DashboardBaseURL the app.
	// Neither ends in a slash.
	APIBaseURL, DashboardBaseURL string
}

// Result counts a pass's notes, those Held back since their project had enough
// emails for a day, the Weeks that stood out, and what became of the emails.
// Retried ones failed and wait for another try, and Failed ones don't.
type Result struct{ Notes, Held, Weeks, Queued, Sent, Retried, Failed, Canceled int }

// news is what an email is about: a note, or a week that stood out.
type news struct {
	kind          Kind
	projectID, id string
	details       []byte // A note's, which a later notes pass changes. A week's don't change.
}

func noteNews(n dbread.ListAlertNotesRow) news {
	return news{kind: Kind(n.Origin), projectID: n.ProjectID, id: n.ID, details: n.Details}
}

// Pass emails everyone who gets a kind of a project's alerts about each of its new
// notes of that kind, or its last week, once, and tries again what an earlier pass
// couldn't send. The emails about a week it only queues, for the next pass to send.
// Its error says that a read or a write failed, or a send that could have worked. A
// send the provider refused for good is only counted. Of a kind that isn't in
// cfg.Sends it writes and sends nothing, and with none in it m may be nil.
func (s *Service) Pass(ctx context.Context, m Mailer, cfg PassConfig, now time.Time) (Result, error) {
	var res Result
	notes, err := s.read.ListAlertNotes(ctx, postgres.NewTimestamptz(now.Add(-maxAge)))
	if err != nil {
		return res, recorded(ctx, fmt.Errorf("list notes: %w", err))
	}
	res.Notes = len(notes)
	var errs []error
	for _, n := range notes {
		if Kind(n.Origin) != TrafficGap {
			continue
		}
		if _, err := s.queue(ctx, noteNews(n), cfg.Sends.Has(TrafficGap), now, &res); err != nil {
			errs = append(errs, err)
		}
	}
	if err := s.queueSurges(ctx, notes, cfg.Sends.Has(TrafficSource), now, &res); err != nil {
		errs = append(errs, err)
	}
	var sends []string
	for _, kind := range []Kind{TrafficGap, TrafficSource, WeekSummary} {
		if cfg.Sends.Has(kind) {
			sends = append(sends, string(kind))
		}
	}
	if len(sends) > 0 {
		due, err := s.read.ListDueAlertEmails(ctx, dbread.ListDueAlertEmailsParams{
			DueBy: postgres.NewTimestamptz(now.Add(earlyBy)),
			Kinds: sends,
		})
		if err != nil {
			errs = append(errs, recorded(ctx, fmt.Errorf("list due emails: %w", err)))
		}
		for _, id := range due {
			if ctx.Err() != nil {
				break
			}
			if err := s.deliver(ctx, m, cfg, id, now, &res); err != nil {
				errs = append(errs, fmt.Errorf("email %s: %w", id, err))
			}
		}
	}
	// After the sending: a Monday has many weeks, and an alert can't wait for them.
	if ctx.Err() == nil {
		if err := s.queueWeeks(ctx, cfg.Sends.Has(WeekSummary), now, &res); err != nil {
			errs = append(errs, err)
		}
	}
	// One error for a pass out of time, not one for each email or week left.
	if err := ctx.Err(); err != nil {
		errs = append(errs, recorded(ctx, fmt.Errorf("cut short: %w", err)))
	}
	slog.InfoContext(ctx, "alerts pass", slog.String("sends", strings.Join(sends, " ")), slog.Int("notes", res.Notes),
		slog.Int("held", res.Held), slog.Int("weeks", res.Weeks), slog.Int("queued", res.Queued), slog.Int("sent", res.Sent),
		slog.Int("retried", res.Retried), slog.Int("failed", res.Failed), slog.Int("canceled", res.Canceled))
	return res, errors.Join(errs...)
}

// queue stores an email about n for each person who gets its kind of its project's
// alerts, unless they have one, and returns how many it stored. Unless the kind is
// sent, it only logs.
func (s *Service) queue(ctx context.Context, n news, sent bool, now time.Time, res *Result) (queued int, err error) {
	idName, noteID, weekID := "annotation_id", n.id, ""
	if n.kind == WeekSummary {
		idName, noteID, weekID = "week_summary_id", "", n.id
	}
	rows, err := s.read.ListAlertRecipients(ctx, dbread.ListAlertRecipientsParams{ProjectID: n.projectID})
	if err != nil {
		return 0, recorded(ctx, fmt.Errorf("list the recipients for %s %s: %w", idName, n.id, err))
	}
	people := 0
	for _, r := range rows {
		if !getsAlerts(r, n.kind) {
			continue
		}
		people++
		if !sent {
			continue
		}
		added, err := s.write.CreateAlertEmail(ctx, dbwrite.CreateAlertEmailParams{
			ID:               xid.New().String(),
			AnnotationID:     postgres.NewOptionalText(noteID),
			WeekSummaryID:    postgres.NewOptionalText(weekID),
			CustomerID:       r.CustomerID,
			UnsubscribeToken: rand.Text(),
			CreateTime:       postgres.NewTimestamptz(now),
			Details:          n.details,
		})
		if err != nil {
			return queued, recorded(ctx, fmt.Errorf("queue an email for %s %s: %w", idName, n.id, err))
		}
		queued += int(added)
		res.Queued += int(added) // Here, since a later one may fail.
	}
	attrs := []any{slog.String(idName, n.id), slog.String("project_id", n.projectID), slog.Int("people", people)}
	switch {
	case !sent:
		slog.InfoContext(ctx, "alert would be emailed", attrs...)
	case queued > 0:
		slog.InfoContext(ctx, "alert queued", append(attrs, slog.Int("queued", queued))...)
	}
	return queued, nil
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
		// Only a last try whose result was never stored leaves it so. The email may have
		// arrived, but only a surge's has to say so, and that is too old by then.
		err := fmt.Errorf("no result from the last of %d tries", maxTries)
		res.Failed++
		return errors.Join(recorded(ctx, err), s.store(ctx, id, stateFailed, err.Error()))
	}
	to, unwanted, err := s.recipient(ctx, e, now)
	if err != nil {
		return err
	}
	if unwanted != "" {
		slog.InfoContext(ctx, "alert canceled", slog.String("alert_email_id", id), slog.String("reason", unwanted),
			slog.Bool("may_have_arrived", e.MayHaveArrived))
		res.Canceled++
		return s.store(ctx, id, ended(e, stateCanceled), unwanted)
	}
	send, err := sender(ctx, m, cfg, id, e)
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
	sendErr := send(sendCtx, to)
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
		return s.store(ctx, id, ended(e, stateFailed), reason)
	case tries+1 == maxTries:
		res.Failed++
		return errors.Join(sendErr, s.store(ctx, id, stateFailed, reason))
	default:
		res.Retried++
		if e.MayHaveArrived {
			reason = "" // Stored, it would hide that an earlier try left no result. The log has it.
		}
		return errors.Join(sendErr, s.store(ctx, id, statePending, reason))
	}
}

// ended returns the state of an email that won't be tried again: state, or sent if
// it may have arrived, so that its surge counts as one that people heard of.
func ended(e dbread.GetPendingAlertEmailRow, state string) string {
	if e.MayHaveArrived {
		return stateSent
	}
	return state
}

// recipient returns the address an email goes to, or why it is no longer wanted.
func (s *Service) recipient(ctx context.Context, e dbread.GetPendingAlertEmailRow, now time.Time) (to, unwanted string, err error) {
	kind, maxWait := Kind(e.Kind), maxAge
	if kind == TrafficSource {
		maxWait = sourceMaxWait
	}
	switch {
	case e.NoteDismissed:
		return "", "the note was dismissed", nil
	case now.Sub(e.CreateTime.Time) > maxWait:
		return "", "no longer news", nil
	}
	if kind == TrafficSource {
		automated, err := s.nowAutomated(ctx, e)
		if err != nil {
			return "", "", err
		}
		if automated {
			return "", "most of its visitors look automated", nil
		}
	}
	rows, err := s.read.ListAlertRecipients(ctx, dbread.ListAlertRecipientsParams{
		ProjectID:  e.ProjectID,
		CustomerID: postgres.NewText(e.CustomerID),
	})
	if err != nil {
		return "", "", recorded(ctx, fmt.Errorf("read the recipient: %w", err))
	}
	if len(rows) == 0 || !getsAlerts(rows[0], kind) {
		return "", "the person no longer gets this project's alerts", nil
	}
	return rows[0].Email, "", nil
}

// sender returns what sends an email's alert to an address. Every try must say the
// same, since Resend refuses a repeated key with other content for good. So an
// alert is made of what the email's row keeps, and dates its chart by it.
func sender(ctx context.Context, m Mailer, cfg PassConfig, id string, e dbread.GetPendingAlertEmailRow) (func(ctx context.Context, to string) error, error) {
	switch Kind(e.Kind) {
	case TrafficSource:
		alert, err := sourceAlert(ctx, e, cfg)
		return func(ctx context.Context, to string) error { return m.SendTrafficSource(ctx, to, alert, id) }, err
	case WeekSummary:
		alert, err := weekAlert(e, cfg)
		return func(ctx context.Context, to string) error { return m.SendWeekSummary(ctx, to, alert, id) }, err
	case TrafficGap:
	}
	alert, err := gapAlert(ctx, e, cfg)
	return func(ctx context.Context, to string) error { return m.SendTrafficGap(ctx, to, alert, id) }, err
}

// decode reads the details of a note or a week into d.
func decode(id string, details []byte, d proto.Message) error {
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(details, d); err != nil {
		return fmt.Errorf("decode the details of %s: %w", id, err)
	}
	return nil
}

// zone is the reporting zone of an email's project, or UTC when it doesn't load
// here.
func zone(ctx context.Context, e dbread.GetPendingAlertEmailRow) *time.Location {
	loc, err := tzx.Load(e.ReportingTimezone)
	if err != nil {
		slog.WarnContext(ctx, "a project's reporting zone doesn't load here, so its alert is in UTC",
			slog.String("project_id", e.ProjectID), slogx.Error(err))
		return time.UTC
	}
	return loc
}

// chartURL is the app's own link to a project's chart: its window and its buckets.
func (cfg PassConfig) chartURL(projectID string, from, to time.Time, by insightsv1.Granularity) string {
	return fmt.Sprintf("%s/p/%s/overview?tf=%d&tt=%d&gr=%d", cfg.DashboardBaseURL, projectID, from.UnixMilli(), to.UnixMilli(), by)
}

// noteURL is a chartURL that opens an email's note.
func (cfg PassConfig) noteURL(e dbread.GetPendingAlertEmailRow, from, to time.Time, by insightsv1.Granularity) string {
	return cfg.chartURL(e.ProjectID, from, to, by) + "&note=" + e.SubjectID
}

func (cfg PassConfig) unsubscribeURL(e dbread.GetPendingAlertEmailRow) string {
	return cfg.APIBaseURL + Kind(e.Kind).UnsubscribePath() + "?token=" + e.UnsubscribeToken
}

// gapAlert is what an email about a traffic gap says. It leaves out the two
// numbers that extending the note changes, for an email queued before its row
// kept the note's details.
func gapAlert(ctx context.Context, e dbread.GetPendingAlertEmailRow, cfg PassConfig) (coreemail.TrafficGapAlert, error) {
	d := &annotationsv1.TrafficGapDetails{}
	if err := decode(e.SubjectID, e.Details, d); err != nil {
		return coreemail.TrafficGapAlert{}, err
	}
	loc := zone(ctx, e)
	days := d.GetDailyVisitorCounts()
	var last time.Time
	if d.HasLastVisitorTime() {
		last = d.GetLastVisitorTime().AsTime().In(loc)
	}
	version, released := lastRelease(d.GetLastRelease(), loc)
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
		ReleaseName:     version,
		ReleaseTime:     released,
		ChartURL:        cfg.noteURL(e, to.AddDate(0, 0, -chartDays), to, insightsv1.Granularity_GRANULARITY_DAY),
		UnsubscribeURL:  cfg.unsubscribeURL(e),
	}, nil
}

// lastRelease names the version that went out last before a gap, and gives when pug
// first saw it, in loc. Both are zero for none.
func lastRelease(r *commonreleasesv1.Release, loc *time.Location) (string, time.Time) {
	if r == nil {
		return "", time.Time{}
	}
	name := r.GetHostname()
	if !r.HasHostname() {
		name = r.GetVersion() + " on " + coreannotations.PlatformName(r.GetPlatform())
	}
	return name, r.GetReleaseTime().AsTime().In(loc)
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
