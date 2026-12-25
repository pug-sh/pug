package notes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/attribution"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// The traffic source rule's values: docs/architecture/notes-pass.md's
// "Traffic sources".
const (
	// sourceMinVisitors is the fewest visitors a referrer domain must bring a
	// project in a day to be noted.
	sourceMinVisitors = 15
	// sourceFactor is how many times its usual day a domain's visitors in a day
	// must be.
	sourceFactor = 5
	// sourceMaxPerProject is the most of a project's domains that have a note on
	// one day. Anyone with a project's public key can make domains up, and past
	// these they would fill its chart, and use up the time every project's notes
	// share.
	sourceMaxPerProject = 20
	// sourceMaxJudged is the most domains without a live note that the pass
	// judges for a project on one day, those with the most visitors, since judging
	// one takes a read of its history.
	sourceMaxJudged = 200
	// sourceReadDomains is the most domains a read names. One can take 253 bytes,
	// and ClickHouse takes 256 KiB of query text by default.
	sourceReadDomains = 200
	// historyDays are the days before the one judged that a domain's usual day
	// averages.
	historyDays = 28
	// halfHoursPerDay is how many half hours a usual day has, to make a usual
	// half hour of a usual day.
	halfHoursPerDay = 48
	// valueMinVisitors is the fewest visitors from a domain that must have had
	// a path or campaign on one day for a note to name it: fewer could single
	// a person out, and no erasure reaches a note.
	valueMinVisitors = 15
)

// referrerDim is the rollup's dimension of referrer domains.
const referrerDim = "$referrerDomain"

// sourceEmoji is a megaphone.
var sourceEmoji = string(rune(0x1F4E3))

// sourceKey is the group key of a domain's notes.
func sourceKey(domain string) string { return "referrer:" + domain }

// sourceCandidate is a referrer domain that brought a project at least
// sourceMinVisitors visitors on the day judged.
type sourceCandidate struct {
	projectID, domain string
	visitors          int64 // that day's
}

type pairKey struct{ projectID, domain string }

func (c sourceCandidate) key() pairKey { return pairKey{c.projectID, c.domain} }

// maxZoneProjects is the most projects in a zoneProjects, all of which a read
// names. An id takes 24 bytes of a query, and ClickHouse takes 256 KiB of query
// text by default.
const maxZoneProjects = 5000

// zoneProjects are live projects in one reporting zone, at most maxZoneProjects
// of them.
type zoneProjects struct {
	loc     *time.Location
	ids     []string
	created map[string]time.Time // when each was created, by id
}

// byZone groups projects by their zone, in the order projects first name each. A
// zone with more than maxZoneProjects has several groups.
func byZone(projects []Project) []zoneProjects {
	var out []zoneProjects
	for _, p := range projects {
		i := slices.IndexFunc(out, func(z zoneProjects) bool {
			return z.loc.String() == p.Loc.String() && len(z.ids) < maxZoneProjects
		})
		if i < 0 {
			i = len(out)
			out = append(out, zoneProjects{loc: p.Loc, created: make(map[string]time.Time)})
		}
		out[i].ids = append(out[i].ids, p.ID)
		out[i].created[p.ID] = p.Created
	}
	return out
}

// trafficSources runs the traffic_source source: it notes a referrer domain
// that brought a project far more visitors yesterday or today than on its usual
// day. Each zone's projects are judged on that zone's days, and a zone, a day or
// a note that fails doesn't stop the rest. The pass's deadline does, since every
// read after it would fail too.
func (s *Service) trafficSources(ctx context.Context, projects []Project, now time.Time) (Result, error) {
	var (
		res  Result
		errs []error
	)
	r := reader{ch: s.ch, now: now}
	for _, z := range byZone(projects) {
		if err := s.sourcesInZone(ctx, r, z, now, &res); err != nil {
			errs = append(errs, err)
		}
	}
	return res, errors.Join(cutShort(ctx, "the traffic sources", errs)...)
}

// sourcesInZone judges the referrer domains of one zone's projects on two days:
// yesterday, up to its end, then today. Yesterday's last pass ran before that
// day's last visitors came, so today's count them.
func (s *Service) sourcesInZone(ctx context.Context, r reader, z zoneProjects, now time.Time, res *Result) error {
	starts := dayStarts(z.loc, now, historyDays+2)
	today := starts[historyDays+1]
	yesterdayErr := s.sourcesOnDay(ctx, r, z, starts[:historyDays+1], today, res)
	todayErr := s.sourcesOnDay(ctx, r, z, starts[1:], now, res)
	return errors.Join(yesterdayErr, todayErr)
}

// sourcesOnDay judges the referrer domains of one zone's projects on the last of
// the days that start at starts, up to until: that day's end, or now. The
// historyDays before it are its history. It stops at the pass's deadline, which
// trafficSources reports.
func (s *Service) sourcesOnDay(ctx context.Context, r reader, z zoneProjects, starts []time.Time, until time.Time, res *Result) error {
	if ctx.Err() != nil {
		return nil
	}
	day := starts[historyDays]
	zone := slog.String("time_zone", z.loc.String())

	cands, err := r.sourceCandidates(ctx, z.ids, day, until)
	if err != nil {
		return failed(ctx, "read traffic source candidates", err, zone)
	}
	if len(cands) == 0 {
		return nil
	}
	res.Candidates += len(cands)
	hosts, err := r.hostnames(ctx, candidateProjects(cands), starts[0], until)
	if err != nil {
		return failed(ctx, "read the projects' hostnames", err, zone)
	}
	cands = slices.DeleteFunc(cands, func(c sourceCandidate) bool {
		why := notASource(c.domain, hosts[c.projectID])
		if why != "" {
			res.Skipped++
			slog.DebugContext(ctx, "not judged as a traffic source", slog.String("project_id", c.projectID),
				slog.String("group_key_digest", keyDigest(sourceKey(c.domain))), slog.String("reason", why))
		}
		return why != ""
	})
	if len(cands) == 0 {
		return nil
	}

	live, err := s.notes.LivePugNotesByKey(ctx, annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, candidateProjects(cands), liveSince(starts))
	if err != nil {
		return failed(ctx, "look up the live traffic source notes", err, zone)
	}
	surges, fresh := goingOn(ctx, z.loc, cands, live, day, res)
	if len(fresh) > 0 {
		first, err := r.firstPageViews(ctx, candidateProjects(fresh), z.created, starts[0].Add(-24*time.Hour), until)
		if err != nil {
			return failed(ctx, "read the projects' first page views", err, zone)
		}
		history, err := r.sourceHistory(ctx, fresh, starts[:historyDays], day)
		if err != nil {
			return failed(ctx, "read the traffic sources' history", err, zone)
		}
		// Those that go on come first, so they come first for a place too.
		surges = append(surges, starting(fresh, first, starts[:historyDays], history)...)
	}
	surges = placed(ctx, surges, live, day, until, res)
	// New notes are written first. Each is written once, and then it is one that
	// goes on, so they can't hold those up for long. The other way round, passes
	// that are cut short would never get to a new one.
	if i := slices.IndexFunc(surges, func(sg surge) bool { return sg.live == nil }); i > 0 {
		surges = slices.Concat(surges[i:], surges[:i])
	}

	var errs []error
	for _, sg := range surges {
		if ctx.Err() != nil {
			break
		}
		if err := s.noteSource(ctx, r, z, starts, until, sg, res); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// surge is a candidate that passes the rule. usual is the usual day it was judged
// against, and live is its domain's live note, or nil when it has none.
type surge struct {
	sourceCandidate
	usual float64
	live  *coreannotations.PugNote
}

// liveSince returns when a note must have ended, or later, to be live for the
// last of the days that start at starts. A note with a visitor on the day before
// ends after that day starts, by minutes when no later pass moved its end. One
// that ends as the day starts had its last visitor earlier, and a quiet day since.
// The bound is inclusive, and a note's times are in microseconds.
func liveSince(starts []time.Time) time.Time { return starts[historyDays-1].Add(time.Microsecond) }

// goingOn judges the candidates whose domain has a live note, and returns those
// that go on surging on day, and the candidates without one: each project's
// sourceMaxJudged with the most visitors, with the rest as skips. Both keep the
// candidates' order. A live note is judged against the usual day stored when it
// started, since a surge's own days raise the later days' usual day.
func goingOn(ctx context.Context, loc *time.Location, cands []sourceCandidate, live map[string]map[string]*coreannotations.PugNote,
	day time.Time, res *Result,
) (surges []surge, fresh []sourceCandidate) {
	judged, unjudged := map[string]int{}, map[string]int{} // of the candidates without a live note, by project
	for _, c := range cands {
		n := live[c.projectID][sourceKey(c.domain)]
		if n == nil {
			if judged[c.projectID] == sourceMaxJudged {
				unjudged[c.projectID]++
				continue
			}
			judged[c.projectID]++
			fresh = append(fresh, c)
			continue
		}
		if !holdsDay(loc, n.Span.Start, day) {
			// The note started after the day, as when an earlier pass failed on it,
			// or has all its days.
			continue
		}
		stored, _ := n.Details.(*annotationsv1.TrafficSourceDetails)
		if usual := stored.GetUsualDailyVisitors(); surging(c.visitors, usual) {
			surges = append(surges, surge{sourceCandidate: c, usual: usual, live: n})
		}
	}
	for _, projectID := range slices.Sorted(maps.Keys(unjudged)) {
		res.Skipped += unjudged[projectID]
		slog.InfoContext(ctx, "a project has more new traffic sources on a day than a pass judges",
			slog.String("project_id", projectID), slog.Time("day", day), slog.Int("unjudged", unjudged[projectID]))
	}
	return surges, fresh
}

// starting returns the candidates without a live note that surge against their
// history, their visitors on each of the days that start at starts. A day counts
// only when it starts at or after the project's first page view, in first, or a
// site's regular sources would be surges against the days before pug tracked it.
func starting(cands []sourceCandidate, first map[string]time.Time, starts []time.Time, history map[pairKey][]int64) []surge {
	var surges []surge
	for _, c := range cands {
		tracked, ok := first[c.projectID]
		if !ok {
			continue
		}
		if usual, judged := usualDay(starts, tracked, history[c.key()]); judged && surging(c.visitors, usual) {
			surges = append(surges, surge{sourceCandidate: c, usual: usual})
		}
	}
	return surges
}

// covers reports whether n, if there is one, spans some of [from, to).
func covers(n *coreannotations.PugNote, from, to time.Time) bool {
	return n != nil && n.Span.End.After(from) && n.Span.Start.Before(to)
}

// placed returns the surges that get a note on day, up to until, or more of the
// one they have, so that at most sourceMaxPerProject of a project's notes cover
// some of it. A domain whose note does already keeps its place, and the places
// left go to a project's first surges. The rest are skips, and the log says how
// many each project has.
func placed(ctx context.Context, surges []surge, live map[string]map[string]*coreannotations.PugNote, day, until time.Time, res *Result) []surge {
	taken := map[string]int{} // places, by project
	for projectID, notes := range live {
		for _, n := range notes {
			if covers(n, day, until) {
				taken[projectID]++
			}
		}
	}
	left := map[string]int{} // surges without a place, by project
	surges = slices.DeleteFunc(surges, func(sg surge) bool {
		if covers(sg.live, day, until) {
			return false
		}
		if taken[sg.projectID] >= sourceMaxPerProject {
			left[sg.projectID]++
			return true
		}
		taken[sg.projectID]++
		return false
	})
	for _, projectID := range slices.Sorted(maps.Keys(left)) {
		res.Skipped += left[projectID]
		slog.InfoContext(ctx, "a project has all its traffic source notes for a day, so its other surges get none",
			slog.String("project_id", projectID), slog.Time("day", day), slog.Int("surges", left[projectID]))
	}
	return surges
}

// notASource returns why a referrer domain is no traffic source of a project
// whose pages are on hosts, or "" when it is one.
func notASource(domain string, hosts map[string]bool) string {
	switch {
	case !attribution.ValidHostname(domain):
		return "not a hostname"
	case hosts[attribution.BareHost(domain)]:
		return "the project's own hostname"
	case attribution.IsSearchReferrer(strings.TrimSuffix(domain, ".")):
		// A DNS name may end in a dot, which the search sets don't have.
		return "a search engine"
	}
	return ""
}

// usualDay averages a domain's visitors over the history days that start at or
// after tracked, when pug began to track the project's site, a day with none
// counting zero. judged is false when no day does: the project has no history to
// judge by.
func usualDay(starts []time.Time, tracked time.Time, visitors []int64) (usual float64, judged bool) {
	var sum int64
	days := 0
	for i, start := range starts {
		if start.Before(tracked) {
			continue
		}
		sum += visitors[i]
		days++
	}
	if days == 0 {
		return 0, false
	}
	return float64(sum) / float64(days), true
}

// surging is the rule: a day's visitors are at least sourceMinVisitors, and at
// least sourceFactor times the usual day.
func surging(visitors int64, usual float64) bool {
	return visitors >= sourceMinVisitors && float64(visitors) >= sourceFactor*usual
}

// noteSource writes the note of c, a surge on the last of the days that start at
// starts, up to until: a new note, or c's live note extended to cover the day.
// It writes a live note only when its end moves, it has more visitors, a busier
// day, or a landing page or campaign with more, or the counts of their next steps
// have news. Its chart, which everyone else's visitors change too, is only counted
// for a write.
func (s *Service) noteSource(ctx context.Context, r reader, z zoneProjects, starts []time.Time, until time.Time, c surge, res *Result) error {
	key, live := sourceKey(c.domain), c.live
	attrs := []any{slog.String("project_id", c.projectID), slog.String("group_key_digest", keyDigest(key))}
	day := starts[historyDays]
	var stored *annotationsv1.TrafficSourceDetails
	if live != nil {
		stored, _ = live.Details.(*annotationsv1.TrafficSourceDetails)
	}
	buckets, err := r.domainBuckets(ctx, c.projectID, c.domain, day, until)
	if err != nil {
		return failed(ctx, "read a traffic source's half hours", err, attrs...)
	}
	if len(buckets) == 0 {
		// Its rows went after the candidates read, as when a person's data was
		// erased.
		return nil
	}
	end := buckets[len(buckets)-1].start.Add(halfHour)
	if until.Before(end) {
		end = until
	}
	span := coreannotations.Span{Start: surgeStart(buckets, c.usual), End: end}
	peak := c.visitors
	if live != nil {
		span.Start = live.Span.Start
		if live.Span.End.After(span.End) {
			span.End = live.Span.End
		}
		peak = max(peak, stored.GetPeakDayVisitorCount())
	}
	visitors, err := r.domainVisitors(ctx, c.projectID, c.domain, span.Start, span.End)
	if err != nil {
		return failed(ctx, "read a traffic source's visitors", err, attrs...)
	}
	firstDay, lastDay := spanDays(span, z.loc)
	if firstDay.Equal(lastDay) {
		// The span lies within the day, and some of its visitors may have come
		// since the day's were read.
		peak = max(peak, visitors)
	}
	page, campaign, err := r.domainTops(ctx, c.projectID, c.domain, day, until)
	if err != nil {
		return failed(ctx, "read a traffic source's landing page and campaign", err, attrs...)
	}
	if live != nil {
		page, campaign = busier(stored.GetLandingPage(), page), busier(stored.GetCampaign(), campaign)
	}
	longer := live == nil || span.End.After(live.Span.End)
	// Whether the day itself changes the note. A count that fell, as after an
	// erasure, doesn't.
	changed := longer || peak > stored.GetPeakDayVisitorCount() ||
		!proto.Equal(page, stored.GetLandingPage()) || !proto.Equal(campaign, stored.GetCampaign())
	if !changed && live.Span.End.After(until) {
		// The note covers some of the next day too, and is judged on it next, over its
		// whole span again. More visitors, and what they did next, are left for that
		// write.
		return nil
	}
	kept := stored.GetOutcome()
	if longer {
		kept = nil
	}
	outcome, outcomeErr := s.sourceOutcome(ctx, r, z, c, span, kept, attrs)
	// A note that covers no more time stays as it is, rather than lose counts that still fit it. A later pass writes all
	// that is new.
	if outcomeErr != nil && (ctx.Err() != nil || kept != nil) {
		return outcomeErr
	}
	days := int32(lastDay.Sub(firstDay)/(24*time.Hour)) + 1
	// A note with something else to say is worth writing without its outcome,
	// which a later pass reads again.
	if !changed && visitors <= stored.GetVisitorCount() && (outcomeErr != nil || !outcomeNews(outcome, stored.GetOutcome(), days)) {
		return outcomeErr
	}
	// The note's visitors are counted up to until, or to its end when it runs on into
	// the next day.
	chart, chartErr := r.sourceChart(ctx, c.projectID, c.domain, span.Start, later(span.End, until))
	if chartErr != nil {
		chartErr = failed(ctx, "read a traffic source's chart", chartErr, attrs...)
		if ctx.Err() != nil {
			return errors.Join(outcomeErr, chartErr)
		}
	}
	details := annotationsv1.TrafficSourceDetails_builder{
		ReferrerDomain:      proto.String(c.domain),
		VisitorCount:        proto.Int64(visitors),
		PeakDayVisitorCount: proto.Int64(peak),
		DayCount:            proto.Int32(days),
		UsualDailyVisitors:  proto.Float64(c.usual),
		LandingPage:         page,
		Campaign:            campaign,
		Outcome:             outcome,
		Chart:               chart,
	}.Build()
	err = s.note(ctx, s.cfg.TrafficSources, coreannotations.PugNoteWrite{
		ProjectID:  c.projectID,
		Origin:     annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE,
		GroupKey:   key,
		EndedAfter: liveSince(starts),
		Live:       live,
		Span:       span,
		Text:       sourceText(details, span, z.loc),
		Details:    details,
		Emoji:      sourceEmoji,
		Category:   commonannotationsv1.Category_CATEGORY_TRAFFIC,
	}, res)
	return errors.Join(outcomeErr, chartErr, err)
}

// sourceOutcome is reader.outcome for the note of c over span, by the project's goals as they are now.
func (s *Service) sourceOutcome(ctx context.Context, r reader, z zoneProjects, c surge, span coreannotations.Span,
	kept *annotationsv1.TrafficSourceOutcome, attrs []any,
) (*annotationsv1.TrafficSourceOutcome, error) {
	gs, err := s.goals.List(ctx, c.projectID)
	if err != nil {
		return nil, fmt.Errorf("notes: read a traffic source's goals: %w", err) // List logged it
	}
	o, err := r.outcome(ctx, c.projectID, c.domain, z.created[c.projectID], z.loc, span, gs, kept)
	if err != nil {
		return nil, failed(ctx, "read a traffic source's next steps", err, attrs...)
	}
	return o, nil
}

// busier returns whichever of a note's stored value and the judged day's had
// more visitors on its busiest day, stored on a tie, so a value a note names
// cleared the bar on a day of its own.
func busier[T interface{ GetPeakDayVisitorCount() int64 }](stored, judged T) T {
	if judged.GetPeakDayVisitorCount() > stored.GetPeakDayVisitorCount() {
		return judged
	}
	return stored
}

// outcomeNews reports whether counted, the outcome now of a note of so many days, is worth writing over stored: when it says
// something else, when the project's goals changed or another visitor reached one, when it has counts that stored lacks, and
// when the last of the note's visitors ran out of time to take a step. The last two can leave what the note says as it is,
// but not its counts.
func outcomeNews(counted, stored *annotationsv1.TrafficSourceOutcome, days int32) bool {
	return outcomeSentence(counted, days) != outcomeSentence(stored, days) || !stored.HasVisitorCount() ||
		counted.HasUsualNextStepVisitorsInSpan() && !stored.HasUsualNextStepVisitorsInSpan() ||
		counted.GetPendingVisitorCount() == 0 && stored.GetPendingVisitorCount() > 0 || !sameGoals(counted.GetGoals(), stored.GetGoals())
}

// sameGoals reports whether counted, a note's goals now, has nothing to write over
// stored: the project's goals are the same, as many of the note's visitors reached
// each, and it is as before whether any still have time to.
func sameGoals(counted, stored []*annotationsv1.GoalOutcome) bool {
	return slices.EqualFunc(counted, stored, func(now, then *annotationsv1.GoalOutcome) bool {
		return now.GetGoalId() == then.GetGoalId() && now.GetGoalEtag() == then.GetGoalEtag() &&
			now.GetVisitorCount() == then.GetVisitorCount() && (now.GetPendingVisitorCount() == 0) == (then.GetPendingVisitorCount() == 0)
	})
}

// bucketVisitors are a domain's visitors in one half hour.
type bucketVisitors struct {
	start    time.Time
	visitors int64
}

// surgeStart returns when a new note of a domain starts: at the first of its
// day's half hours with at least twice a usual half hour's visitors, and at
// least one. buckets are the day's half hours with any, in order; their visitors
// add up to at least the day's, which are at least five usual days, so one of
// them always has that many.
func surgeStart(buckets []bucketVisitors, usual float64) time.Time {
	least := max(1, 2*usual/halfHoursPerDay)
	for _, b := range buckets {
		if float64(b.visitors) >= least {
			return b.start
		}
	}
	return buckets[0].start
}

// candidateProjects returns the projects cands name, each once.
func candidateProjects(cands []sourceCandidate) []string {
	var ids []string
	for _, c := range cands {
		if !slices.Contains(ids, c.projectID) {
			ids = append(ids, c.projectID)
		}
	}
	return ids
}

// referrals holds every read of page views from referrer domains that ingest
// didn't tag as a bot's, over [from, to).
func referrals(from, to time.Time, more ...chq.Condition) []chq.Condition {
	return append([]chq.Condition{
		chq.Eq("kind", "page_view"),
		chq.Eq("dim_name", referrerDim),
		chq.BotFilter(false, ""),
		chq.Gte("bucket", from.UTC()),
		chq.Lt("bucket", to.UTC()),
	}, more...)
}

// sourceCandidates returns the referrer domains that brought each of
// projectIDs at least sourceMinVisitors visitors over [from, to), in the order
// of projectIDs, and a project's with the most visitors first. Each pass starts
// projectIDs at another project, so one that is cut short leaves out others.
func (r reader) sourceCandidates(ctx context.Context, projectIDs []string, from, to time.Time) ([]sourceCandidate, error) {
	query, args, err := chq.NewQuery().
		Select("project_id", "dim_value", "uniqMerge(uniq_state) AS visitors").
		From(rollup30m.Table).
		Where(referrals(from, to, chq.In("project_id", projectIDs), chq.Neq("dim_value", ""))...).
		GroupBy("project_id", "dim_value").
		HavingExpr("visitors >= ?", sourceMinVisitors).
		OrderBy("project_id", "visitors DESC", "dim_value").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the traffic source candidates query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read traffic source candidates: %w", err)
	}
	defer rows.Close()
	var out []sourceCandidate
	for rows.Next() {
		var (
			c        sourceCandidate
			visitors uint64
		)
		if err := rows.Scan(&c.projectID, &c.domain, &visitors); err != nil {
			return nil, fmt.Errorf("scan a traffic source candidate: %w", err)
		}
		c.visitors = int64(visitors)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read traffic source candidates: %w", err)
	}
	place := make(map[string]int, len(projectIDs))
	for i, id := range projectIDs {
		place[id] = i
	}
	slices.SortStableFunc(out, func(a, b sourceCandidate) int { return cmp.Compare(place[a.projectID], place[b.projectID]) })
	return out, nil
}

// firstPageViews returns, for each of projectIDs with any, the start of the half
// hour of its first page view over [from, to) since the project was created. One
// dated before that is a wrong clock's or an import's, and would make history of
// days on which pug didn't track the site yet. The few projects with one take a
// read each, as a query that also gave the creation of each could be too long.
func (r reader) firstPageViews(ctx context.Context, projectIDs []string, created map[string]time.Time, from, to time.Time) (map[string]time.Time, error) {
	pageView := chq.Eq("kind", "page_view")
	first, err := r.firstEvents(ctx, projectIDs, from, to, pageView)
	if err != nil {
		return nil, err
	}
	for id, start := range first {
		// The half hour a project was created in can hold its first page view.
		since := created[id].Truncate(halfHour)
		if !start.Before(since) {
			continue
		}
		own, err := r.firstEvents(ctx, []string{id}, since, to, pageView)
		if err != nil {
			return nil, err
		}
		if start, ok := own[id]; ok {
			first[id] = start
		} else {
			delete(first, id)
		}
	}
	return first, nil
}

// hostnames returns the hostnames each of projectIDs had pages viewed on over
// [from, to), as attribution.BareHost gives them.
func (r reader) hostnames(ctx context.Context, projectIDs []string, from, to time.Time) (map[string]map[string]bool, error) {
	query, args, err := chq.NewQuery().
		Select("project_id", "dim_value").
		From(rollup30m.Table).
		Where(
			chq.In("project_id", projectIDs),
			chq.Eq("kind", "page_view"),
			chq.Eq("dim_name", "$hostname"),
			chq.Neq("dim_value", ""),
			chq.Gte("bucket", from.UTC()),
			chq.Lt("bucket", to.UTC()),
		).
		GroupBy("project_id", "dim_value").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the hostnames query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read hostnames: %w", err)
	}
	defer rows.Close()
	out := make(map[string]map[string]bool, len(projectIDs))
	for rows.Next() {
		var projectID, host string
		if err := rows.Scan(&projectID, &host); err != nil {
			return nil, fmt.Errorf("scan a hostname: %w", err)
		}
		if out[projectID] == nil {
			out[projectID] = map[string]bool{}
		}
		out[projectID][attribution.BareHost(host)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read hostnames: %w", err)
	}
	return out, nil
}

// sourceHistory returns the visitors from each candidate's domain to its
// project on each of the days that start at starts, consecutive days of which
// the last ends at end, sourceReadDomains candidates a read. A day's visitors
// are each counted once.
func (r reader) sourceHistory(ctx context.Context, cands []sourceCandidate, starts []time.Time, end time.Time) (map[pairKey][]int64, error) {
	out := make(map[pairKey][]int64, len(cands))
	for _, c := range cands {
		out[c.key()] = make([]int64, len(starts))
	}
	for some := range slices.Chunk(cands, sourceReadDomains) {
		if err := r.addHistory(ctx, some, starts, end, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// addHistory sets the days of cands in out, in one read. Each half hour falls in
// the last day that starts at or before it, by the starts themselves rather than
// ClickHouse's zone functions.
func (r reader) addHistory(ctx context.Context, cands []sourceCandidate, starts []time.Time, end time.Time, out map[pairKey][]int64) error {
	var domains []string
	for _, c := range cands {
		if !slices.Contains(domains, c.domain) {
			domains = append(domains, c.domain)
		}
	}
	seconds := make([]int64, len(starts))
	for i, start := range starts {
		seconds[i] = start.Unix()
	}
	query, args, err := chq.NewQuery().
		Select("project_id", "dim_value").
		SelectExpr("arrayLastIndex(x -> x <= toUnixTimestamp(bucket), ?) AS day", seconds).
		Select("uniqMerge(uniq_state) AS visitors").
		From(rollup30m.Table).
		Where(referrals(starts[0], end, chq.In("project_id", candidateProjects(cands)), chq.In("dim_value", domains))...).
		GroupBy("project_id", "dim_value", "day").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return fmt.Errorf("build the traffic source history query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("read traffic source history: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			k        pairKey
			day      uint32 // arrayLastIndex's type
			visitors uint64
		)
		if err := rows.Scan(&k.projectID, &k.domain, &day, &visitors); err != nil {
			return fmt.Errorf("scan a traffic source's day: %w", err)
		}
		// The query reads two projects' domains crosswise; only the candidates
		// count. day is 1-based.
		if days, ok := out[k]; ok && day >= 1 && int(day) <= len(days) {
			days[day-1] = int64(visitors)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read traffic source history: %w", err)
	}
	return nil
}

// domainBuckets returns the visitors from domain to the project in each half
// hour over [from, to) that had any, in order.
func (r reader) domainBuckets(ctx context.Context, projectID, domain string, from, to time.Time) ([]bucketVisitors, error) {
	query, args, err := chq.NewQuery().
		Select("bucket", "uniqMerge(uniq_state) AS visitors").
		From(rollup30m.Table).
		Where(referrals(from, to, chq.Eq("project_id", projectID), chq.Eq("dim_value", domain))...).
		GroupBy("bucket").
		OrderBy("bucket").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the traffic source half hours query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read a traffic source's half hours: %w", err)
	}
	defer rows.Close()
	var out []bucketVisitors
	for rows.Next() {
		var (
			b        bucketVisitors
			visitors uint64
		)
		if err := rows.Scan(&b.start, &visitors); err != nil {
			return nil, fmt.Errorf("scan a traffic source's half hour: %w", err)
		}
		b.visitors = int64(visitors)
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read a traffic source's half hours: %w", err)
	}
	return out, nil
}

// domainVisitors returns the visitors from domain to the project over [from,
// to), each counted once.
func (r reader) domainVisitors(ctx context.Context, projectID, domain string, from, to time.Time) (int64, error) {
	query, args, err := chq.NewQuery().
		Select("uniqMerge(uniq_state)").
		From(rollup30m.Table).
		Where(referrals(from, to, chq.Eq("project_id", projectID), chq.Eq("dim_value", domain))...).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return 0, fmt.Errorf("build the traffic source visitors query: %w", err)
	}
	var visitors uint64
	if err := r.ch.QueryRow(ctx, query, args...).Scan(&visitors); err != nil {
		return 0, fmt.Errorf("read a traffic source's visitors: %w", err)
	}
	return int64(visitors), nil
}

// landed holds every read of page views from domain that ingest didn't tag as
// a bot's, over [from, to), from events.
func landed(domain string, from, to time.Time, more ...chq.Condition) []chq.Condition {
	return append([]chq.Condition{
		chq.Eq("kind", "page_view"),
		chq.BotFilter(false, ""),
		chq.Eq("referrer_domain", domain),
		chq.Gte("occur_time", from.UTC()),
		chq.Lt("occur_time", to.UTC()),
	}, more...)
}

// domainTops returns the path that the most visitors from domain to the
// project landed on over [from, to), and the campaign (its UTM campaign,
// source and medium) that the most arrived with, each nil when fewer than
// valueMinVisitors had it. A session lands on the first page it views from
// domain: a single-page site's referrer stays the same as its visitors open
// other pages. A tie goes to the first value in order. It reads events, since
// the rollup holds one dimension a row, and its values are CleanValue's.
func (r reader) domainTops(ctx context.Context, projectID, domain string, from, to time.Time) (
	*annotationsv1.TrafficSourcePage, *annotationsv1.TrafficSourceCampaign, error,
) {
	query, args, err := chq.NewQuery().
		With("landings", chq.NewQuery().
			Select("distinct_id", "argMin(pathname, occur_time) AS landing").
			From("events").
			Where(landed(domain, from, to, chq.Eq("project_id", projectID), chq.Neq("pathname", ""))...).
			GroupBy("session_id", "distinct_id")).
		Select("landing", "uniqExact(distinct_id) AS visitors").
		From("landings").
		GroupBy("landing").
		HavingExpr("visitors >= ?", valueMinVisitors).
		OrderBy("visitors DESC", "landing").
		Limit(1).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, nil, fmt.Errorf("build the landing page query: %w", err)
	}
	var (
		path     string
		visitors uint64
		page     *annotationsv1.TrafficSourcePage
	)
	found, err := r.top(ctx, query, args, &path, &visitors)
	if err != nil {
		return nil, nil, fmt.Errorf("read a traffic source's landing page: %w", err)
	}
	if path = CleanValue(path); found && path != "" {
		page = annotationsv1.TrafficSourcePage_builder{
			Path:                proto.String(path),
			PeakDayVisitorCount: proto.Int64(int64(visitors)),
		}.Build()
	}

	query, args, err = chq.NewQuery().
		Select("utm_campaign", "utm_source", "utm_medium", "uniqExact(distinct_id) AS visitors").
		From("events").
		Where(landed(domain, from, to, chq.Eq("project_id", projectID), chq.Neq("utm_campaign", ""))...).
		GroupBy("utm_campaign", "utm_source", "utm_medium").
		HavingExpr("visitors >= ?", valueMinVisitors).
		OrderBy("visitors DESC", "utm_campaign", "utm_source", "utm_medium").
		Limit(1).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, nil, fmt.Errorf("build the campaign query: %w", err)
	}
	var (
		name, source, medium string
		campaign             *annotationsv1.TrafficSourceCampaign
	)
	found, err = r.top(ctx, query, args, &name, &source, &medium, &visitors)
	if err != nil {
		return nil, nil, fmt.Errorf("read a traffic source's campaign: %w", err)
	}
	if name = CleanValue(name); found && name != "" {
		campaign = annotationsv1.TrafficSourceCampaign_builder{
			UtmCampaign:         proto.String(name),
			UtmSource:           proto.String(CleanValue(source)),
			UtmMedium:           proto.String(CleanValue(medium)),
			PeakDayVisitorCount: proto.Int64(int64(visitors)),
		}.Build()
	}
	return page, campaign, nil
}

// top runs a query of at most one row and scans it into dest. found is false
// when the query has no row. It reads on past the row, since ClickHouse can fail
// a query after sending it.
func (r reader) top(ctx context.Context, query string, args []any, dest ...any) (found bool, err error) {
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return false, err
		}
		found = true
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return found, nil
}
