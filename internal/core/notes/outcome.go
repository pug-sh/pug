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
	// pendingWindow is how long after that page view a visitor with no next step
	// counts as pending. The last pass that judges a day runs minutes before the
	// next day ends, and that day is an hour short when clocks go forward, so a
	// full stepWindow would leave the day's last visitors pending for good.
	pendingWindow = 22 * time.Hour
	// conversionName matches the words of a site's own event kind that read as a
	// conversion. Those in its last group must end there: a bookmark is no
	// booking, a leaderboard no lead and an installment no install.
	conversionName = `(?i)\b(signup|sign(ed)? up\b|regist(er|rat)|purchas|(pre)?order|check ?out|subscri|trial|reserv|appointment|contact|enquir|inquir|quote|download|apply|waitlist|upgrad|` +
		`(book(s|ed|ings?)?|leads?|demos?|install(s|ed|ation)?|join(s|ed)?)\b)`
	// notConvertedName matches the words of one that only looked at something
	// (quote_hovered, but not interview_booked), failed, was called off or undone
	// (signup_failed, booking_cancelled), or set a list's order or filter.
	notConvertedName = `(?i)((^|[^r])view|overview|hover|seen|impression|shown|` +
		`fail|error|invalid|blocked|\bdenied\b|declin|reject|abandon|cancel|refund|expir|\bend(ed|ing)\b|remov|delet|dismiss|skip|\bclosed?\b|` +
		`filter|\bsort)`
	// callToAction matches a click's text that reads as a call to action.
	callToAction = `(?i)\b(book|buy|order|subscribe|sign[- ]?up|get started|start|try|contact|call|whatsapp|download|join|register|demo|enquire|quote|apply|checkout|add to cart|pricing)\b`
	// shareText matches one that offers to share the page: "Share on WhatsApp",
	// but not "Join our share market course".
	shareText = `(?i)\bshare (on|to|via|with|by|this|it)\b`
	// maxActionRunes is the longest click text that can read as a call to
	// action: a button's, not a paragraph's.
	maxActionRunes = 40
	// contactLink matches a click's href that calls or writes to somebody, or
	// books a time. The browser SDK sends "redacted" for a number, an address or
	// the code of a chat or group. A link that only shares the page names nobody
	// ("mailto:", "https://wa.me/"), so it doesn't match, nor does a public
	// Telegram name, such as a channel's, or a WhatsApp group's invite. A Telegram
	// group's invite reads as a number does, so it matches.
	contactLink = `(?i)^((tel|sms|mailto|whatsapp|tg|facetime|facetime-audio|skype|callto|sips?):[^?]|` +
		`https?://(wa\.me/[^?]|((api|web|www)\.)?whatsapp\.com/send/?\?phone=|api\.whatsapp\.com/redacted|` +
		`(t\.me|telegram\.(me|dog))/redacted|calendly\.com/|cal\.com/))`
	// shareLink matches the href the browser SDK sends for a link that only shares
	// the page by email, text message or WhatsApp.
	shareLink = `(?i)^((mailto|sms|whatsapp):|https?://(wa\.me|((api|web|www)\.)?whatsapp\.com/send)/?)$`
	// notAGoalForm matches the words of the page or action of a form for signing
	// in or out or for searching, which visitors send with no step toward
	// anything. It doesn't match designing, authors, authentic or research.
	notAGoalForm = `(?i)((sign|log)(in|out)([^g]|$)|\b(sign|log) (in|out)\b|auth(\b|enticat|ori[sz]|[nz]\b)|password|(^|[^e])search)`
)

// stepKinds are the conversions of pug's event catalog, each a next step.
var stepKinds = []string{
	"signup", "trial_started", "trial_converted", "subscription_started", "checkout_started", "add_to_cart",
	"purchase", "payment_succeeded", "app_install", "file_downloaded",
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

// words is the SQL of an expression's words with one space between them, so that
// a pattern's \b finds where a word starts and ends: tour_booked, tourBooked and
// tour-booked are all "tour booked".
func words(expr string) string {
	return "replaceRegexpAll(" + expr + `, '([a-z])([A-Z])|[^A-Za-z]+', '\\1 \\2')`
}

// ownConversion is an event of the site's own whose kind reads as a conversion
// that went through.
func ownConversion() chq.Condition {
	return chq.And(
		chq.RawCond("NOT has(?, e.kind)", catalogKinds),
		chq.RawCond("match("+words("e.kind")+", ?)", conversionName),
		chq.RawCond("NOT match("+words("e.kind")+", ?)", notConvertedName),
	)
}

// nextStep is the next-step rule: a conversion of pug's catalog, an event of
// the site's own that reads as one, a click on a short text that reads as a
// call to action or on a link that contacts somebody or books a time, or a form
// that isn't for signing in or out or for searching. A click that only shares
// the page is none, though its text may say WhatsApp. It judges a form by its
// page's path and its action's, never by the action's hostname, which is the same
// for each of a site's forms, and reads a click's text and href only to judge it.
// Its columns are those of an events scan with the alias e.
func nextStep() chq.Condition {
	text, href, action := chq.PropertyExprAliased("text", "e"), chq.PropertyExprAliased("href", "e"), chq.PropertyExprAliased("action", "e")
	form := "concat(e.pathname, ' ', replaceRegexpOne(" + action + ", '^[A-Za-z]+://[^/]*', ''))"
	return chq.Or(
		chq.RawCond("has(?, e.kind)", stepKinds),
		ownConversion(),
		chq.And(
			chq.Eq("e.kind", "click"),
			chq.Or(
				chq.And(
					chq.RawCond("lengthUTF8("+text+") BETWEEN 1 AND ?", maxActionRunes),
					chq.RawCond("match("+text+", ?)", callToAction),
					chq.RawCond("NOT match("+text+", ?)", shareText),
					chq.RawCond("NOT match("+href+", ?)", shareLink),
				),
				chq.RawCond("match("+href+", ?)", contactLink),
			),
		),
		chq.And(
			chq.Eq("e.kind", "form_submit"),
			chq.RawCond("NOT match("+words(form)+", ?)", notAGoalForm),
		),
	)
}

// outcome counts what the visitors from domain to the project over span did: how many took a next step, and how many of
// the project's visitors usually do in as much time. It keeps kept's usual counts when it has them: those of the note's
// last write, or nil when the note covers more time than it did then.
func (r reader) outcome(ctx context.Context, projectID, domain string, created time.Time, loc *time.Location, span coreannotations.Span,
	kept *annotationsv1.TrafficSourceOutcome,
) (*annotationsv1.TrafficSourceOutcome, error) {
	counts, err := r.nextSteps(ctx, projectID, domain, span)
	if err != nil {
		return nil, err
	}
	o := proto.CloneOf(kept)
	if !kept.HasUsualNextStepVisitorsInSpan() {
		if o, err = r.usualOutcome(ctx, projectID, created, loc, span); err != nil {
			return nil, err
		}
	}
	o.SetVisitorCount(counts[0].visitors)
	o.SetNextStepVisitorCount(counts[0].stepped)
	o.SetPendingVisitorCount(counts[0].pending)
	return o, nil
}

// usualOutcome counts what is usual for the project before a note over span, whatever brought its visitors: how many it
// had over the historyDays before and how many of them took a next step, and the average of how many did over each of
// earlierSpans, when there are any. No visitor from before the project was created counts, since an event dated then is an
// import's or a wrong clock's.
func (r reader) usualOutcome(ctx context.Context, projectID string, created time.Time, loc *time.Location, span coreannotations.Span) (*annotationsv1.TrafficSourceOutcome, error) {
	history := coreannotations.Span{Start: span.Start.Add(-historyDays * 24 * time.Hour), End: span.Start}
	first, err := r.firstPageViews(ctx, []string{projectID}, map[string]time.Time{projectID: created}, history.Start.Add(-24*time.Hour), history.End)
	if err != nil {
		return nil, err
	}
	if created.After(history.Start) {
		history.Start = created
	}
	spans := []coreannotations.Span{history}
	if tracked, ok := first[projectID]; ok {
		spans = append(spans, earlierSpans(span, tracked, loc)...)
	}
	counts, err := r.nextSteps(ctx, projectID, "", spans...)
	if err != nil {
		return nil, err
	}
	o := annotationsv1.TrafficSourceOutcome_builder{
		UsualVisitorCount:         proto.Int64(counts[0].visitors),
		UsualNextStepVisitorCount: proto.Int64(counts[0].stepped),
	}.Build()
	if earlier := counts[1:]; len(earlier) > 0 {
		var stepped int64
		for _, c := range earlier {
			stepped += c.stepped
		}
		o.SetUsualNextStepVisitorsInSpan(float64(stepped) / float64(len(earlier)))
	}
	return o, nil
}

// earlierSpans returns span's hours on the days before it, latest first: from and to the same local times in loc, a whole
// number of days back and historyDays at most. None overlaps the next, so a span of more than a day has fewer. None starts
// before tracked, when pug began to track the site.
func earlierSpans(span coreannotations.Span, tracked time.Time, loc *time.Location) []coreannotations.Span {
	start, end := span.Start.In(loc), span.End.In(loc)
	next := start
	var spans []coreannotations.Span
	for days := 1; days <= historyDays; days++ {
		earlier := coreannotations.Span{Start: start.AddDate(0, 0, -days), End: end.AddDate(0, 0, -days)}
		if earlier.Start.Before(tracked) {
			break
		}
		// AddDate moves a local time that a clock change skips, so each is checked: it can end after the next one starts,
		// though the others don't, or before it starts itself.
		if earlier.End.After(next) || !earlier.End.After(earlier.Start) {
			continue
		}
		spans = append(spans, earlier)
		next = earlier.Start
	}
	return spans
}

// stepCounts counts visitors, those who took a next step, and those who took
// none but still have time to.
type stepCounts struct{ visitors, stepped, pending int64 }

// nextSteps counts, for each of spans, the project's distinct visitors with a
// page view in it, from domain unless it is "", and those of them who took a next
// step within stepWindow of their first such page view, so up to a stepWindow
// after the span. A visitor with page views in several spans counts in each. A
// visitor is a distinct id, as in the note's own count, but a step is its
// person's: identify() gives a visitor another id, under which they sign up or
// buy. It reads events, those that ingest didn't tag as a bot's.
func (r reader) nextSteps(ctx context.Context, projectID, domain string, spans ...coreannotations.Span) ([]stepCounts, error) {
	from, to := spans[0].Start, spans[0].End
	starts, ends := make([]int64, len(spans)), make([]int64, len(spans))
	for i, span := range spans {
		starts[i], ends[i] = span.Start.UnixMilli(), span.End.UnixMilli()
		if span.Start.Before(from) {
			from = span.Start
		}
		if span.End.After(to) {
			to = span.End
		}
	}
	arrivals := chq.NewQuery().
		Select("e.distinct_id AS distinct_id", profiles.IdentityUserKeyExpr()+" AS user_key", "min(e.occur_time) AS arrived_at").
		SelectExpr("arrayJoin(arrayFilter((n, since, until) -> toUnixTimestamp64Milli(e.occur_time) >= since AND toUnixTimestamp64Milli(e.occur_time) < until, "+
			"arrayEnumerate(?), ?, ?)) AS span", starts, starts, ends).
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.Eq("e.kind", "page_view"),
			chq.BotFilter(false, "e"),
			chq.When(domain != "", chq.Eq("e.referrer_domain", domain)),
			chq.Gte("e.occur_time", from.UTC()),
			chq.Lt("e.occur_time", to.UTC()),
		).
		GroupBy("distinct_id", "user_key", "span")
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
	// ASOF: each arrival meets only its person's first step after it. Meeting every step of theirs would cost a person with
	// many ids as many rows as their ids times their steps, and a site that identifies everyone as one user has such a person.
	visitors := chq.NewQuery().
		Select("a.span AS span", "a.arrived_at AS arrived_at").
		SelectExpr("s.occur_time >= a.arrived_at AND s.occur_time < a.arrived_at + toIntervalSecond(?) AS stepped",
			int64(stepWindow/time.Second)).
		From("arrivals AS a ASOF LEFT JOIN steps AS s ON s.user_key = a.user_key AND s.occur_time >= a.arrived_at")
	inTime := chq.Gt("arrived_at", r.now.Add(-pendingWindow))
	query, args, err := profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		With("arrivals", arrivals).
		With("steps", steps).
		With("visitors", visitors).
		Select("span", "count()", "countIf(stepped)").
		SelectExpr("countIf(NOT stepped AND "+inTime.SQL()+")", inTime.Args()...).
		From("visitors").
		GroupBy("span").
		WithJoinDefaults().
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the next steps query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read next steps: %w", err)
	}
	defer rows.Close()
	out := make([]stepCounts, len(spans)) // zero for a span with no visitors, which has no row
	for rows.Next() {
		var (
			span                      uint32 // from 1, as arrayEnumerate counts
			visited, stepped, pending uint64
		)
		if err := rows.Scan(&span, &visited, &stepped, &pending); err != nil {
			return nil, fmt.Errorf("scan next steps: %w", err)
		}
		out[span-1] = stepCounts{visitors: int64(visited), stepped: int64(stepped), pending: int64(pending)}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read next steps: %w", err)
	}
	return out, nil
}
