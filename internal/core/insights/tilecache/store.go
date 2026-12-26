package tilecache

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	answerTTL = 24 * time.Hour
	listTTL   = 14 * 24 * time.Hour
	lockTTL   = 30 * time.Second
	endTTL    = 10 * time.Second // many times as long as a waiting request takes to look again

	maxAnswerBytes   = 256 << 10 // compressed, as Redis holds it
	maxUnpackedBytes = 4 << 20   // every viewer unpacks it, and 8 at once fit in 512 MiB
	maxAnswers       = 200
	maxListed        = 200

	// indexSlack keeps an answer in its project's index a little longer than in Redis, so
	// that two servers' clocks can't hide an answer from Erase.
	indexSlack = time.Hour

	// callTimeout bounds each call: past it a request is better off running its query.
	callTimeout = time.Second
)

// RenewEvery is how often a run renews its lock.
const RenewEvery = lockTTL / 3

// Store is the tile cache in Redis.
type Store struct {
	redis *redis.Client
}

func NewStore(client *redis.Client) *Store {
	// A context's deadline doesn't stop go-redis reading from a server that went silent.
	return &Store{redis: client.WithTimeout(callTimeout)}
}

func (q Question) key(kind string) string {
	return "tile:" + kind + ":" + q.projectID + ":" + q.ID()
}

func projectKey(kind, projectID string) string { return "tile:" + kind + ":" + projectID }

// The personal answers in a project's index carry a mark, so Erase finds them by name.
const (
	personalMark = "p:"
	totalsMark   = "t:"
)

func (q Question) indexMember() string {
	if q.personal {
		return personalMark + q.ID()
	}
	return totalsMark + q.ID()
}

// answerKeyOf is the key of the answer an index member names.
func answerKeyOf(projectID, member string) string {
	return "tile:answer:" + projectID + ":" + member[len(personalMark):]
}

// exec runs a pipeline and returns the first real error in it. A missing key is none, and that a
// transaction was aborted says nothing about why.
func exec(ctx context.Context, pipe redis.Pipeliner) error {
	cmds, err := pipe.Exec(ctx)
	for _, cmd := range cmds {
		if err := cmd.Err(); err != nil && !errors.Is(err, redis.Nil) && !redis.IsExecAbortError(err) {
			return err
		}
	}
	if errors.Is(err, redis.Nil) {
		return nil
	}
	return err
}

// Run is one run of a question, by whoever holds its lock.
type Run struct {
	id    string
	Start time.Time
}

func (r Run) IsZero() bool { return r.id == "" }

func (r Run) String() string { return r.id + " " + strconv.FormatInt(r.Start.UnixMilli(), 10) }

func parseRun(s string) Run {
	id, start, _ := strings.Cut(s, " ")
	return Run{id: id, Start: millis(start)}
}

// State is what Redis holds on a question.
type State struct {
	Answer *insightsv1.QueryResponse // nil when none is stored
	Listed bool                      // on the cron's list
	Run    Run                       // the run going on now; zero when there is none
	Gen    string                    // the project's last erasure, for Put; empty without one in a day
}

// Look reads q's state. A time in viewed records that someone asked q then, which keeps a
// listed question on the list; the zero time records nothing.
func (s *Store) Look(ctx context.Context, q Question, viewed time.Time) (State, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	// The lock before the answer: a run stores its answer before it lets go, so a free lock
	// means the answer read after it is the latest. In a transaction, since Dragonfly can run
	// a plain pipeline in another order.
	pipe := s.redis.TxPipeline()
	lock := pipe.Get(ctx, q.key("lock"))
	body := pipe.HGet(ctx, q.key("answer"), "body")
	gen := pipe.Get(ctx, projectKey("gen", q.projectID))
	var listed *redis.FloatSliceCmd
	if q.Warmable() {
		list := projectKey("warm", q.projectID)
		listed = pipe.ZMScore(ctx, list, q.listMembers()...)
		if !viewed.IsZero() {
			pipe.ZAddXX(ctx, list, q.scored(viewed)...)
			pipe.PExpire(ctx, list, listTTL)
		}
	}
	if err := exec(ctx, pipe); err != nil {
		return State{}, fmt.Errorf("look up a stored answer: %w", err)
	}

	st := State{Answer: decode(ctx, q, body.Val()), Run: parseRun(lock.Val()), Gen: gen.Val()}
	if listed != nil {
		st.Listed = slices.ContainsFunc(listed.Val(), func(score float64) bool { return score > 0 })
	}
	return st, nil
}

// encode is answer as Redis holds it: the same bytes each time, so TooBig measures what Put stores.
func encode(answer *insightsv1.QueryResponse) ([]byte, error) {
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(answer)
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	w := gzip.NewWriter(&body)
	if _, err := w.Write(raw); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return body.Bytes(), nil
}

// decode reads a stored answer, or nil when there is none. One that won't decode counts as
// none: the next run replaces it.
func decode(ctx context.Context, q Question, body string) *insightsv1.QueryResponse {
	if body == "" {
		return nil
	}
	resp := &insightsv1.QueryResponse{}
	raw, err := unpack(body)
	if err == nil {
		err = proto.Unmarshal(raw, resp)
	}
	if err != nil {
		slog.WarnContext(ctx, "a stored answer doesn't decode", slogx.Error(err),
			slog.String("project_id", q.projectID), slog.String("question", q.ID()))
		return nil
	}
	return resp
}

func unpack(body string) ([]byte, error) {
	r, err := gzip.NewReader(strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// Lock takes q's lock for a run that started at start. It returns that run and true, or else
// the run that holds the lock, which is zero if it let go just now.
func (s *Store) Lock(ctx context.Context, q Question, start time.Time) (Run, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	run := Run{id: xid.New().String(), Start: start}
	key := q.key("lock")
	ok, err := s.redis.SetNX(ctx, key, run.String(), lockTTL).Result()
	if err != nil {
		return Run{}, false, fmt.Errorf("lock a question: %w", err)
	}
	if ok {
		return run, true, nil
	}
	holder, err := s.redis.Get(ctx, key).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return Run{}, false, fmt.Errorf("read who holds a question's lock: %w", err)
	}
	// go-redis sends a command again when its answer is lost, and the first one may have
	// taken the lock.
	if holder == run.String() {
		return run, true, nil
	}
	return parseRun(holder), false, nil
}

var renewScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
return redis.call('PEXPIRE', KEYS[1], ARGV[2])
`)

// Renew keeps run's lock for another 30 seconds, unless it has lost it.
func (s *Store) Renew(ctx context.Context, q Question, run Run) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if err := renewScript.Run(ctx, s.redis, []string{q.key("lock")}, run.String(), lockTTL.Milliseconds()).Err(); err != nil {
		return fmt.Errorf("renew a question's lock: %w", err)
	}
	return nil
}

// End is how a run ended that stored no answer, for those waiting on it.
type End string

const (
	EndFailed        End = "failed"          // its query failed
	EndTooSlow       End = "too-slow"        // its query hit its time limit
	EndTooMuchMemory End = "too-much-memory" // its query hit its memory limit
	EndNotStored     End = "not-stored"      // it has an answer, which isn't kept
)

// KEYS: the lock, how the run ended. ARGV: the run, its end or nothing, the end's lifetime in
// ms.
var unlockScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('DEL', KEYS[1])
if ARGV[2] ~= '' then redis.call('SET', KEYS[2], ARGV[2], 'PX', ARGV[3]) end
return 1
`)

// Unlock lets go of run's lock, unless it has lost it. Without an end, those waiting look for
// the run's answer, and one of them runs q again when there is none.
func (s *Store) Unlock(ctx context.Context, q Question, run Run, end End) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	record := ""
	if end != "" {
		record = run.id + " " + string(end)
	}
	if err := unlockScript.Run(ctx, s.redis, []string{q.key("lock"), q.key("end")},
		run.String(), record, endTTL.Milliseconds()).Err(); err != nil {
		return fmt.Errorf("unlock a question: %w", err)
	}
	return nil
}

// Progress is what has come of a run that someone waits on. When all of it is zero, one of those
// waiting has to run q: the run was cut off or got no turn, its server died, its answer lacks
// names, or it was the cron's and failed.
type Progress struct {
	Answer *insightsv1.QueryResponse // the run's answer, or a later one
	End    End                       // how the run ended without one
	Run    Run                       // the run going on now, which may be a later one
}

// Follow reads what has come of run.
func (s *Store) Follow(ctx context.Context, q Question, run Run) (Progress, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	pipe := s.redis.TxPipeline()
	lock := pipe.Get(ctx, q.key("lock")) // first, as in Look
	end := pipe.Get(ctx, q.key("end"))
	at := pipe.HGet(ctx, q.key("answer"), "at")
	if err := exec(ctx, pipe); err != nil {
		return Progress{}, fmt.Errorf("follow a run: %w", err)
	}

	p := Progress{Run: parseRun(lock.Val())}
	if made, err := at.Int64(); err == nil && made >= run.Start.UnixMilli() {
		body, err := s.redis.HGet(ctx, q.key("answer"), "body").Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return Progress{}, fmt.Errorf("read a run's answer: %w", err)
		}
		p.Answer = decode(ctx, q, body)
	}
	if id, ended, _ := strings.Cut(end.Val(), " "); id == run.id {
		p.End = End(ended)
	}
	return p, nil
}

// KEYS: the answer, the project's index of answers, its last erasure. ARGV: that erasure as
// read before the run, when the run started, the answer, its lifetime, whether one it replaces
// passes on its own and its place, its index member and place, the lowest place the index keeps,
// the index's lifetime, the lowest place that counts towards the limit, the limit. Times are in
// ms. It returns whether the answer, or a later one, is stored, then the index members over the
// limit, lowest first.
var putScript = redis.NewScript(`
if (redis.call('GET', KEYS[3]) or '') ~= ARGV[1] then return {0} end
local stored = redis.call('HGET', KEYS[1], 'at')
if stored and tonumber(stored) > tonumber(ARGV[2]) then return {1} end
redis.call('HSET', KEYS[1], 'at', ARGV[2], 'body', ARGV[3])
if stored and ARGV[5] == '1' then return {1} end
redis.call('PEXPIRE', KEYS[1], ARGV[4])
redis.call('ZADD', KEYS[2], ARGV[7], ARGV[6])
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', '(' .. ARGV[8])
redis.call('PEXPIRE', KEYS[2], ARGV[9])
local over = redis.call('ZCOUNT', KEYS[2], ARGV[10], '+inf') - tonumber(ARGV[11])
if over <= 0 then return {1} end
return {1, unpack(redis.call('ZRANGEBYSCORE', KEYS[2], ARGV[10], '+inf', 'LIMIT', 0, over))}
`)

// Put stores answer, whose computed_at is when its run started, until a day after that. It
// reports whether it, or a later answer, is stored. gen is the State's from before the run: an
// erasure since then may have deleted events the run still read.
//
// A fast answer lasts as long as the stored one it replaces would have. So a tile that became fast
// is live again within a day, and shows no older numbers until then. Without one to replace, it
// lasts only until those who wait for its run have it, and pushes no good answer out.
func (s *Store) Put(ctx context.Context, q Question, gen string, answer *insightsv1.QueryResponse, fast bool, now time.Time) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	body, err := encode(answer)
	if err != nil {
		return false, fmt.Errorf("encode an answer: %w", err)
	}
	made := answer.GetComputedAt().AsTime()
	lifetime, most := max(time.Millisecond, answerTTL-now.Sub(made)), maxAnswers
	// counted is the lowest place that counts towards the limit. Answers kept for 10 seconds are
	// below it, or in a full index the next one good for a day would push them out before they are
	// read. The rest of the minute is for servers whose clocks differ.
	counted := now.Add(time.Minute - answerTTL).UnixMilli()
	if fast {
		lifetime, counted, most = endTTL, 0, 2*maxAnswers // all count, which leaves short ones 200 places
	}
	// The index holds an answer at a day before it expires. For one good for a day, that is when
	// its run started.
	place := now.Add(lifetime - answerTTL)
	res, err := putScript.Run(ctx, s.redis,
		[]string{q.key("answer"), projectKey("answers", q.projectID), projectKey("gen", q.projectID)},
		gen, made.UnixMilli(), body, lifetime.Milliseconds(), fast, q.indexMember(), place.UnixMilli(),
		now.Add(-answerTTL-indexSlack).UnixMilli(), (answerTTL + indexSlack).Milliseconds(), counted, most).Slice()
	if err != nil {
		return false, fmt.Errorf("store an answer: %w", err)
	}
	stored := res[0].(int64) == 1
	if over := res[1:]; len(over) > 0 {
		members := make([]string, len(over))
		for i, m := range over {
			members[i] = m.(string)
		}
		if err := s.deleteAnswers(ctx, q.projectID, members); err != nil {
			return stored, fmt.Errorf("delete a project's oldest answers: %w", err)
		}
	}
	return stored, nil
}

// TooBig reports whether answer is over the most an answer may take up.
func TooBig(answer *insightsv1.QueryResponse) bool {
	switch size := proto.Size(answer); {
	case size <= maxAnswerBytes:
		return false
	case size > maxUnpackedBytes:
		return true
	}
	body, err := encode(answer)
	return err == nil && len(body) > maxAnswerBytes
}

// deleteAnswers deletes the answers members name along with their places in the index: an
// answer left out of the index would be one Erase can't find.
func (s *Store) deleteAnswers(ctx context.Context, projectID string, members []string) error {
	keys := make([]string, len(members))
	for i, m := range members {
		keys[i] = answerKeyOf(projectID, m)
	}
	pipe := s.redis.TxPipeline()
	pipe.Del(ctx, keys...)
	pipe.ZRem(ctx, projectKey("answers", projectID), members)
	return exec(ctx, pipe)
}

// Drop makes q live again: it deletes q's answer and takes q off the cron's list.
func (s *Store) Drop(ctx context.Context, q Question) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if err := s.deleteAnswers(ctx, q.projectID, []string{q.indexMember()}); err != nil {
		return fmt.Errorf("delete an answer: %w", err)
	}
	return s.Remove(ctx, q.projectID, q.entries()...)
}

// Erase deletes the project's answers that can hold a person's data, and stops every run that
// started before it from storing one. Answers that hold only totals stay.
func (s *Store) Erase(ctx context.Context, projectID string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	// Before the answers are listed, so that a run ending meanwhile can't add one unseen. It is
	// an id and not a count, which would start again at 1 when the last one expires.
	if err := s.redis.Set(ctx, projectKey("gen", projectID), xid.New().String(), answerTTL).Err(); err != nil {
		return fmt.Errorf("mark a project's erasure: %w", err)
	}
	members, err := s.redis.ZRange(ctx, projectKey("answers", projectID), 0, -1).Result()
	if err != nil {
		return fmt.Errorf("list a project's answers: %w", err)
	}
	members = slices.DeleteFunc(members, func(m string) bool { return !strings.HasPrefix(m, personalMark) })
	if len(members) == 0 {
		return nil
	}
	if err := s.deleteAnswers(ctx, projectID, members); err != nil {
		return fmt.Errorf("delete a project's answers: %w", err)
	}
	return nil
}
