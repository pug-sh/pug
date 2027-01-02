// Package tilecache holds what Redis knows of slow dashboard tiles: their finished answers,
// who is making one now, and which of them `pug cron tiles` keeps recent.
package tilecache

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// builderVersion is part of every answer's key. Raise it in a change that makes a query
// return something else, or the answers stored before it stay up for a day.
const builderVersion = 15

// OldAfter is how long an answer on a chart by g stays recent. It is 0 for a chart whose
// answers are never stored.
func OldAfter(g insightsv1.Granularity) time.Duration {
	switch g {
	case insightsv1.Granularity_GRANULARITY_HOUR:
		return 15 * time.Minute
	case insightsv1.Granularity_GRANULARITY_DAY:
		return time.Hour
	case insightsv1.Granularity_GRANULARITY_WEEK, insightsv1.Granularity_GRANULARITY_MONTH:
		return 6 * time.Hour
	case insightsv1.Granularity_GRANULARITY_UNSPECIFIED, insightsv1.Granularity_GRANULARITY_MINUTE:
		return 0
	}
	return 0
}

// Question is what a tile asks in one project: an insight by a granularity, over a window.
type Question struct {
	projectID   string
	hash        string // see Hash
	granularity insightsv1.Granularity
	window      string  // the window's name
	ranges      []Range // the ranges the window is; with none the cron can't keep it warm
	personal    bool    // an answer can hold a person's id, email or path

	sinceMidnight time.Duration // how long ago the project's day began
}

// NewQuestion returns the question req asks of a project at now. It reports false for one
// whose answer is never stored.
func NewQuestion(projectID string, req *insightsv1.QueryRequest, now time.Time) (Question, bool) {
	if OldAfter(req.GetGranularity()) == 0 || req.HasComparisonTimeRange() {
		return Question{}, false
	}
	loc, err := tzx.Load(req.GetTimezone())
	if err != nil {
		return Question{}, false // the query itself refuses the zone
	}
	tr := req.GetTimeRange()
	window, ranges, ok := nameWindow(tr.GetFrom().AsTime(), tr.GetTo().AsTime(), now, req.GetGranularity(), loc)
	if !ok {
		return Question{}, false
	}
	hash, err := Hash(req)
	if err != nil {
		return Question{}, false
	}
	return Question{
		projectID:   projectID,
		hash:        hash,
		granularity: req.GetGranularity(),
		window:      window,
		ranges:      ranges,
		personal:    personal(req.GetSpec()),

		sinceMidnight: now.Sub(Midnight(now, 0, loc)),
	}, true
}

// Hash is everything req asks but its window, hashed: the insight, the granularity and the
// timezone. The cron's list holds it, so a filter's value never reaches Redis.
func Hash(req *insightsv1.QueryRequest) (string, error) {
	// The whole request, so that a field added to it later counts by itself.
	q := proto.CloneOf(req)
	q.ClearTimeRange()
	q.ClearMaxAge()
	// Formulas and the hidden flag only change what the chart draws from the answer. But a usual range in it is that of
	// the formula's line.
	if spec := q.GetSpec(); spec != nil {
		if spec.GetIncludeUsualRange() {
			for _, f := range spec.GetFormulas() {
				f.ClearName()
			}
		} else {
			spec.SetFormulas(nil)
		}
		for _, e := range spec.GetEvents() {
			e.ClearHidden()
		}
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(q)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// personal reports whether an answer to spec can hold what names a person.
func personal(spec *insightsv1.InsightQuerySpec) bool {
	switch spec.GetInsightType() {
	case insightsv1.InsightType_INSIGHT_TYPE_TRENDS, insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION,
		insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, insightsv1.InsightType_INSIGHT_TYPE_RETENTION,
		insightsv1.InsightType_INSIGHT_TYPE_MAP, insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS,
		insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE, insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN,
		insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR, insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST:
		return len(spec.GetBreakdowns()) > 0
	case insightsv1.InsightType_INSIGHT_TYPE_TOP_K, insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW:
	}
	return true
}

// ID names q within its project. It is the same from one day to the next while q's window is
// a board's range.
func (q Question) ID() string {
	return strings.Join([]string{strconv.Itoa(builderVersion), q.hash, q.window}, ":")
}

// Warmable reports whether the cron can keep q warm.
func (q Question) Warmable() bool { return len(q.ranges) > 0 }

// MaxAge is how old an answer to q may be for a request that allows asked. A board's range
// starts a day later from the project's midnight on, so yesterday's answer only does for a
// request that takes any stored one.
func (q Question) MaxAge(asked time.Duration) time.Duration {
	if asked >= answerTTL || !q.Warmable() {
		return asked
	}
	return min(asked, q.sinceMidnight)
}

// entries are q's places on the cron's list, one for each length of board its window is.
func (q Question) entries() []Entry {
	out := make([]Entry, len(q.ranges))
	for i, r := range q.ranges {
		out[i] = Entry{Hash: q.hash, Granularity: q.granularity, Range: r}
	}
	return out
}

// Entry is a question on the cron's list. It names no window's times: its range gives them.
type Entry struct {
	Hash        string
	Granularity insightsv1.Granularity
	Range       Range
	Viewed      time.Time // when someone last asked it
}

func (e Entry) member() string {
	return strings.Join([]string{e.Hash, strconv.Itoa(int(e.Granularity)), e.Range.String()}, ":")
}

func parseEntry(member string, viewed time.Time) (Entry, bool) {
	parts := strings.Split(member, ":")
	if len(parts) != 3 {
		return Entry{}, false
	}
	g, err := strconv.ParseInt(parts[1], 10, 32)
	r, ok := rangeNames[parts[2]]
	if err != nil || !ok {
		return Entry{}, false
	}
	return Entry{Hash: parts[0], Granularity: insightsv1.Granularity(g), Range: r, Viewed: viewed}, true
}
