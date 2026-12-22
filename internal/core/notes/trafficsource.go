package notes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	// sourceMaxPerProject is the most domains the pass judges for a project on
	// one day, those with the most visitors, so that one project can't use up
	// the time every project's notes share.
	sourceMaxPerProject = 20
	// sourceReadDomains is the most domains a read names. One can take 253 bytes,
	// and ClickHouse takes 256 KiB of query text by default.
	sourceReadDomains = 200
	// historyDays are the days before the one judged that a domain's usual day
	// averages.
	historyDays = 28
	// halfHoursPerDay is how many half hours a usual day has, to make a usual
	// half hour of a usual day.
	halfHoursPerDay = 48
	// minSpan is the shortest span annotations_span_length lets a note other
	// than a burst note have.
	minSpan = time.Minute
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

// zoneProjects are the live projects in one reporting zone.
type zoneProjects struct {
	loc *time.Location
	ids []string
}

// byZone groups projects by their zone, in the zones' name order.
func byZone(projects []Project) []zoneProjects {
	var out []zoneProjects
	for _, p := range projects {
		i := slices.IndexFunc(out, func(z zoneProjects) bool { return z.loc.String() == p.Loc.String() })
		if i < 0 {
			i = len(out)
			out = append(out, zoneProjects{loc: p.Loc})
		}
		out[i].ids = append(out[i].ids, p.ID)
	}
	slices.SortFunc(out, func(a, b zoneProjects) int { return strings.Compare(a.loc.String(), b.loc.String()) })
	return out
}

// trafficSources runs the traffic_source source: it notes a referrer domain
// that brought a project far more visitors yesterday or today than on its usual
// day. Each zone's projects are judged on that zone's days, and a zone, a day or
// a note that fails doesn't stop the rest.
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
	return res, errors.Join(errs...)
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
// historyDays before it are its history.
func (s *Service) sourcesOnDay(ctx context.Context, r reader, z zoneProjects, starts []time.Time, until time.Time, res *Result) error {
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
	sources := map[string]int{} // each project's so far, the most visitors first
	cands = slices.DeleteFunc(cands, func(c sourceCandidate) bool {
		why := notASource(c.domain, hosts[c.projectID])
		if why == "" {
			if sources[c.projectID]++; sources[c.projectID] > sourceMaxPerProject {
				why = "past the project's busiest sources"
			}
		}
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

	first, err := r.firstEvents(ctx, candidateProjects(cands), starts[0].Add(-24*time.Hour), until)
	if err != nil {
		return failed(ctx, "read the projects' first events", err, zone)
	}
	history, err := r.sourceHistory(ctx, cands, starts[:historyDays], day)
	if err != nil {
		return failed(ctx, "read the traffic sources' history", err, zone)
	}
	var errs []error
	for _, c := range cands {
		firstEvents, ok := first[c.projectID]
		if !ok {
			continue
		}
		usual, judged := usualDay(starts[:historyDays], firstEvents, history[c.key()])
		if !judged {
			continue
		}
		if err := s.noteSource(ctx, r, z.loc, starts, until, c, usual, res); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// notASource returns why a referrer domain is no traffic source of a project
// whose pages are on hosts, or "" when it is one.
func notASource(domain string, hosts map[string]bool) string {
	switch {
	case !attribution.ValidHostname(domain):
		return "not a hostname"
	case hosts[bareHost(domain)]:
		return "the project's own hostname"
	case attribution.IsSearchReferrer(strings.TrimSuffix(domain, ".")):
		// A DNS name may end in a dot, which the search sets don't have.
		return "a search engine"
	}
	return ""
}

// bareHost lowercases a hostname and drops one leading "www.", as ingest does
// to a referrer domain, and a trailing dot, which ingest keeps on both: a DNS
// name may end in one, so example.com. and example.com are one host.
func bareHost(host string) string {
	return strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(host), "."), "www.")
}

// usualDay averages a domain's visitors over the history days that start at
// or after the project's first events, a day with none counting zero. judged
// is false when no day does: the project has no history to judge by.
func usualDay(starts []time.Time, firstEvents time.Time, visitors []int64) (usual float64, judged bool) {
	var sum int64
	days := 0
	for i, start := range starts {
		if start.Before(firstEvents) {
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

// noteSource judges a candidate whose project has a usual day on the last of the
// days that start at starts, up to until, and writes its note when the domain
// passes the rule. A live note is judged against the usual day stored when it
// started, since a surge's own days raise the later days' usual day, and is
// extended; otherwise a new note needs usual, the judged day's, passed. A note
// holds maxNoteDays at most, and is written again only when its end moves, it has
// more visitors or a landing page or campaign with more, or what it says of their
// next steps changes.
func (s *Service) noteSource(ctx context.Context, r reader, loc *time.Location, starts []time.Time, until time.Time,
	c sourceCandidate, usual float64, res *Result,
) error {
	key := sourceKey(c.domain)
	attrs := []any{slog.String("project_id", c.projectID), slog.String("group_key_digest", keyDigest(key))}
	day := starts[historyDays]
	// A note with a visitor on the day before ends after that day starts, by
	// minutes when no later pass moved its end. One that ends as the day starts had
	// its last visitor earlier, and a quiet day since. The bound is inclusive, and
	// a note's times are in microseconds.
	endedAfter := starts[historyDays-1].Add(time.Microsecond)
	live, err := s.notes.LivePugNote(ctx, c.projectID, annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, key, endedAfter)
	if err != nil {
		return failed(ctx, "look up a live traffic source note", err, attrs...)
	}
	var stored *annotationsv1.TrafficSourceDetails
	if live != nil {
		if !holdsDay(loc, live.Span.Start, day) {
			// The note started after the day, as when an earlier pass failed on it,
			// or has all its days.
			return nil
		}
		stored, _ = live.Details.(*annotationsv1.TrafficSourceDetails)
		usual = stored.GetUsualDailyVisitors()
	}
	if !surging(c.visitors, usual) {
		return nil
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
	span := coreannotations.Span{Start: surgeStart(buckets, usual), End: end}
	peak := c.visitors
	if live != nil {
		span.Start = live.Span.Start
		if live.Span.End.After(span.End) {
			span.End = live.Span.End
		}
		peak = max(peak, stored.GetPeakDayVisitorCount())
	} else if span.End.Sub(span.Start) < minSpan {
		// The surge starts in the half hour this pass runs early in: the next
		// pass writes the note, as a span this short can't be stored.
		return nil
	}
	visitors, err := r.domainVisitors(ctx, c.projectID, c.domain, span.Start, span.End)
	if err != nil {
		return failed(ctx, "read a traffic source's visitors", err, attrs...)
	}
	firstDay, lastDay := spanDays(span, loc)
	if firstDay.Equal(lastDay) {
		// The span lies within the day, and some of its visitors may have come
		// since the day's were read.
		peak = max(peak, visitors)
	}
	page, campaign, err := r.domainTops(ctx, c.projectID, c.domain, day, until)
	if err != nil {
		return failed(ctx, "read a traffic source's landing page and campaign", err, attrs...)
	}
	outcome, err := r.outcome(ctx, c.projectID, c.domain, span, stored.GetOutcome())
	if err != nil {
		return failed(ctx, "read a traffic source's next steps", err, attrs...)
	}
	if live != nil {
		page, campaign = busier(stored.GetLandingPage(), page), busier(stored.GetCampaign(), campaign)
		if !span.End.After(live.Span.End) &&
			visitors <= stored.GetVisitorCount() && peak <= stored.GetPeakDayVisitorCount() &&
			proto.Equal(page, stored.GetLandingPage()) && proto.Equal(campaign, stored.GetCampaign()) &&
			outcomeSentence(outcome) == outcomeSentence(stored.GetOutcome()) {
			// Nothing to add. Fewer visitors, as after an erasure, don't change the
			// note either.
			return nil
		}
	}
	details := annotationsv1.TrafficSourceDetails_builder{
		ReferrerDomain:      proto.String(c.domain),
		VisitorCount:        proto.Int64(visitors),
		PeakDayVisitorCount: proto.Int64(peak),
		DayCount:            proto.Int32(int32(lastDay.Sub(firstDay)/(24*time.Hour)) + 1),
		UsualDailyVisitors:  proto.Float64(usual),
		LandingPage:         page,
		Campaign:            campaign,
		Outcome:             outcome,
	}.Build()
	return s.note(ctx, s.cfg.TrafficSources, live != nil, coreannotations.PugNoteWrite{
		ProjectID:  c.projectID,
		Origin:     annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE,
		GroupKey:   key,
		EndedAfter: endedAfter,
		Live:       live,
		Span:       span,
		Text:       sourceText(details, span, loc),
		Details:    details,
		Emoji:      sourceEmoji,
		Category:   commonannotationsv1.Category_CATEGORY_TRAFFIC,
	}, res)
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
// projectIDs at least sourceMinVisitors visitors over [from, to), a project's
// with the most visitors first.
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
	return out, nil
}

// hostnames returns the hostnames each of projectIDs had pages viewed on over
// [from, to), as bareHost gives them.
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
		out[projectID][bareHost(host)] = true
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
// valueMinVisitors had it. A tie goes to the first value in order. It reads
// events, since the rollup holds one dimension a row, and its values are
// cleanValue's.
func (r reader) domainTops(ctx context.Context, projectID, domain string, from, to time.Time) (
	*annotationsv1.TrafficSourcePage, *annotationsv1.TrafficSourceCampaign, error,
) {
	query, args, err := chq.NewQuery().
		Select("pathname", "uniqExact(distinct_id) AS visitors").
		From("events").
		Where(landed(domain, from, to, chq.Eq("project_id", projectID), chq.Neq("pathname", ""))...).
		GroupBy("pathname").
		HavingExpr("visitors >= ?", valueMinVisitors).
		OrderBy("visitors DESC", "pathname").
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
	if path = cleanValue(path); found && path != "" {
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
	if name = cleanValue(name); found && name != "" {
		campaign = annotationsv1.TrafficSourceCampaign_builder{
			UtmCampaign:         proto.String(name),
			UtmSource:           proto.String(cleanValue(source)),
			UtmMedium:           proto.String(cleanValue(medium)),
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
