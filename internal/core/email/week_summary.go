package email

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/email/templates"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	trackinghealthv1 "github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/geo"
)

// maxWeekRows is the most rows a part of the weekly email has.
const maxWeekRows = 3

// inboxKind is the shape of an event's name that a subject or a preview may show: no address, and nothing long. Anyone can
// send an event, and an inbox shows its name right beside the sender's.
var inboxKind = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)

// weekItem is something that happened in a week: its row, and what the email's subject and preview say of it, both ""
// for something that is never a reason to send one. Those two never name a page, new content, or a country that is none,
// since anyone can make those up.
type weekItem struct {
	row              templates.WeekRow
	subject, preview string
	fall             bool // whether it is a fall in visitors that pug noted
}

// NewWeekSummary words how a project's week went. loc is the week's zone.
func NewWeekSummary(projectName string, w *findingsv1.WeekSummary, loc *time.Location, chartURL, unsubscribeURL string) WeekSummary {
	p := projectWeek{
		project: sanitizeDisplay(projectName),
		from:    w.GetTimeRange().GetFrom().AsTime().In(loc),
		to:      w.GetTimeRange().GetTo().AsTime().In(loc),
	}
	worked, wrong := p.worked(w), p.wentWrong(w)
	var goals, moved []weekItem
	for _, g := range w.GetGoals() {
		if g.HasVisitorCount() {
			goals = append(goals, p.goal(g))
		}
	}
	var steady []string
	for _, c := range w.GetChanges() {
		moved = append(moved, change(c))
		for _, value := range c.GetSteadyValues() {
			name, _ := valueName(c.GetProperty(), value)
			steady = append(steady, name)
		}
	}

	yourGoals := templates.WeekPart{Title: "Your goals", Counts: true, Rows: rows(goals)}
	parts := []templates.WeekPart{
		{Title: "What worked", Rows: rows(worked)},
		{Title: "What went wrong", Rows: rows(wrong)},
		yourGoals,
		{Title: "What else moved", Counts: true, Rows: rows(moved), Steady: steady},
	}
	if len(worked)+len(wrong) == 0 {
		parts = []templates.WeekPart{{Title: "What moved most", Counts: true, Rows: rows(moved), Steady: steady}, yourGoals}
	}

	visitors := w.GetVisitors()
	headline, dates := p.headline(visitors), p.dates(visitors)
	subject := headline
	// The number of visitors comes first when it is unusual. One that hides a fall does too, unless pug noted that fall.
	if unusual := visitors.HasUsual() && !visitors.GetUsual(); !unusual {
		for _, it := range slices.Concat(wrong, worked, goals) {
			if it.subject != "" && (it.fall || !visitors.GetFewerWithoutAutomated()) {
				subject = it.subject
				break
			}
		}
	}
	// It goes on from the subject: the first thing that worked and the first that went wrong, else what moved or a goal.
	preview := cmp.Or(
		join(previewOf(worked, subject), previewOf(wrong, subject)), previewOf(moved, subject), previewOf(goals, subject),
	)
	// The headline counts robots, so an inbox that shows it says so.
	robots := automatedText(visitors, "them")
	if subject == headline {
		preview = join(robots, cmp.Or(preview, dates))
	} else if preview == "" {
		preview = join(headline+".", robots)
	}
	return WeekSummary{
		Subject:        subject,
		Preview:        preview,
		Headline:       headline,
		Lead:           join(dates, automatedText(visitors, "last week's visitors")),
		Days:           visitors.GetDailyVisitorCounts(),
		UsualDay:       int64(math.Round(visitors.GetUsualDailyVisitorCount())),
		Parts:          slices.DeleteFunc(parts, func(part templates.WeekPart) bool { return len(part.Rows) == 0 }),
		Footer:         fmt.Sprintf("You get an email on a Monday when something stood out on %s the week before.", p.project),
		ChartURL:       chartURL,
		UnsubscribeURL: unsubscribeURL,
	}
}

func rows(items []weekItem) []templates.WeekRow {
	var out []templates.WeekRow
	for _, it := range items {
		out = append(out, it.row)
	}
	return out
}

// previewOf returns what the preview says of the first of items that the subject isn't about, "" for none.
func previewOf(items []weekItem, subject string) string {
	for _, it := range items {
		if it.preview != "" && it.subject != subject {
			return it.preview
		}
	}
	return ""
}

// projectWeek is a week of a project, in the project's zone.
type projectWeek struct {
	project  string
	from, to time.Time
}

func (p projectWeek) headline(v *findingsv1.WeekVisitors) string {
	if v == nil {
		return "Last week on " + p.project
	}
	came, beside := v.GetVisitorCount(), ""
	switch {
	case came == 0 || !v.HasUsual():
	case v.GetUsual():
		beside = ", as usual"
	default:
		beside = besideUsual(came, v.GetUsualVisitorCount())
	}
	return fmt.Sprintf("%s had %s last week%s", p.project, visitorsText(came), beside)
}

// dates says when the week was, and how many visitors usually come in one.
func (p projectWeek) dates(v *findingsv1.WeekVisitors) string {
	dates := p.from.Format("Monday, Jan 2") + " to " + p.to.Add(-1).Format("Monday, Jan 2") + "."
	if v.HasUsualVisitorCount() {
		dates += " " + sentence(usually(v.GetUsualVisitorCount()))
	}
	return dates
}

// automatedText says how many of the week's visitors, called them, look automated, and how many that leaves. It is "" for none.
func automatedText(v *findingsv1.WeekVisitors, them string) string {
	n := v.GetAutomatedVisitorCount()
	left := v.GetVisitorCount() - n
	switch {
	case n == 0:
		return ""
	case left <= 0 && v.GetFewerWithoutAutomated():
		return "All of " + them + " look automated, so fewer people came than usual."
	case left <= 0:
		return "All of " + them + " look automated."
	}
	fewer := ""
	if v.GetFewerWithoutAutomated() {
		fewer = ", fewer than usual"
	}
	return fmt.Sprintf("About %s of %s look automated, which leaves about %s%s.", templates.Count(n), them, templates.Count(left), fewer)
}

func (p projectWeek) worked(w *findingsv1.WeekSummary) []weekItem {
	inWeek := map[string]*findingsv1.WeekSource{}
	for _, s := range w.GetWorkedSources() {
		inWeek[s.GetAnnotationId()] = s
	}
	var items []weekItem
	content := "New content"
	for _, n := range w.GetWorked() {
		switch {
		case n.HasTrafficSource():
			items = append(items, p.source(n, inWeek[n.GetId()]))
		case n.HasPageLaunch():
			items = append(items, p.newPage(n.GetPageLaunch()))
		case n.HasContentLaunch():
			items = append(items, p.newContent(n.GetContentLaunch(), content))
			content = "Other new content" // the preview gets to a second one only after a subject about the first
		case n.HasBestDay():
			items = append(items, p.bestDay(n.GetBestDay()))
		case n.HasFirstAiVisit():
			items = append(items, p.firstAI(n))
		}
	}
	return items[:min(len(items), maxWeekRows)]
}

func (p projectWeek) wentWrong(w *findingsv1.WeekSummary) []weekItem {
	var falls, stopped, incidents []weekItem
	for _, n := range w.GetWentWrong() {
		if n.HasTrafficGap() {
			falls = append(falls, p.fall(n))
		} else {
			incidents = append(incidents, p.incident(n))
		}
	}
	for _, e := range w.GetStoppedEvents() {
		stopped = append(stopped, p.stopped(e))
	}
	items := slices.Concat(falls, stopped, incidents)
	return items[:min(len(items), maxWeekRows)]
}

// source words a source's note by inWeek, what the source sent in the week. That is nil in a week stored before pug counted it.
func (p projectWeek) source(n *annotationsv1.Annotation, inWeek *findingsv1.WeekSource) weekItem {
	s, sent := n.GetTrafficSource(), inWeek.GetVisitorCount()
	domain, about, them := sanitizeDisplay(s.GetReferrerDomain()), p.days(n)+".", "them"
	if all := s.GetVisitorCount(); all > sent {
		about += " " + templates.Count(all) + " in all."
		them = "the " + templates.Count(all)
	}
	it := weekItem{row: templates.WeekRow{Name: domain, FromVisitors: true, About: join(about, outcome(s.GetOutcome(), them))}}
	if inWeek != nil {
		it.row.Number = visitorsText(sent)
	}
	if inWeek.GetStoodOut() {
		it.subject = fmt.Sprintf("%s sent %s to %s", domain, visitorsText(sent), p.project)
		it.preview = fmt.Sprintf("%s sent %s.", domain, templates.Count(sent))
	}
	return it
}

func (p projectWeek) newPage(l *annotationsv1.PageLaunch) weekItem {
	drew := l.GetVisitorCount()
	return weekItem{
		row: templates.WeekRow{
			Name: sanitizeDisplay(l.GetPath()), Number: visitorsText(drew), FromVisitors: true,
			About: fmt.Sprintf("A new page, first seen on %s.", p.day(p.dayOf(l.GetFirstViewTime()))),
		},
		subject: fmt.Sprintf("A new page drew %s on %s", visitorsText(drew), p.project),
		preview: fmt.Sprintf("A new page drew %s.", templates.Count(drew)),
	}
}

// newContent words new content by its busiest day, and names it by its name, else by an id that people can read. inbox is
// what a subject or a preview calls it. Its visitors are the app's, while the week's can be those of a website.
func (p projectWeek) newContent(l *annotationsv1.ContentLaunch, inbox string) weekItem {
	drew, id := l.GetPeakDayVisitorCount(), l.GetContentId()
	name, about := sanitizeDisplay(l.GetDisplayName()), "New content in the app, on its busiest day, "
	if name == "" && annotations.ReadableID(id) {
		name = sanitizeDisplay(id)
	}
	if name == "" {
		name, about = "New content", "In the app, on its busiest day, "
	}
	return weekItem{
		row: templates.WeekRow{
			Name: name, Number: visitorsText(drew), FromVisitors: true,
			About: join(about+p.day(p.dayOf(l.GetPeakDayStartTime()))+".", goalReached(l.GetGoals(), "them")),
		},
		subject: fmt.Sprintf("%s drew %s on %s", inbox, visitorsText(drew), p.project),
		preview: fmt.Sprintf("%s drew %s.", inbox, templates.Count(drew)),
	}
}

func (p projectWeek) bestDay(b *annotationsv1.BestDay) weekItem {
	peak, before := p.dayOf(b.GetPeakDayStartTime()), p.dayOf(b.GetPreviousBestDayStartTime())
	since, layout := "yet", "Jan 2"
	if b.GetHistoryCut() {
		since = "in over a year"
	}
	if before.Year() != peak.Year() {
		layout = "Jan 2, 2006"
	}
	name := fmt.Sprintf("Best day %s: %s", since, p.day(peak))
	about := fmt.Sprintf("The best before was %s, on %s.", templates.Count(b.GetPreviousBestDayVisitorCount()), before.Format(layout))
	if b.GetBurstsLeftOut() {
		about += " Visitors who look automated aren't counted."
	}
	return weekItem{
		row:     templates.WeekRow{Name: name, Number: visitorsText(b.GetPeakDayVisitorCount()), About: about},
		subject: fmt.Sprintf("%s was the best day %s for %s", p.day(peak), since, p.project),
		preview: name + ".",
	}
}

func (p projectWeek) firstAI(n *annotationsv1.Annotation) weekItem {
	came, first := n.GetFirstAiVisit().GetVisitorCount(), "first visitors from AI assistants"
	if came == 1 {
		first = "first visitor from an AI assistant"
	}
	return weekItem{
		row: templates.WeekRow{
			Name: strings.TrimSuffix(sentence(first), "."), Number: visitorsText(came),
			About: fmt.Sprintf("First seen on %s.", p.day(p.dayOf(n.GetStartTime()))),
		},
		subject: fmt.Sprintf("%s had its %s", p.project, first),
		preview: sentence(first),
	}
}

func (p projectWeek) fall(n *annotationsv1.Annotation) weekItem {
	g, start := n.GetTrafficGap(), p.local(n.GetStartTime())
	it := weekItem{fall: true, row: templates.WeekRow{
		Name: "Visitors fell far below usual",
		About: sentence(fmt.Sprintf("%s in the 24 hours from %s, and %s in the next", orNone(g.GetFirstDayVisitorCount()), p.time(start), orNone(g.GetSecondDayVisitorCount()))) +
			fmt.Sprintf(" Usually about %s a day.", templates.Count(g.GetUsualDailyVisitorCount())),
	}}
	// Pug notes a fall once it has lasted two days, so it is news only in the week they end in or with.
	if end := start.Add(48 * time.Hour); end.After(p.from) && !end.After(p.to) {
		it.subject = fmt.Sprintf("Visitors to %s fell far below usual last week", p.project)
		it.preview = "Visitors fell far below usual."
	}
	return it
}

func (p projectWeek) stopped(e *trackinghealthv1.StoppedEvent) weekItem {
	inbox := "An event has stopped"
	if kind := e.GetEventKind(); inboxKind.MatchString(kind) {
		inbox = kind + " has stopped"
	}
	return weekItem{
		row: templates.WeekRow{
			Name: sanitizeDisplay(e.GetEventKind()) + " has stopped", FromVisitors: true,
			About: fmt.Sprintf("Last seen on %s. %s sent it in the 4 weeks before.", p.day(p.local(e.GetLastEventTime())), visitorsText(e.GetVisitorCount())),
		},
		subject: fmt.Sprintf("%s on %s", inbox, p.project),
		preview: inbox + ".",
	}
}

// incident words a note a person wrote: its first line, when it was and its second line.
func (p projectWeek) incident(n *annotationsv1.Annotation) weekItem {
	title, rest, _ := strings.Cut(strings.TrimSpace(n.GetText()), "\n")
	second, _, _ := strings.Cut(strings.TrimSpace(rest), "\n")
	return weekItem{row: templates.WeekRow{
		Name:  sanitizeDisplay(title),
		About: strings.TrimSpace(p.time(p.local(n.GetStartTime())) + ". " + sanitizeDisplay(second)),
	}}
}

func (p projectWeek) goal(g *findingsv1.WeekGoal) weekItem {
	name, reached, usual := sanitizeDisplay(g.GetDisplayName()), g.GetVisitorCount(), g.GetUsualVisitorCount()
	it := weekItem{row: templates.WeekRow{Name: name, Number: templates.Count(reached)}}
	if g.HasUsualVisitorCount() {
		it.row.Usual = templates.Count(int64(math.Round(usual)))
	}
	if g.HasUsual() && !g.GetUsual() {
		people := templates.Count(reached) + " people"
		switch reached {
		case 0:
			people = "nobody"
		case 1:
			people = "1 person"
		}
		it.subject = fmt.Sprintf("%s on %s: %s last week%s", name, p.project, people, besideUsual(reached, usual))
		it.preview = fmt.Sprintf("%s: %s, %s.", name, orNone(reached), usually(usual))
	}
	return it
}

// change words a source, page or country whose visitors moved.
func change(c *findingsv1.WeekChange) weekItem {
	name, fromVisitors := valueName(c.GetProperty(), c.GetValue())
	now, usual := c.GetVisitorCount(), c.GetUsualVisitorCount()
	inbox := name + ":"
	switch property := c.GetProperty(); {
	case property == "$referrerDomain":
		inbox = name + " sent"
	case property == "$pathname":
		inbox = "One page drew"
	case property == "$country" && fromVisitors:
		inbox = "One country:"
	}
	return weekItem{
		row: templates.WeekRow{
			Name: name, Number: templates.Count(now), Usual: templates.Count(int64(math.Round(usual))), FromVisitors: fromVisitors,
		},
		preview: fmt.Sprintf("%s %s, %s.", inbox, orNone(now), usually(usual)),
	}
}

// valueName names a property's value, and says whether a visitor can make the name up.
func valueName(property, value string) (name string, fromVisitors bool) {
	if country := geo.CountryName(value); property == "$country" && country != "" {
		return country, false
	}
	return sanitizeDisplay(value), true
}

// outcome words what a source's visitors, called them, went on to do about the first of the project's goals that any of them
// reached, or how many took a next step when it has no goals. It is "" where pug can't say, or where nobody ever takes one.
func outcome(o *annotationsv1.TrafficSourceOutcome, them string) string {
	if goal := goalReached(o.GetGoals(), them); goal != "" {
		return goal
	}
	took, usual := o.GetNextStepVisitorCount(), o.GetUsualNextStepVisitorsInSpan()
	if !o.HasNextStepVisitorCount() || took == 0 && math.Round(usual) == 0 {
		return ""
	}
	did := "took a next step"
	switch {
	case o.GetPendingVisitorCount() == 0:
	case took > 1:
		did = "have taken a next step so far"
	default:
		did = "has taken a next step so far"
	}
	return sentence(fmt.Sprintf("%s of %s %s%s", orNone(took), them, did, onTopOf(took, o.HasUsualNextStepVisitorsInSpan(), usual)))
}

// goalReached words how many visitors, called them, reached the first of goals that any of them did. It is "" where pug
// counted none of the goals.
func goalReached(goals []*annotationsv1.GoalOutcome, them string) string {
	var goal *annotationsv1.GoalOutcome
	for _, g := range goals {
		if g.HasVisitorCount() && (goal == nil || goal.GetVisitorCount() == 0 && g.GetVisitorCount() > 0) {
			goal = g
		}
	}
	if goal == nil {
		return ""
	}
	reached, soFar := goal.GetVisitorCount(), ""
	if goal.GetPendingVisitorCount() > 0 {
		soFar = " so far"
	}
	return fmt.Sprintf("%s: %s of %s%s%s.", sanitizeDisplay(goal.GetDisplayName()), orNone(reached), them, soFar,
		onTopOf(reached, goal.HasUsualVisitorsInSpan(), goal.GetUsualVisitorsInSpan()))
}

// onTopOf ends a sentence on how many of a source's visitors did something with how many usually do, where that is known.
func onTopOf(did int64, known bool, usual float64) string {
	n := int64(math.Round(usual))
	switch {
	case did == 0 || !known:
		return ""
	case n == 0:
		return ", usually none"
	}
	return ", on top of the usual " + templates.Count(n)
}

// days names the days a source's note covers: "Tuesday", "Tuesday and Wednesday", "Tuesday to Friday".
func (p projectWeek) days(n *annotationsv1.Annotation) string {
	first, last := p.dayOf(n.GetStartTime()), p.local(n.GetEndTime()).Add(-1)
	layout := p.layout(first, last)
	from, to := first.Format(layout), last.Format(layout)
	switch to {
	case from:
		return from
	case first.AddDate(0, 0, 1).Format(layout):
		return from + " and " + to
	}
	return from + " to " + to
}

func (p projectWeek) local(t *timestamppb.Timestamp) time.Time {
	return t.AsTime().In(p.from.Location())
}

// dayOf returns a time on the day that the half hour from start is in. Pug's notes start on the half hour, and in a zone
// such as Kathmandu's a day in them starts 15 minutes before its midnight.
func (p projectWeek) dayOf(start *timestamppb.Timestamp) time.Time {
	return p.local(start).Add(30*time.Minute - 1)
}

// layout is how to write days: by their weekdays, or by their dates when one is outside the week.
func (p projectWeek) layout(days ...time.Time) string {
	if slices.ContainsFunc(days, func(t time.Time) bool { return t.Before(p.from) || !t.Before(p.to) }) {
		return "Jan 2"
	}
	return "Monday"
}

func (p projectWeek) day(t time.Time) string { return t.Format(p.layout(t)) }

func (p projectWeek) time(t time.Time) string { return t.Format(p.layout(t) + ", 3:04 PM") }

func visitorsText(n int64) string {
	switch n {
	case 0:
		return "no visitors"
	case 1:
		return "1 visitor"
	}
	return templates.Count(n) + " visitors"
}

func orNone(n int64) string {
	if n == 0 {
		return "none"
	}
	return templates.Count(n)
}

func usually(usual float64) string {
	if n := int64(math.Round(usual)); n > 0 {
		return "usually about " + templates.Count(n)
	}
	return "usually none"
}

func besideUsual(n int64, usual float64) string {
	if float64(n) < usual {
		return ", fewer than usual"
	}
	return ", more than usual"
}

// join puts two sentences beside each other, either of which can be "".
func join(a, b string) string { return strings.TrimSpace(a + " " + b) }

// sentence makes one of words that start with a plain letter or a digit.
func sentence(words string) string { return strings.ToUpper(words[:1]) + words[1:] + "." }
