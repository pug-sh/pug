package notes

import (
	"context"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// The next-step rule: docs/architecture/notes-pass.md's "Outcome".
const (
	// stepWindow is how long after a visitor's first page view a next step
	// counts.
	stepWindow = 24 * time.Hour
	// conversionName matches the kind of a site's own event that reads as a
	// conversion.
	conversionName = `(?i)(sign.?up|regist|purchase|order|checkout|subscri|trial|book|reserv|appointment|lead|contact|enquir|inquir|demo|quote|download|install|apply|join|waitlist|upgrade)`
	// lookingName matches one that reads as only looking at something, such as
	// quote_hovered.
	lookingName = `(?i)(hover|view|seen|impression|shown)`
	// callToAction matches a click's text that reads as a call to action.
	callToAction = `(?i)\b(book|buy|order|subscribe|sign ?up|get started|start|try|contact|call|whatsapp|download|join|register|demo|enquire|quote|apply|checkout|add to cart|pricing)\b`
	// maxActionRunes is the longest click text that can read as a call to
	// action: a button's, not a paragraph's.
	maxActionRunes = 40
	// contactLink matches a click's href that calls or writes to somebody, or
	// books a time. A link that only shares the page names nobody ("mailto:",
	// "https://wa.me/"), so it doesn't match.
	contactLink = `(?i)^((tel|sms|mailto|whatsapp):[^?]|https?://(wa\.me/[^?]|(api|web)\.whatsapp\.com/send/?\?phone=|calendly\.com/|cal\.com/))`
	// notAGoalForm matches the path or action of a form for signing in or
	// searching, which visitors send with no step toward anything.
	notAGoalForm = `(?i)(sign.?in|log.?in|auth|password|search)`
)

// stepKinds are the conversions of pug's event catalog, each a next step.
var stepKinds = []string{
	"signup", "trial_started", "subscription_started", "checkout_started", "add_to_cart", "purchase",
	"payment_succeeded", "app_install", "file_downloaded",
}

// catalogKinds are the kinds of pug's event catalog (proto/common/events/v1),
// sorted. A site's own event is one whose kind isn't among them.
var catalogKinds = catalog()

// catalog returns the kind of every message of pug's event catalog, sorted.
func catalog() []string {
	var kinds []string
	protoregistry.GlobalFiles.RangeFilesByPackage("common.events.v1", func(fd protoreflect.FileDescriptor) bool {
		msgs := fd.Messages()
		for i := range msgs.Len() {
			if kind, _ := proto.GetExtension(msgs.Get(i).Options(), commoneventsv1.E_Kind).(string); kind != "" {
				kinds = append(kinds, kind)
			}
		}
		return true
	})
	slices.Sort(kinds)
	return kinds
}

// ownConversion is an event of the site's own whose kind reads as a
// conversion.
func ownConversion() chq.Condition {
	return chq.And(
		chq.RawCond("NOT has(?, e.kind)", catalogKinds),
		chq.RawCond("match(e.kind, ?)", conversionName),
		chq.RawCond("NOT match(e.kind, ?)", lookingName),
	)
}

// nextStep is the next-step rule: a conversion of pug's catalog, an event of
// the site's own that reads as one, a click on a short text that reads as a
// call to action or on a link that contacts somebody or books a time, or a form
// sent from a page, or to an action, that isn't for signing in or searching. It
// reads a click's text and href only to judge it. Its columns are those of an
// events scan with the alias e.
func nextStep() chq.Condition {
	text, href, action := chq.PropertyExprAliased("text", "e"), chq.PropertyExprAliased("href", "e"), chq.PropertyExprAliased("action", "e")
	return chq.Or(
		chq.RawCond("has(?, e.kind)", stepKinds),
		ownConversion(),
		chq.And(
			chq.Eq("e.kind", "click"),
			chq.Or(
				chq.And(
					chq.RawCond("lengthUTF8("+text+") BETWEEN 1 AND ?", maxActionRunes),
					chq.RawCond("match("+text+", ?)", callToAction),
				),
				chq.RawCond("match("+href+", ?)", contactLink),
			),
		),
		chq.And(
			chq.Eq("e.kind", "form_submit"),
			chq.RawCond("NOT match(concat(e.pathname, ' ', "+action+"), ?)", notAGoalForm),
		),
	)
}

// outcome counts what the visitors from domain to the project over span did:
// how many took a next step. A note keeps the usual counts stored when it
// started; one with none stored, a new note or one written before pug counted
// them, counts them over the historyDays before its start.
func (r reader) outcome(ctx context.Context, projectID, domain string, span coreannotations.Span,
	stored *annotationsv1.TrafficSourceOutcome,
) (*annotationsv1.TrafficSourceOutcome, error) {
	visitors, stepped, err := r.nextSteps(ctx, projectID, domain, span.Start, span.End)
	if err != nil {
		return nil, err
	}
	usualVisitors, usualStepped := stored.GetUsualVisitorCount(), stored.GetUsualNextStepVisitorCount()
	if stored == nil {
		from := span.Start.Add(-historyDays * 24 * time.Hour)
		if usualVisitors, usualStepped, err = r.nextSteps(ctx, projectID, "", from, span.Start); err != nil {
			return nil, err
		}
	}
	return annotationsv1.TrafficSourceOutcome_builder{
		VisitorCount:              proto.Int64(visitors),
		NextStepVisitorCount:      proto.Int64(stepped),
		UsualVisitorCount:         proto.Int64(usualVisitors),
		UsualNextStepVisitorCount: proto.Int64(usualStepped),
	}.Build(), nil
}

// nextSteps returns the project's distinct visitors with a page view over
// [from, to), from domain unless it is "", and how many of them took a next
// step within stepWindow of their first such page view, so up to a stepWindow
// after to. A visitor is a distinct id, as in the note's own count, but a step is
// its person's: identify() gives a visitor another id, under which they sign up
// or buy. It reads events, those that ingest didn't tag as a bot's.
func (r reader) nextSteps(ctx context.Context, projectID, domain string, from, to time.Time) (visitors, stepped int64, err error) {
	arrivals := chq.NewQuery().
		Select("e.distinct_id AS distinct_id", profiles.IdentityUserKeyExpr()+" AS user_key", "min(e.occur_time) AS arrived_at").
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.Eq("e.kind", "page_view"),
			chq.BotFilter(false, "e"),
			chq.When(domain != "", chq.Eq("e.referrer_domain", domain)),
			chq.Gte("e.occur_time", from.UTC()),
			chq.Lt("e.occur_time", to.UTC()),
		).
		GroupBy("distinct_id", "user_key")
	steps := chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS user_key", "e.occur_time AS occur_time").
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.BotFilter(false, "e"),
			chq.Gte("e.occur_time", from.UTC()),
			chq.Lt("e.occur_time", to.Add(stepWindow).UTC()),
			nextStep(),
		)
	query, args, err := profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		With("arrivals", arrivals).
		With("steps", steps).
		Select("uniqExact(a.distinct_id)").
		SelectExpr("uniqExactIf(a.distinct_id, s.occur_time >= a.arrived_at AND s.occur_time < a.arrived_at + toIntervalSecond(?))",
			int64(stepWindow/time.Second)).
		From("arrivals AS a LEFT JOIN steps AS s ON s.user_key = a.user_key").
		WithJoinDefaults().
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return 0, 0, fmt.Errorf("build the next steps query: %w", err)
	}
	var v, s uint64
	if err := r.ch.QueryRow(ctx, query, args...).Scan(&v, &s); err != nil {
		return 0, 0, fmt.Errorf("read next steps: %w", err)
	}
	return int64(v), int64(s), nil
}
