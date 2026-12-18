package tilecache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

func (q Question) listMembers() []string {
	out := make([]string, len(q.ranges))
	for i, e := range q.entries() {
		out[i] = e.member()
	}
	return out
}

// scored are q's list members, last viewed at viewed.
func (q Question) scored(viewed time.Time) []redis.Z {
	out := make([]redis.Z, len(q.ranges))
	for i, m := range q.listMembers() {
		out[i] = redis.Z{Score: float64(viewed.UnixMilli()), Member: m}
	}
	return out
}

// Add puts q on the cron's list, as last viewed at viewed. A question already there keeps its
// time, since Look has recorded each view of it. One the cron can't keep warm isn't added.
func (s *Store) Add(ctx context.Context, q Question, viewed time.Time) error {
	if !q.Warmable() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	list := projectKey("warm", q.projectID)
	pipe := s.redis.TxPipeline()
	pipe.ZAddNX(ctx, list, q.scored(viewed)...)
	pipe.ZRemRangeByRank(ctx, list, 0, -maxListed-1)
	pipe.PExpire(ctx, list, listTTL)
	if err := exec(ctx, pipe); err != nil {
		return fmt.Errorf("put a question on the cron's list: %w", err)
	}
	return nil
}

// Remove takes entries off the project's list.
func (s *Store) Remove(ctx context.Context, projectID string, entries ...Entry) error {
	if len(entries) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	members := make([]any, len(entries))
	for i, e := range entries {
		members[i] = e.member()
	}
	if err := s.redis.ZRem(ctx, projectKey("warm", projectID), members...).Err(); err != nil {
		return fmt.Errorf("take questions off the cron's list: %w", err)
	}
	return nil
}

// List returns the cron's list of each of the projects that has one, most recently viewed
// first, with what nobody has viewed for 14 days taken off.
func (s *Store) List(ctx context.Context, projectIDs []string, now time.Time) (map[string][]Entry, error) {
	out := map[string][]Entry{}
	for ids := range slices.Chunk(projectIDs, 500) {
		if err := s.list(ctx, ids, now, out); err != nil {
			return nil, fmt.Errorf("read the cron's list: %w", err)
		}
	}
	return out, nil
}

func (s *Store) list(ctx context.Context, projectIDs []string, now time.Time, out map[string][]Entry) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	expired := "(" + strconv.FormatInt(now.Add(-listTTL).UnixMilli(), 10)
	pipe := s.redis.Pipeline()
	lists := make([]*redis.ZSliceCmd, len(projectIDs))
	for i, id := range projectIDs {
		pipe.ZRemRangeByScore(ctx, projectKey("warm", id), "-inf", expired)
		lists[i] = pipe.ZRevRangeWithScores(ctx, projectKey("warm", id), 0, -1)
	}
	if err := exec(ctx, pipe); err != nil {
		return err
	}
	for i, id := range projectIDs {
		for _, z := range lists[i].Val() {
			if e, ok := parseEntry(z.Member.(string), time.UnixMilli(int64(z.Score)).UTC()); ok {
				out[id] = append(out[id], e)
			}
		}
	}
	return nil
}

// Seen is what the cron has to know of a question to say whether it is due.
type Seen struct {
	Made      time.Time // when the run that made its stored answer started; zero without one
	LeftUntil time.Time // the cron leaves the question to viewers until then
}

// Seen reads each of questions.
func (s *Store) Seen(ctx context.Context, questions []Question) ([]Seen, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	pipe := s.redis.Pipeline()
	made := make([]*redis.StringCmd, len(questions))
	left := make([]*redis.StringCmd, len(questions))
	for i, q := range questions {
		made[i] = pipe.HGet(ctx, q.key("answer"), "at")
		left[i] = pipe.Get(ctx, q.key("failed"))
	}
	if err := exec(ctx, pipe); err != nil {
		return nil, fmt.Errorf("read how old answers are: %w", err)
	}
	out := make([]Seen, len(questions))
	for i := range questions {
		out[i] = Seen{Made: millis(made[i].Val()), LeftUntil: millis(left[i].Val())}
	}
	return out, nil
}

// millis reads a time held in milliseconds, or the zero time when s is none.
func millis(s string) time.Time {
	ms, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// Leave leaves q to viewers until until: the cron couldn't run it.
func (s *Store) Leave(ctx context.Context, q Question, until, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if err := s.redis.Set(ctx, q.key("failed"), until.UnixMilli(), until.Sub(now)).Err(); err != nil {
		return fmt.Errorf("leave a question to viewers: %w", err)
	}
	return nil
}

// restKey holds the project the cron served last and when the rest after it is over.
const restKey = "tile:rest"

// Rest records that the cron ran a question of projectID's, and rests until until.
func (s *Store) Rest(ctx context.Context, projectID string, until time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	value := projectID + " " + strconv.FormatInt(until.UnixMilli(), 10)
	if err := s.redis.Set(ctx, restKey, value, answerTTL).Err(); err != nil {
		return fmt.Errorf("record the cron's rest: %w", err)
	}
	return nil
}

// Resting returns the project the cron served last, and when the rest after it is over. Both
// are zero when it hasn't run anything for a day.
func (s *Store) Resting(ctx context.Context) (projectID string, until time.Time, err error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	value, err := s.redis.Get(ctx, restKey).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return "", time.Time{}, fmt.Errorf("read the cron's rest: %w", err)
	}
	projectID, ms, _ := strings.Cut(value, " ")
	return projectID, millis(ms), nil
}
