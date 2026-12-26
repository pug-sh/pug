package tilecache

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func newStore(t *testing.T) (*Store, *redis.Client) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	client := testutil.SetupRedis(t).Client
	return NewStore(client), client
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// answer is one by a run that started at made. n tells it from others.
func answer(made time.Time, n float64) *insightsv1.QueryResponse {
	return insightsv1.QueryResponse_builder{
		Segmentation: insightsv1.SegmentationResult_builder{Total: proto.Float64(n)}.Build(),
		ComputedAt:   timestamppb.New(made),
	}.Build()
}

func put(t *testing.T, s *Store, q Question, gen string, a *insightsv1.QueryResponse, fast, want bool) {
	t.Helper()
	stored, err := s.Put(t.Context(), q, gen, a, fast, now)
	must(t, err)
	if stored != want {
		t.Fatalf("Put = %t, want %t", stored, want)
	}
}

func look(t *testing.T, s *Store, q Question) State {
	t.Helper()
	st, err := s.Look(t.Context(), q, time.Time{})
	must(t, err)
	return st
}

func wantAnswer(t *testing.T, s *Store, q Question, want *insightsv1.QueryResponse) {
	t.Helper()
	if got := look(t, s, q).Answer; !proto.Equal(got, want) {
		t.Fatalf("stored answer = %v, want %v", got, want)
	}
}

func TestPut(t *testing.T) {
	s, client := newStore(t)
	q := question(t, trends("view"))
	lives := func() time.Duration {
		t.Helper()
		ttl, err := client.PTTL(t.Context(), q.key("answer")).Result()
		must(t, err)
		return ttl.Round(time.Minute)
	}

	fast := answer(now.Add(-time.Hour), 1)
	put(t, s, q, "", fast, true, true)
	wantAnswer(t, s, q, fast)
	if ttl := client.PTTL(t.Context(), q.key("answer")).Val(); ttl <= 0 || ttl > endTTL {
		t.Errorf("a fast answer lives %s, want the %s those waiting for it need", ttl, endTTL)
	}

	slow := answer(now.Add(-time.Hour), 2)
	put(t, s, q, "", slow, false, true)
	wantAnswer(t, s, q, slow)
	if got := lives(); got != 23*time.Hour {
		t.Errorf("an answer an hour old lives %s, want 23h", got)
	}

	if index := client.PTTL(t.Context(), projectKey("answers", "proj")).Val(); index < lives() {
		t.Errorf("the index lives %s, less than the answer, so Erase would miss it", index)
	}

	// A later run stores its answer first. The earlier one's is as good as stored.
	put(t, s, q, "", answer(now.Add(-2*time.Hour), 3), false, true)
	wantAnswer(t, s, q, slow)

	fast = answer(now, 4)
	put(t, s, q, "", fast, true, true)
	wantAnswer(t, s, q, fast)
	if got := lives(); got != 23*time.Hour {
		t.Errorf("after a fast run the answer lives %s, want the 23h it had", got)
	}

	if other, ok := NewQuestion("other", trends("view"), now); !ok || look(t, s, other).Answer != nil {
		t.Error("another project sees the answer")
	}
}

func textAnswer(text string) *insightsv1.QueryResponse {
	return insightsv1.QueryResponse_builder{
		TopK:       insightsv1.TopKResult_builder{Rows: []*insightsv1.TopKRow{insightsv1.TopKRow_builder{DimensionValue: proto.String(text)}.Build()}}.Build(),
		ComputedAt: timestamppb.New(now),
	}.Build()
}

func TestAnswersAreStoredCompressed(t *testing.T) {
	s, client := newStore(t)
	q := question(t, trends("view"))
	big := textAnswer(strings.Repeat("x", 4*maxAnswerBytes))
	put(t, s, q, "", big, false, true)
	if got := look(t, s, q).Answer; !proto.Equal(got, big) {
		t.Errorf("read back an answer of %d bytes, want the one of %d", proto.Size(got), proto.Size(big))
	}
	if n := client.HStrLen(t.Context(), q.key("answer"), "body").Val(); n == 0 || n > maxAnswerBytes {
		t.Errorf("Redis holds %d bytes of it, want at most %d", n, maxAnswerBytes)
	}

	// One that can't be read counts as none.
	must(t, client.HSet(t.Context(), q.key("answer"), "body", "not compressed").Err())
	wantAnswer(t, s, q, nil)
}

func TestTooBig(t *testing.T) {
	random := make([]byte, 300<<10)
	_, _ = rand.Read(random)
	for name, c := range map[string]struct {
		text string
		want bool
	}{
		"compresses well":           {strings.Repeat("x", 4*maxAnswerBytes), false},
		"compresses badly":          {base64.StdEncoding.EncodeToString(random), true},
		"too much memory to unpack": {strings.Repeat("x", maxUnpackedBytes), true},
	} {
		if got := TooBig(textAnswer(c.text)); got != c.want {
			t.Errorf("%s: TooBig = %t, want %t", name, got, c.want)
		}
	}
}

func TestAProjectKeepsItsLatest200Answers(t *testing.T) {
	s, client := newStore(t)
	var questions []Question
	for i := range maxAnswers + 2 {
		q := question(t, trends(fmt.Sprintf("kind-%d", i)))
		questions = append(questions, q)
		put(t, s, q, "", answer(now.Add(time.Duration(i-500)*time.Second), 1), false, true)
	}
	for i, q := range questions {
		if got := look(t, s, q).Answer != nil; got != (i >= 2) {
			t.Errorf("answer %d of %d stored = %t", i+1, len(questions), got)
		}
	}
	if n, err := client.ZCard(t.Context(), projectKey("answers", "proj")).Result(); err != nil || n != maxAnswers {
		t.Errorf("the index holds %d, %v; want %d", n, err, maxAnswers)
	}

	// The index forgets an answer some time after Redis does.
	_, err := s.Put(t.Context(), questions[0], "", answer(now.Add(26*time.Hour), 1), false, now.Add(26*time.Hour))
	must(t, err)
	if n, err := client.ZCard(t.Context(), projectKey("answers", "proj")).Result(); err != nil || n != 1 {
		t.Errorf("a day later the index holds %d, %v; want 1", n, err)
	}
}

// Answers kept only for those waiting for a run push out neither the good ones nor each other, and
// a good one pushes none of them out.
func TestShortAnswersPushNoOtherOut(t *testing.T) {
	s, _ := newStore(t)
	store := func(kind string, made time.Time, fast bool) Question {
		t.Helper()
		q := question(t, trends(kind))
		put(t, s, q, "", answer(made, 1), fast, true)
		return q
	}
	left := func(questions []Question) (n int) {
		t.Helper()
		for _, q := range questions {
			if look(t, s, q).Answer != nil {
				n++
			}
		}
		return n
	}
	var good, short []Question
	for i := range maxAnswers { // the first has a minute left, the next two
		good = append(good, store(fmt.Sprintf("good-%d", i), now.Add(time.Duration(i+1)*time.Minute-answerTTL), false))
	}
	for i := range 20 {
		short = append(short, store(fmt.Sprintf("short-%d", i), now, true))
	}
	if g, n := left(good), left(short); g != maxAnswers || n != 20 {
		t.Errorf("%d of %d good answers are left and %d of 20 short ones, want all", g, maxAnswers, n)
	}

	// Newer numbers change nothing about how long each has left, so the next to go is the one with a
	// minute left. The server that stores one more has a clock half a minute behind.
	for i := range good {
		store(fmt.Sprintf("good-%d", i), now, true)
	}
	_, err := s.Put(t.Context(), question(t, trends("new")), "", answer(now, 1), false, now.Add(-30*time.Second))
	must(t, err)
	if first, g, n := left(good[:1]), left(good[1:]), left(short); first != 0 || g != maxAnswers-1 || n != 20 {
		t.Errorf("after one more, %d of the oldest is left, %d of the other %d and %d of 20 short ones; want 0 and all", first, g, maxAnswers-1, n)
	}

	// Short ones have as many places as good ones.
	for i := len(short); i <= maxAnswers; i++ {
		short = append(short, store(fmt.Sprintf("short-%d", i), now, true))
	}
	if g, n := left(good[1:]), left(short); g != maxAnswers-1 || n != maxAnswers {
		t.Errorf("%d of %d good answers are left and %d of %d short ones, want all and %d", g, maxAnswers-1, n, len(short), maxAnswers)
	}
}

func TestErase(t *testing.T) {
	s, client := newStore(t)
	byEmail := func(kind string) Question {
		req := trends(kind)
		req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("email")}.Build()})
		return question(t, req)
	}
	personal, another, totals := byEmail("view"), byEmail("buy"), question(t, trends("view"))
	put(t, s, personal, "", answer(now, 1), false, true)
	put(t, s, another, "", answer(now, 1), true, true)
	put(t, s, totals, "", answer(now, 2), false, true)

	started := look(t, s, personal).Gen
	must(t, s.Erase(t.Context(), "proj"))
	if mark := client.PTTL(t.Context(), projectKey("gen", "proj")).Val(); mark < time.Hour {
		t.Errorf("the erasure's mark lives %s, which a run that started before it can outlast", mark)
	}
	wantAnswer(t, s, personal, nil)
	wantAnswer(t, s, another, nil)
	wantAnswer(t, s, totals, answer(now, 2))

	put(t, s, personal, started, answer(now, 3), false, false)
	put(t, s, another, started, answer(now, 3), true, false)
	wantAnswer(t, s, personal, nil)
	wantAnswer(t, s, another, nil)

	gen := look(t, s, personal).Gen
	put(t, s, personal, gen, answer(now, 4), false, true)
	wantAnswer(t, s, personal, answer(now, 4))

	// Erasing again deletes what was stored since, and never repeats an erasure's mark.
	must(t, s.Erase(t.Context(), "proj"))
	wantAnswer(t, s, personal, nil)
	if again := look(t, s, personal).Gen; again == gen || again == "" {
		t.Errorf("the second erasure's mark = %q, the first's = %q", again, gen)
	}
}

func TestOneRunHoldsTheLock(t *testing.T) {
	s, client := newStore(t)
	ctx := t.Context()
	q := question(t, trends("view"))

	run, held, err := s.Lock(ctx, q, now)
	must(t, err)
	if !held || !run.Start.Equal(now) {
		t.Fatalf("Lock = %v, %t", run, held)
	}
	if ttl := client.PTTL(ctx, q.key("lock")).Val(); ttl <= 0 || ttl > lockTTL {
		t.Errorf("the lock lives %s, want it to end by itself after %s", ttl, lockTTL)
	}
	other, held, err := s.Lock(ctx, q, now.Add(time.Second))
	must(t, err)
	if held || other != run {
		t.Fatalf("a second Lock = %v, %t; want the first run", other, held)
	}
	if got := look(t, s, q).Run; got != run {
		t.Fatalf("Look sees run %v, want %v", got, run)
	}

	must(t, client.PExpire(ctx, q.key("lock"), time.Second).Err())
	must(t, s.Renew(ctx, q, Run{id: "someone else", Start: now}))
	if ttl := client.PTTL(ctx, q.key("lock")).Val(); ttl > time.Second {
		t.Errorf("someone else renewed the lock for %s", ttl)
	}
	must(t, s.Renew(ctx, q, run))
	if ttl := client.PTTL(ctx, q.key("lock")).Val(); ttl < lockTTL-time.Second {
		t.Errorf("the renewed lock lives %s, want %s", ttl, lockTTL)
	}

	must(t, s.Unlock(ctx, q, Run{id: "someone else", Start: now}, ""))
	if look(t, s, q).Run.IsZero() {
		t.Error("someone else let go of the lock")
	}
	must(t, s.Unlock(ctx, q, run, ""))
	if got := look(t, s, q).Run; !got.IsZero() {
		t.Errorf("the lock is still held by %v", got)
	}
}

func TestFollow(t *testing.T) {
	s, _ := newStore(t)
	ctx := t.Context()
	q := question(t, trends("view"))
	follow := func(run Run) Progress {
		t.Helper()
		p, err := s.Follow(ctx, q, run)
		must(t, err)
		return p
	}
	start := func(at time.Time) Run {
		t.Helper()
		run, held, err := s.Lock(ctx, q, at)
		must(t, err)
		if !held {
			t.Fatal("the lock is taken")
		}
		return run
	}

	old := answer(now.Add(-time.Hour), 1)
	put(t, s, q, "", old, false, true)
	run := start(now)
	if p := follow(run); !reflect.DeepEqual(p, Progress{Run: run}) {
		t.Errorf("while it runs: %+v", p)
	}
	must(t, s.Unlock(ctx, q, run, ""))
	if p := follow(run); !reflect.DeepEqual(p, Progress{}) {
		t.Errorf("cut off: %+v", p)
	}

	run = start(now)
	must(t, s.Unlock(ctx, q, run, EndFailed))
	if p := follow(run); !reflect.DeepEqual(p, Progress{End: EndFailed}) {
		t.Errorf("failed: %+v", p)
	}

	// The end is of that run only.
	run = start(now)
	if p := follow(run); !reflect.DeepEqual(p, Progress{Run: run}) {
		t.Errorf("the next run: %+v", p)
	}
	made := answer(now, 2)
	put(t, s, q, "", made, false, true)
	must(t, s.Unlock(ctx, q, run, ""))
	if p := follow(run); !proto.Equal(p.Answer, made) || p.End != "" || !p.Run.IsZero() {
		t.Errorf("stored: %+v", p)
	}
}

func list(t *testing.T, s *Store, at time.Time, projects ...string) map[string][]Entry {
	t.Helper()
	out, err := s.List(t.Context(), projects, at)
	must(t, err)
	return out
}

func TestTheCronsList(t *testing.T) {
	s, _ := newStore(t)
	ctx := t.Context()
	q := question(t, trends("view"))
	entry := func(viewed time.Time) map[string][]Entry {
		return map[string][]Entry{"proj": {{Hash: q.hash, Granularity: day, Range: Range{Days: 30}, Viewed: viewed}}}
	}

	// Looking at a question that isn't on the list doesn't put it there.
	st, err := s.Look(ctx, q, now)
	must(t, err)
	if got := list(t, s, now, "proj", "other"); st.Listed || len(got) != 0 {
		t.Fatalf("listed = %t, list = %v", st.Listed, got)
	}

	must(t, s.Add(ctx, q, now))
	if got := list(t, s, now, "proj", "other"); !look(t, s, q).Listed || !reflect.DeepEqual(got, entry(now)) {
		t.Fatalf("list = %v, want %v", got, entry(now))
	}

	// From then on each look is a view.
	viewed := now.Add(time.Hour)
	_, err = s.Look(ctx, q, viewed)
	must(t, err)
	must(t, s.Add(ctx, q, now))
	if got := list(t, s, viewed.Add(listTTL), "proj"); !reflect.DeepEqual(got, entry(viewed)) {
		t.Fatalf("after 14 days the list = %v, want %v", got, entry(viewed))
	}
	if got := list(t, s, viewed.Add(listTTL+time.Millisecond), "proj"); len(got) != 0 {
		t.Fatalf("after more than 14 days the list = %v", got)
	}

	fixed := trends("view")
	fixed.SetTimeRange(timeRange(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), now))
	must(t, s.Add(ctx, question(t, fixed), now))
	if got := list(t, s, now, "proj"); len(got) != 0 {
		t.Fatalf("a window the cron can't keep warm is on the list: %v", got)
	}
}

func TestTheListKeepsTheLatest200(t *testing.T) {
	s, _ := newStore(t)
	for i := range maxListed + 1 {
		must(t, s.Add(t.Context(), question(t, trends(fmt.Sprintf("kind-%d", i))), now.Add(time.Duration(i)*time.Second)))
	}
	got := list(t, s, now, "proj")["proj"]
	if len(got) != maxListed || !got[0].Viewed.Equal(now.Add(maxListed*time.Second)) || !got[maxListed-1].Viewed.Equal(now.Add(time.Second)) {
		t.Errorf("%d listed, viewed from %s to %s", len(got), got[len(got)-1].Viewed, got[0].Viewed)
	}

	must(t, s.Remove(t.Context(), "proj", got[1:]...))
	must(t, s.Remove(t.Context(), "proj"))
	if left := list(t, s, now, "proj")["proj"]; !slices.Equal(left, got[:1]) {
		t.Errorf("left = %v, want %v", left, got[:1])
	}
}

func TestDrop(t *testing.T) {
	s, _ := newStore(t)
	q := question(t, trends("view"))
	put(t, s, q, "", answer(now, 1), false, true)
	must(t, s.Add(t.Context(), q, now))
	must(t, s.Drop(t.Context(), q))
	if st := look(t, s, q); st.Answer != nil || st.Listed {
		t.Errorf("state = %+v", st)
	}
}

func TestSeen(t *testing.T) {
	s, _ := newStore(t)
	ctx := t.Context()
	stored, left, unknown := question(t, trends("stored")), question(t, trends("left")), question(t, trends("unknown"))
	put(t, s, stored, "", answer(now.Add(-time.Hour), 1), false, true)
	must(t, s.Leave(ctx, left, now.Add(time.Hour), now))

	got, err := s.Seen(ctx, []Question{stored, left, unknown})
	must(t, err)
	if want := []Seen{{Made: now.Add(-time.Hour)}, {LeftUntil: now.Add(time.Hour)}, {}}; !reflect.DeepEqual(got, want) {
		t.Errorf("Seen = %v, want %v", got, want)
	}
}

func TestRest(t *testing.T) {
	s, _ := newStore(t)
	project, until, err := s.Resting(t.Context())
	if err != nil || project != "" || !until.IsZero() {
		t.Fatalf("Resting = %q, %s, %v", project, until, err)
	}
	must(t, s.Rest(t.Context(), "proj", now))
	if project, until, err = s.Resting(t.Context()); err != nil || project != "proj" || !until.Equal(now) {
		t.Fatalf("Resting = %q, %s, %v", project, until, err)
	}
}

func TestExecSaysWhyRedisRefused(t *testing.T) {
	_, client := newStore(t)
	pipe := client.TxPipeline()
	pipe.Get(t.Context(), "missing")
	pipe.Do(t.Context(), "get")
	if err := exec(t.Context(), pipe); err == nil || !strings.Contains(err.Error(), "wrong number of arguments") {
		t.Errorf("exec = %v, want the reason and not only that the transaction was aborted", err)
	}
}

// A Redis that takes a call and never answers holds a request up for about a second.
func TestASilentRedis(t *testing.T) {
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = l.Close() })
	client := redis.NewClient(&redis.Options{Addr: l.Addr().String()})
	t.Cleanup(func() { _ = client.Close() })

	start := time.Now()
	if _, err := NewStore(client).Look(context.Background(), question(t, trends("view")), now); err == nil {
		t.Fatal("Look answered")
	}
	if took := time.Since(start); took > 3*callTimeout {
		t.Errorf("Look gave up after %s", took)
	}
}

func TestNoFilterValueReachesRedis(t *testing.T) {
	s, client := newStore(t)
	q := question(t, trends("jo@example.com"))
	must(t, s.Add(t.Context(), q, now))
	put(t, s, q, "", answer(now, 1), false, true)
	keys, err := client.Keys(t.Context(), "*").Result()
	must(t, err)
	members, err := client.ZRange(t.Context(), projectKey("warm", "proj"), 0, -1).Result()
	must(t, err)
	if all := strings.Join(append(keys, members...), " "); len(keys) != 3 || strings.Contains(all, "example") {
		t.Errorf("Redis holds %s", all)
	}
}
