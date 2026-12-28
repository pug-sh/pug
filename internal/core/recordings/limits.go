package recordings

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/redis/go-redis/v9"

	"github.com/pug-sh/pug/internal/cookieless"
)

// CountResult is what Count decided about one chunk's session.
type CountResult int

const (
	// NotYet: the session doesn't count from this chunk, because it is still shorter
	// than the minimum, or an earlier chunk already counted it. Store the chunk
	// uncounted.
	NotYet CountResult = iota
	// Counted: this chunk counts its session. Store it counted.
	Counted
	// Refused: counting the session would pass a cap, a limit or the per-IP brake.
	// Don't store the chunk.
	Refused
)

// Period is the usage period caps and limits are counted over: the org's, from its
// entitlement. Only NewPeriod builds one; the zero Period keys nothing.
type Period struct {
	start, end time.Time
}

// errNoPeriod refuses the zero Period, which would key the counters at year 1.
var errNoPeriod = errors.New("recordings: no usage period")

// NewPeriod is [start, end), which must be a non-empty span of set times.
func NewPeriod(start, end time.Time) (Period, error) {
	if start.IsZero() || end.IsZero() || !end.After(start) {
		return Period{}, fmt.Errorf("recordings: usage period [%s, %s) is not a span", start, end)
	}
	return Period{start: start, end: end}, nil
}

func (p Period) Start() time.Time { return p.start }
func (p Period) End() time.Time   { return p.end }

// CountInput is one uploaded chunk, as Count needs it.
type CountInput struct {
	ProjectID string
	OrgID     string
	SessionID string
	StreamID  string
	Seq       uint32
	// SessionStart is when the session started. Its rows are under that UTC day.
	SessionStart time.Time
	// Span is the session's length so far: this chunk's last event minus the
	// session's first recorded moment (FirstMoment).
	Span        time.Duration
	MinDuration time.Duration
	// ProjectCap is the project's own cap; nil for none.
	ProjectCap *int64
	// OrgLimit is the org's limit across its projects; nil for none (billing off).
	OrgLimit *int64
	Period   Period
	// ClientIP is the request's client IP, used only through ipHasher. Empty skips
	// the per-IP brake.
	ClientIP string
}

const (
	// sessionKeyTTL is the window an upload's session start is accepted in (48
	// hours). That outlives a session only by the SDKs' rule that one ends within
	// 24 hours: the server doesn't enforce it.
	sessionKeyTTL = 48 * time.Hour
	// perIPHourlyNewSessions is a flood brake for whoever holds a public key, set well
	// above what one office or carrier NAT shares so real visitors behind one address
	// are never refused.
	perIPHourlyNewSessions = 500
)

type ipHasher interface {
	DayOf(occur time.Time) (cookieless.Day, bool)
	HashIP(ctx context.Context, day cookieless.Day, projectID, ip string) (string, error)
}

// Limits counts recorded sessions against their project's cap and their org's
// limit, in Redis, and rebuilds a lost counter from ClickHouse.
type Limits struct {
	rdb   redis.Cmdable
	ch    driver.Conn
	ips   ipHasher
	now   func() time.Time
	perIP int64
}

func NewLimits(rdb redis.Cmdable, ch driver.Conn, ips ipHasher, now func() time.Time) *Limits {
	return &Limits{rdb: rdb, ch: ch, ips: ips, now: now, perIP: perIPHourlyNewSessions}
}

func firstKey(projectID, sessionID string) string { return "rec:first:" + projectID + ":" + sessionID }
func countedKey(projectID, sessionID string) string {
	return "rec:counted:" + projectID + ":" + sessionID
}
func projectCounterKey(in CountInput) string {
	return "rec:count:p:" + in.ProjectID + ":" + strconv.FormatInt(in.Period.start.Unix(), 10)
}
func orgCounterKey(in CountInput) string {
	return "rec:count:o:" + in.OrgID + ":" + strconv.FormatInt(in.Period.start.Unix(), 10)
}

// FirstMoment returns the session's first recorded moment: at, if no chunk of the
// session has set one yet, or the one set first. A session's chunks come from every
// tab, so the first writer wins rather than the earliest time.
func (l *Limits) FirstMoment(ctx context.Context, projectID, sessionID string, at time.Time) (time.Time, error) {
	prev, err := l.rdb.SetArgs(ctx, firstKey(projectID, sessionID), at.UnixMilli(),
		redis.SetArgs{Mode: "NX", Get: true, TTL: sessionKeyTTL}).Result()
	if errors.Is(err, redis.Nil) {
		return at, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("recordings: first moment: %w", err)
	}
	ms, err := strconv.ParseInt(prev, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("recordings: first moment %q: %w", prev, err)
	}
	return time.UnixMilli(ms).UTC(), nil
}

// Count decides whether this chunk counts its session. A session counts once, the
// first time its span reaches the minimum, if its project's cap, its org's limit
// and the per-IP brake allow. The counting chunk's stream and seq are kept, so a
// retry of that same chunk is counted again rather than stored uncounted.
func (l *Limits) Count(ctx context.Context, in CountInput) (CountResult, error) {
	if in.Period.start.IsZero() {
		return NotYet, errNoPeriod
	}
	if in.Span < in.MinDuration {
		return NotYet, nil
	}
	key := countedKey(in.ProjectID, in.SessionID)
	ours := in.StreamID + ":" + strconv.FormatUint(uint64(in.Seq), 10)

	holder, err := l.rdb.Get(ctx, key).Result()
	switch {
	case err == nil:
		if holder == ours {
			return Counted, nil
		}
		return NotYet, nil
	case !errors.Is(err, redis.Nil):
		return NotYet, fmt.Errorf("recordings: read counted mark: %w", err)
	}

	// Redis doesn't know the session as counted. If it lost the mark, ClickHouse has the
	// counted chunk once it is saved, and a counted session keeps recording uncounted.
	already, err := sessionCounted(ctx, l.ch, in.ProjectID, in.SessionID, in.SessionStart)
	if err != nil {
		return NotYet, err
	}
	if already {
		// A mark no chunk's stream and seq can equal.
		if err := l.rdb.SetNX(ctx, key, "restored", sessionKeyTTL).Err(); err != nil {
			return NotYet, fmt.Errorf("recordings: restore counted mark: %w", err)
		}
		return NotYet, nil
	}

	reached, err := l.Reached(ctx, in)
	if err != nil {
		return NotYet, err
	}
	if reached {
		return Refused, nil
	}
	ipKey, err := l.ipKey(ctx, in)
	if err != nil {
		return NotYet, err
	}
	if ipKey != "" {
		n, err := l.rdb.Get(ctx, ipKey).Int64()
		if err != nil && !errors.Is(err, redis.Nil) {
			return NotYet, fmt.Errorf("recordings: read per-IP count: %w", err)
		}
		if n >= l.perIP {
			return Refused, nil
		}
	}

	// The mark and the counters move together: a mark left without its counts
	// would read as this chunk's own on a retry, which then never counts.
	holder, err = countScript.Run(ctx, l.rdb, countKeys(in, ipKey), ours,
		int64(sessionKeyTTL/time.Second), in.Period.end.Add(24*time.Hour).Unix(), int64(time.Hour/time.Second)).Text()
	if err != nil {
		return NotYet, fmt.Errorf("recordings: count session: %w", err)
	}
	if holder == ours {
		return Counted, nil
	}
	// Another tab's chunk counted it in the meantime.
	return NotYet, nil
}

// countKeys are the keys countScript and releaseScript take: the session's mark,
// the two period counters and, when the brake applies, the per-IP counter.
func countKeys(in CountInput, ipKey string) []string {
	keys := []string{countedKey(in.ProjectID, in.SessionID), projectCounterKey(in), orgCounterKey(in)}
	if ipKey != "" {
		keys = append(keys, ipKey)
	}
	return keys
}

// countScript takes the session's counted mark and increments its counters as one
// step: if the mark is already held it returns the holder and changes nothing,
// and if an increment fails it undoes the others and sets no mark.
// ARGV: the chunk's stream:seq, the mark's TTL, the counters' expiry (unix
// seconds) and the per-IP counter's TTL.
var countScript = redis.NewScript(`
local held = redis.call('GET', KEYS[1])
if held then return held end
local done = {}
for i = 2, #KEYS do
  local r = redis.pcall('INCR', KEYS[i])
  if type(r) == 'table' and r.err then
    for _, k in ipairs(done) do redis.call('DECR', k) end
    return r
  end
  done[#done + 1] = KEYS[i]
end
redis.call('EXPIREAT', KEYS[2], ARGV[3])
redis.call('EXPIREAT', KEYS[3], ARGV[3])
if #KEYS == 4 then redis.call('EXPIRE', KEYS[4], ARGV[4]) end
redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
return ARGV[1]
`)

// releaseScript gives a count back: only when the chunk holds the session's mark,
// it drops the mark and decrements each counter still there.
var releaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('DEL', KEYS[1])
for i = 2, #KEYS do
  if redis.call('EXISTS', KEYS[i]) == 1 then redis.call('DECR', KEYS[i]) end
end
return 1
`)

// Release gives back the count Count gave this chunk, for a chunk counted and then
// not stored: the session then holds no cap slot it never used, and the chunk's
// retry counts it again. A chunk that doesn't hold the mark changes nothing.
func (l *Limits) Release(ctx context.Context, in CountInput) error {
	ipKey, err := l.ipKey(ctx, in)
	if err != nil {
		return err
	}
	ours := in.StreamID + ":" + strconv.FormatUint(uint64(in.Seq), 10)
	if err := releaseScript.Run(ctx, l.rdb, countKeys(in, ipKey), ours).Err(); err != nil {
		return fmt.Errorf("recordings: release count: %w", err)
	}
	return nil
}

// Reached is whether the project's cap or the org's limit is used up this period.
// Concurrent sessions can overshoot by a few: the limits are soft.
func (l *Limits) Reached(ctx context.Context, in CountInput) (bool, error) {
	project, org, err := l.counters(ctx, in)
	if err != nil {
		return false, err
	}
	if in.ProjectCap != nil && project >= *in.ProjectCap {
		return true, nil
	}
	return in.OrgLimit != nil && org >= *in.OrgLimit, nil
}

// Used reads how many sessions the project, and its whole org, counted in the
// period.
func (l *Limits) Used(ctx context.Context, projectID, orgID string, period Period) (project, org int64, err error) {
	return l.counters(ctx, CountInput{ProjectID: projectID, OrgID: orgID, Period: period})
}

// counters reads both period counters, rebuilding a missing one from the counted
// chunks in ClickHouse.
func (l *Limits) counters(ctx context.Context, in CountInput) (project, org int64, err error) {
	if in.Period.start.IsZero() {
		return 0, 0, errNoPeriod
	}
	keys := []string{projectCounterKey(in), orgCounterKey(in)}
	vals, err := l.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return 0, 0, fmt.Errorf("recordings: read counters: %w", err)
	}
	if vals[0] == nil || vals[1] == nil {
		p, o, err := ReadCountedSessions(ctx, l.ch, in.ProjectID, in.OrgID, in.Period.start, in.Period.end)
		if err != nil {
			return 0, 0, err
		}
		expireAt := in.Period.end.Add(24 * time.Hour)
		for i, n := range []int64{p, o} {
			if vals[i] != nil {
				continue
			}
			if err := l.rdb.SetArgs(ctx, keys[i], n, redis.SetArgs{Mode: "NX", ExpireAt: expireAt}).Err(); err != nil && !errors.Is(err, redis.Nil) {
				return 0, 0, fmt.Errorf("recordings: rebuild counter: %w", err)
			}
		}
		if vals, err = l.rdb.MGet(ctx, keys...).Result(); err != nil {
			return 0, 0, fmt.Errorf("recordings: read counters: %w", err)
		}
	}
	if project, err = counterValue(vals[0]); err != nil {
		return 0, 0, err
	}
	if org, err = counterValue(vals[1]); err != nil {
		return 0, 0, err
	}
	return project, org, nil
}

func counterValue(v any) (int64, error) {
	s, ok := v.(string)
	if !ok {
		return 0, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("recordings: counter %q: %w", s, err)
	}
	return n, nil
}

func (l *Limits) ipKey(ctx context.Context, in CountInput) (string, error) {
	if in.ClientIP == "" {
		return "", nil
	}
	now := l.now()
	day, _ := l.ips.DayOf(now) // today is always in the window
	hash, err := l.ips.HashIP(ctx, day, in.ProjectID, in.ClientIP)
	if err != nil {
		return "", fmt.Errorf("recordings: hash client IP: %w", err)
	}
	return "rec:ip:" + in.ProjectID + ":" + hash + ":" + now.UTC().Format("2006010215"), nil
}

// ByteReservation is bytes AddBytes took from a day's budget, which ReturnBytes
// gives back. The zero value holds nothing.
type ByteReservation struct {
	key string
	n   int64
}

// AddBytes adds n to today's bytes under budget and reports whether that stays
// within it. Bytes over budget are taken back out, so the upload refused for them
// doesn't count against a smaller one later. Within budget, the reservation gives
// the bytes back if the upload then fails.
func (l *Limits) AddBytes(ctx context.Context, budget ByteBudget, n int64) (ByteReservation, bool, error) {
	key := "rec:bytes:" + budget.owner + ":" + l.now().UTC().Format("20060102")
	pipe := l.rdb.TxPipeline()
	total := pipe.IncrBy(ctx, key, n)
	pipe.Expire(ctx, key, sessionKeyTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		return ByteReservation{}, false, fmt.Errorf("recordings: add bytes: %w", err)
	}
	if total.Val() <= budget.bytes {
		return ByteReservation{key: key, n: n}, true, nil
	}
	if err := l.rdb.DecrBy(ctx, key, n).Err(); err != nil {
		return ByteReservation{}, false, fmt.Errorf("recordings: take bytes back: %w", err)
	}
	return ByteReservation{}, false, nil
}

// ReturnBytes gives back what AddBytes reserved, for an upload that then failed,
// so an outage and the SDK's retries don't use up the day's budget.
func (l *Limits) ReturnBytes(ctx context.Context, r ByteReservation) error {
	if r.key == "" {
		return nil
	}
	if err := l.rdb.DecrBy(ctx, r.key, r.n).Err(); err != nil {
		return fmt.Errorf("recordings: return bytes: %w", err)
	}
	return nil
}

// bytesPerRecording is what a byte budget allows per recording: about the heaviest
// measured web recording, 2 MiB for 5 minutes.
const bytesPerRecording = 2 << 20

// ByteBudget is what a project, or a whole org, may upload in one day: four times a
// day's share of the recordings it may make a month, at 2 MiB each. It bounds what a
// public-key holder can store in uncounted chunks, which caps and limits don't cover.
// Sized for the web; app recordings run heavier and get their own sizing with Flutter
// replay.
type ByteBudget struct {
	owner string
	bytes int64
}

func ProjectByteBudget(projectID string, monthlyCap int64) ByteBudget {
	return ByteBudget{owner: projectID, bytes: dailyBytes(monthlyCap, 4)}
}

// OrgByteBudget is shared by the org's projects, and never under 100 recordings: a
// small org may make all of its month's on one day.
func OrgByteBudget(orgID string, monthlyLimit int64) ByteBudget {
	return ByteBudget{owner: "o:" + orgID, bytes: dailyBytes(monthlyLimit, 100)}
}

// dailyBytes stops short of an overflow, since a huge number may be typed to mean no limit.
func dailyBytes(monthly, least int64) int64 {
	return min(max(monthly/30*4, least), math.MaxInt64/bytesPerRecording) * bytesPerRecording
}
