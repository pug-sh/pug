package goals

import (
	"maps"
	"regexp"
	"slices"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/wellknown"
)

// The rule of NextStep: docs/architecture/notes-pass.md's "Outcome".
const (
	// conversionName matches the words of a site's own event kind that read as a
	// conversion. Those in its last group must end there: a bookmark is no
	// booking, a leaderboard no lead and an installment no install.
	conversionName = `(?i)\b(signup|sign(ed)? up\b|regist(er|rat)|purchas|(pre)?order|check ?out|subscri|trial|reserv|appointment|contact|enquir|inquir|quote|download|apply|waitlist|upgrad|` +
		`(book(s|ed|ings?)?|leads?|demos?|install(s|ed|ation)?|join(s|ed)?)\b)`
	// notConvertedName matches the words of one that only looked at something
	// (quote_hovered, but not interview_booked), went wrong or was undone, or set a
	// list's order or filter.
	notConvertedName = `(?i)((^|[^r])view|overview|hover|seen|impression|shown|` + UndoneWords + `|filter|\bsort)`
	// UndoneWords are a pattern's alternatives for the words of something that
	// failed, or was called off or undone: signup_failed, booking_cancelled.
	UndoneWords = `fail|error|invalid|blocked|\bdenied\b|declin|reject|abandon|cancel|refund|expir|\bend(ed|ing)\b|remov|delet|dismiss|skip|\bclosed?\b`
	// callToAction matches a click's text that reads as a call to action.
	callToAction = `(?i)\b(book|buy|order|subscribe|sign[- ]?up|get started|start|try|contact|call|whatsapp|download|join|register|demo|enquire|quote|apply|checkout|add to cart|pricing)\b`
	// shareText matches one that offers to share the page: "Share on WhatsApp",
	// but not "Join our share market course".
	shareText = `(?i)\bshare (on|to|via|with|by|this|it)\b`
	// MaxActionRunes is the longest click text that can read as a call to
	// action: a button's, not a paragraph's.
	MaxActionRunes = 40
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
	// anything. It doesn't match research.
	notAGoalForm = `(?i)(` + SigningWords + `|(^|[^e])search)`
	// SigningWords are a pattern's alternatives for the words of signing in or out.
	// They don't match designing, authors or authentic.
	SigningWords = `(sign|log)(in|out)([^g]|$)|\b(sign|log) (in|out)\b|auth(\b|enticat|ori[sz]|[nz]\b)|password`
	// byItselfName matches the words of a kind that a site or an app sends of
	// itself while somebody is there: a heartbeat, the time they spent, or a page
	// view by another name. Where such a word can be something people do too, it
	// has to be the whole name, or its end: engagement_ring_viewed,
	// remove_background and workout_session_started are none.
	byItselfName = `(?i)(\bheart ?beats?\b|\btime spent\b|\b(engage(d|ment)|active time)$|` +
		`^(app(lication)? |user )?((fore|back)ground(ed)?( (time|period|duration))?|session (start|end)(s|ed)?|(page|screen) ?view(s|ed)?)$)`
)

// goalPageName matches the last part of a page's path when it thanks a visitor or
// confirms what they did, or is the pricing page. A success story is neither.
const goalPageName = `(?i)(thank|confirm|welcome|pricing|\bsuccess(ful)?$)`

// stepKinds are the conversions of pug's event catalog, each a next step.
var stepKinds = []string{
	"signup", "trial_started", "trial_converted", "subscription_started", "checkout_started", "add_to_cart",
	"purchase", "payment_succeeded", "app_install", "file_downloaded",
}

// catalogKinds are the kinds of pug's event catalog, sorted. A site's own event is
// one whose kind isn't among them.
var catalogKinds = slices.Sorted(maps.Keys(wellknown.Events()))

// betweenWords matches what stands between two words, or the two letters there when
// only a capital begins the second one.
const betweenWords = `([a-z])([A-Z])|[^A-Za-z]+`

// Words is the SQL of an expression's words with one space between them, so that
// a pattern's \b finds where a word starts and ends: tour_booked, tourBooked and
// tour-booked are all "tour booked".
func Words(expr string) string {
	return "replaceRegexpAll(" + expr + `, '` + betweenWords + `', '\\1 \\2')`
}

var wordEnds = regexp.MustCompile(betweenWords)

// InWords does for a text what Words does in SQL.
func InWords(text string) string { return wordEnds.ReplaceAllString(text, "$1 $2") }

// ComesByItself matches a kind that a site or an app sends of itself, going by
// its name. It says nothing of what somebody did. kind is SQL for it.
func ComesByItself(kind string) chq.Condition {
	return chq.RawCond("match(trimBoth("+Words(kind)+"), ?)", byItselfName)
}

// conversion matches a kind that is a next step whatever its event says: a
// conversion of pug's catalog, or a kind of the site's own that reads as one that
// went through. kind is SQL for it.
func conversion(kind string) chq.Condition {
	return chq.Or(
		chq.RawCond("has(?, "+kind+")", stepKinds),
		chq.And(
			chq.RawCond("NOT has(?, "+kind+")", catalogKinds),
			chq.RawCond("match("+Words(kind)+", ?)", conversionName),
			chq.RawCond("NOT match("+Words(kind)+", ?)", notConvertedName),
		),
	)
}

// wantedClick matches a click that is a next step, by its text and its link. Its
// columns are those of an events scan with the alias e.
func wantedClick() chq.Condition {
	text, href := chq.PropertyExprAliased("text", "e"), chq.PropertyExprAliased("href", "e")
	return chq.Or(
		chq.And(
			chq.RawCond("lengthUTF8("+text+") BETWEEN 1 AND ?", MaxActionRunes),
			chq.RawCond("match("+text+", ?)", callToAction),
			chq.RawCond("NOT match("+text+", ?)", shareText),
			chq.RawCond("NOT match("+href+", ?)", shareLink),
		),
		chq.RawCond("match("+href+", ?)", contactLink),
	)
}

// NextStep is pug's guess at what a project wants its visitors to do, for one
// with no goals: a conversion of pug's catalog, an event of the site's own that
// reads as one, a click on a short text that reads as a call to action or on a
// link that contacts somebody or books a time, or a form that isn't for signing
// in or out or for searching. A click that only shares the page is none, though
// its text may say WhatsApp. It judges a form by its page's path and its
// action's, never by the action's hostname, which is the same for each of a
// site's forms, and reads a click's text and href only to judge it. Its columns
// are those of an events scan with the alias e.
func NextStep() chq.Condition {
	form := "concat(e.pathname, ' ', replaceRegexpOne(" + chq.PropertyExprAliased("action", "e") + ", '^[A-Za-z]+://[^/]*', ''))"
	return chq.Or(
		conversion("e.kind"),
		chq.And(chq.Eq("e.kind", "click"), wantedClick()),
		chq.And(
			chq.Eq("e.kind", "form_submit"),
			chq.RawCond("NOT match("+Words(form)+", ?)", notAGoalForm),
		),
	)
}

// goalPage matches a page that visitors open by doing what a site wants, or on the
// way to it: the last part of its path, of at most three words, is a goalPageName or
// reads as a conversion. path is SQL for a path with no slash at its end.
func goalPage(path string) chq.Condition {
	name := "trimBoth(" + Words("arrayElement(splitByChar('/', "+path+"), -1)") + ")"
	return chq.And(
		chq.RawCond("countSubstrings("+name+", ' ') < 3"),
		chq.Or(
			chq.RawCond("match("+name+", ?)", goalPageName),
			chq.And(chq.RawCond("match("+name+", ?)", conversionName), chq.RawCond("NOT match("+name+", ?)", notConvertedName)),
		),
	)
}

// Condition matches the events that reach a goal. Its columns are those of an
// events scan with the alias e.
func Condition(event *commonv1.EventFilter, projectID string) (chq.Condition, error) {
	return chq.EventConditionAliased([]*commonv1.EventFilter{event}, projectID, "e")
}
