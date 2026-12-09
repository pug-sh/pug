package recordings

import (
	"context"
	"errors"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	sdkrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/recordings/v1"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// codeOf reads the code a handler answered with: an apperr is made a connect
// error by the server's interceptor, which a direct call skips.
func codeOf(err error) connect.Code {
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		return ae.Code()
	}
	return connect.CodeOf(err)
}

// uid turns a short test name into a stable UUID.
func uid(name string) string { return uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String() }

type fakeEntitlements struct {
	mu  sync.Mutex
	ent entitlement.Entitlement
}

func (f *fakeEntitlements) set(ent entitlement.Entitlement) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ent = ent
}

func (f *fakeEntitlements) GetEntitlement(context.Context, string, time.Time) (entitlement.Entitlement, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ent := f.ent
	if ent.PeriodStart.IsZero() {
		// The resolver always sets a period, whatever billing says.
		ent.PeriodStart = time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
		ent.PeriodEnd = ent.PeriodStart.AddDate(0, 1, 0)
	}
	return ent, nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	srv   *Server
	rd    *testutil.TestRedis
	store *s3store.Store
	js    jetstream.JetStream
	ents  *fakeEntitlements
	clock *clock
	start time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	rd := testutil.SetupRedis(t)
	ch := testutil.SetupClickHouse(t)
	s3 := testutil.SetupS3(t)
	tn := testutil.SetupNATS(t)
	nc, err := nats.Connect(tn.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	start := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	c := &clock{t: time.Now()}
	ents := &fakeEntitlements{ent: entitlement.Entitlement{
		PeriodStart: start.AddDate(0, 0, -1), PeriodEnd: start.AddDate(0, 1, 0),
	}}
	srv := NewServer(
		s3.Store,
		corerecordings.NewIndexPublisher(js),
		corerecordings.NewEligibility(ents, c.Now),
		corerecordings.NewLimits(rd.Client, ch.Conn, cookieless.New(rd.Client), c.Now),
	)
	srv.now = c.Now
	return &fixture{srv: srv, rd: rd, store: s3.Store, js: js, ents: ents, clock: c, start: start}
}

func project() *dbread.Project {
	return &dbread.Project{
		ID:                     "test-project",
		OrgID:                  "org1",
		RecordingEnabled:       true,
		RecordingShare:         1,
		RecordingMinDurationMs: 10000,
		RecordingMonthlyCap:    100,
		RecordingTriggers:      []byte(`{}`),
	}
}

func asProject(p *dbread.Project) context.Context {
	return authn.SetInfo(context.Background(), &rpc.Principal{AuthType: rpc.AuthTypePublicKey, Project: p})
}

func (f *fixture) upload(session, stream string, seq uint32, span time.Duration) *connect.Request[sdkrecordingsv1.UploadRecordingChunkRequest] {
	first := f.start.Add(time.Duration(seq) * 10 * time.Second)
	req := connect.NewRequest(sdkrecordingsv1.UploadRecordingChunkRequest_builder{
		SessionId:        proto.String(uid(session)),
		StreamId:         proto.String(uid(stream)),
		Seq:              proto.Int32(int32(seq)),
		DistinctId:       proto.String("user-1"),
		SessionStartTime: timestamppb.New(f.start),
		StreamStartTime:  timestamppb.New(f.start),
		FirstEventTime:   timestamppb.New(first),
		LastEventTime:    timestamppb.New(f.start.Add(span)),
		PageUrl:          proto.String("https://shop.example/"),
		Platform:         commonv1.RecordingPlatform_RECORDING_PLATFORM_WEB.Enum(),
		Trigger:          commonv1.RecordingTrigger_RECORDING_TRIGGER_SHARE.Enum(),
		Data:             []byte("gzip bytes"),
	}.Build())
	req.Header().Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	return req
}

func (f *fixture) published(t *testing.T) []*workerrecordingsv1.ChunkIndexed {
	t.Helper()
	ctx := context.Background()
	s, err := f.js.Stream(ctx, "recordings")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	c, err := s.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	batch, err := c.FetchNoWait(100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var out []*workerrecordingsv1.ChunkIndexed
	for msg := range batch.Messages() {
		var rec workerrecordingsv1.ChunkIndexed
		if err := proto.Unmarshal(msg.Data(), &rec); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		out = append(out, &rec)
	}
	return out
}

func TestUploadStoresObjectAndPublishesIndex(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

	_, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := f.store.Get(context.Background(), corerecordings.ChunkKey(f.start, "test-project", uid("s1"), uid("t1"), 0))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// stored byte for byte
	if got, want := got, []byte("gzip bytes"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	pub := f.published(t)
	if got := len(pub); got != 1 {
		t.Fatalf("len(pub) = %d, want %d", got, 1)
	}
	// 12 s reaches the 10 s minimum
	if !(pub[0].GetCounted()) {
		t.Fatalf("want true: pub[0].GetCounted()")
	}
	if pub[0].GetBot() {
		t.Fatalf("want false: pub[0].GetBot()")
	}
	if got, want := pub[0].GetOrgId(), "org1"; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := pub[0].GetSizeBytes(), int64(len("gzip bytes")); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestUploadShorterThanTheMinimumIsStoredUncounted(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

	_, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 5*time.Second))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	pub := f.published(t)
	if got := len(pub); got != 1 {
		t.Fatalf("len(pub) = %d, want %d", got, 1)
	}
	if pub[0].GetCounted() {
		t.Fatalf("want false: pub[0].GetCounted()")
	}
}

func TestGetSettingsHidesWhy(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	ctx := context.Background()

	on, err := f.srv.GetRecordingSettings(asProject(project()), connect.NewRequest(&sdkrecordingsv1.GetRecordingSettingsRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !on.Msg.GetEnabled() {
		t.Fatalf("want true: on.Msg.GetEnabled()")
	}
	if got, want := float64(on.Msg.GetShare()), float64(1.0); math.Abs(got-want) > 1e-9 {
		t.Fatalf("got %v, want %v within 1e-9", got, want)
	}
	if got, want := on.Msg.GetMinDurationMs(), int32(10000); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	off := sdkrecordingsv1.GetRecordingSettingsResponse_builder{Enabled: proto.Bool(false)}.Build()

	switchedOff := project()
	switchedOff.RecordingEnabled = false
	got, err := f.srv.GetRecordingSettings(asProject(switchedOff), connect.NewRequest(&sdkrecordingsv1.GetRecordingSettingsRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !proto.Equal(off, got.Msg) {
		t.Fatalf("switched off: %v"+": want true: proto.Equal(off, got.Msg)", got.Msg)
	}

	capped := project()
	capped.RecordingMonthlyCap = 0
	got, err = f.srv.GetRecordingSettings(asProject(capped), connect.NewRequest(&sdkrecordingsv1.GetRecordingSettingsRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !proto.Equal(off, got.Msg) {
		t.Fatalf("cap reached: %v"+": want true: proto.Equal(off, got.Msg)", got.Msg)
	}

	f.ents.set(entitlement.Entitlement{BillingEnabled: true}) // billing on, org not enabled
	f.clock.advance(time.Minute + time.Second)
	got, err = f.srv.GetRecordingSettings(asProject(project()), connect.NewRequest(&sdkrecordingsv1.GetRecordingSettingsRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !proto.Equal(off, got.Msg) {
		t.Fatalf("org not enabled: %v"+": want true: proto.Equal(off, got.Msg)", got.Msg)
	}
	_ = ctx
}

func TestCrawlerRefusedOnWebOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

	web := f.upload("s1", "t1", 0, 12*time.Second)
	web.Header().Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/131.0.0.0 Safari/537.36")
	_, err := f.srv.UploadRecordingChunk(asProject(project()), web)
	if got, want := codeOf(err), connect.CodePermissionDenied; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	app := f.upload("s2", "t1", 0, 12*time.Second)
	app.Msg.SetPlatform(commonv1.RecordingPlatform_RECORDING_PLATFORM_APP)
	app.Header().Set("User-Agent", "Dart/3.5 (dart:io)")
	_, err = f.srv.UploadRecordingChunk(asProject(project()), app)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDatacenterASNAcceptedFlaggedAndCounted(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

	req := f.upload("s1", "t1", 0, 12*time.Second)
	req.Header().Set("X-Pug-ASN", "8075") // Microsoft (Azure), where GitHub's runners are
	_, err := f.srv.UploadRecordingChunk(asProject(project()), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	pub := f.published(t)
	if got := len(pub); got != 1 {
		t.Fatalf("len(pub) = %d, want %d", got, 1)
	}
	if !(pub[0].GetBot()) {
		t.Fatalf("want true: pub[0].GetBot()")
	}
	if !(pub[0].GetCounted()) {
		t.Fatalf("want true: pub[0].GetCounted()")
	}
}

func TestUploadAfterSwitchOffIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

	_, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	off := project()
	off.RecordingEnabled = false
	_, err = f.srv.UploadRecordingChunk(asProject(off), f.upload("s1", "t1", 1, 22*time.Second))
	if got, want := codeOf(err), connect.CodeFailedPrecondition; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	_, err = f.store.Get(context.Background(), corerecordings.ChunkKey(f.start, "test-project", uid("s1"), uid("t1"), 0))
	// the chunk stored before stays
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestClearedEntitlementDisablesWithinCacheTTL(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	limit := int64(100)
	f.ents.set(entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit,
		PeriodStart: f.start.AddDate(0, 0, -1), PeriodEnd: f.start.AddDate(0, 1, 0)})

	_, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	f.ents.set(entitlement.Entitlement{BillingEnabled: true}) // `pug billing clear`
	f.clock.advance(61 * time.Second)
	_, err = f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 1, 22*time.Second))
	if got, want := codeOf(err), connect.CodeFailedPrecondition; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestOutOfOrderSeqsAreAccepted(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	ctx := asProject(project())

	for _, seq := range []uint32{2, 0, 1} {
		_, err := f.srv.UploadRecordingChunk(ctx, f.upload("s1", "t1", seq, 30*time.Second))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	for _, seq := range []uint32{0, 1, 2} {
		_, err := f.store.Get(context.Background(), corerecordings.ChunkKey(f.start, "test-project", uid("s1"), uid("t1"), seq))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
}

// One fixture, its entitlement switched between the two halves: a second fixture
// would set NATS up twice in one test.
func TestAnswersDoNotDependOnBillingSwitch(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t) // billing off
	off, err := f.srv.GetRecordingSettings(asProject(project()), connect.NewRequest(&sdkrecordingsv1.GetRecordingSettingsRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second)); err != nil {
		t.Fatalf("billing off: %v", err)
	}

	limit := int64(1000)
	f.ents.set(entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit,
		PeriodStart: f.start.AddDate(0, 0, -1), PeriodEnd: f.start.AddDate(0, 1, 0)})
	f.clock.advance(2 * time.Minute) // past the cached entitlement
	on, err := f.srv.GetRecordingSettings(asProject(project()), connect.NewRequest(&sdkrecordingsv1.GetRecordingSettingsRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !proto.Equal(off.Msg, on.Msg) {
		t.Fatalf("billing off %v, billing on %v; want the same answer", off.Msg, on.Msg)
	}
	if _, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s2", "t1", 0, 12*time.Second)); err != nil {
		t.Fatalf("billing on: %v", err)
	}
}

type failingStore struct{ corerecordings.Store }

func (failingStore) Put(context.Context, string, []byte) error { return errors.New("storage is down") }

type failingPublisher struct{}

func (failingPublisher) Publish(context.Context, *workerrecordingsv1.ChunkIndexed) error {
	return errors.New("NATS is down")
}

func (f *fixture) used(t *testing.T) (project, org int64) {
	t.Helper()
	ent, _ := f.ents.GetEntitlement(context.Background(), "org1", time.Time{})
	period, err := corerecordings.NewPeriod(ent.PeriodStart, ent.PeriodEnd)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	project, org, err = f.srv.limits.Used(context.Background(), "test-project", "org1", period)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return project, org
}

func (f *fixture) bytesKey() string {
	return "rec:bytes:test-project:" + f.clock.Now().UTC().Format("20060102")
}

func (f *fixture) bytesToday(t *testing.T) int64 {
	t.Helper()
	n, err := f.rd.Client.Get(context.Background(), f.bytesKey()).Int64()
	if err != nil && !errors.Is(err, redis.Nil) {
		t.Fatalf("unexpected error: %v", err)
	}
	return n
}

// An upload the byte budget refuses must not count its session: it is never
// stored, so a count would spend a cap slot on nothing.
func TestUploadOverTheByteBudgetCountsNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	budget := corerecordings.DailyByteBudget(project().RecordingMonthlyCap)
	if err := f.rd.Client.Set(context.Background(), f.bytesKey(), budget, 0).Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	_, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second))
	if got := codeOf(err); got != connect.CodeResourceExhausted {
		t.Fatalf("code = %v, want %v", got, connect.CodeResourceExhausted)
	}
	if p, o := f.used(t); p != 0 || o != 0 {
		t.Fatalf("used = %d, %d, want 0, 0", p, o)
	}
	f.storedNothing(t, "s1")
}

// storedNothing checks a refused upload of session's first chunk left no object
// and published no index record.
func (f *fixture) storedNothing(t *testing.T, session string) {
	t.Helper()
	key := corerecordings.ChunkKey(f.start, "test-project", uid(session), uid("t1"), 0)
	if _, err := f.store.Get(context.Background(), key); !errors.Is(err, s3store.ErrNotFound) {
		t.Errorf("refused upload's object: Get err = %v, want ErrNotFound", err)
	}
	for _, rec := range f.published(t) {
		if rec.GetSessionId() == uid(session) {
			t.Errorf("refused upload published an index record")
		}
	}
}

// A session past the project's cap is refused whole: nothing stored or indexed.
func TestUploadPastTheCapStoresNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	capped := project()
	capped.RecordingMonthlyCap = 1
	if _, err := f.srv.UploadRecordingChunk(asProject(capped), f.upload("s1", "t1", 0, 12*time.Second)); err != nil {
		t.Fatalf("first session: %v", err)
	}
	_, err := f.srv.UploadRecordingChunk(asProject(capped), f.upload("s2", "t1", 0, 12*time.Second))
	if got := codeOf(err); got != connect.CodeFailedPrecondition {
		t.Fatalf("code = %v, want %v", got, connect.CodeFailedPrecondition)
	}
	f.storedNothing(t, "s2")
	if n := f.bytesToday(t); n != int64(len("gzip bytes")) {
		t.Fatalf("bytes today = %d, want only the first session's %d", n, len("gzip bytes"))
	}
}

// A chunk counted and then not stored or not indexed gives back its count and
// its bytes: the SDK retries it, and the retry must count it again.
func TestFailedUploadGivesBackItsCountAndBytes(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	for _, tc := range []struct {
		name string
		fail func(*Server)
	}{
		{"store", func(s *Server) { s.store = failingStore{s.store} }},
		{"publish", func(s *Server) { s.pub = failingPublisher{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			healthy := *f.srv
			tc.fail(f.srv)

			_, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second))
			if got := codeOf(err); got != connect.CodeUnavailable {
				t.Fatalf("code = %v, want %v", got, connect.CodeUnavailable)
			}
			if p, o := f.used(t); p != 0 || o != 0 {
				t.Fatalf("used = %d, %d after the failure, want 0, 0", p, o)
			}
			if n := f.bytesToday(t); n != 0 {
				t.Fatalf("bytes today = %d after the failure, want 0", n)
			}

			if _, err := healthy.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second)); err != nil {
				t.Fatalf("retry: %v", err)
			}
			pub := f.published(t)
			if len(pub) != 1 || !pub[0].GetCounted() {
				t.Fatalf("retry published %d records, want one counted", len(pub))
			}
			if p, o := f.used(t); p != 1 || o != 1 {
				t.Fatalf("used = %d, %d after the retry, want 1, 1", p, o)
			}
		})
	}
}
