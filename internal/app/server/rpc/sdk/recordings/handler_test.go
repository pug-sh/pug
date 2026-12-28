package recordings

import (
	"context"
	"errors"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/core/recordings/eligibility"
	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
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
	ch    *testutil.TestClickHouse
	js    jetstream.JetStream
	ents  *fakeEntitlements
	clock *clock
	start time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	rd := testutil.SetupRedis(t)
	ch := testutil.SetupClickHouse(t)
	js := testutil.SetupNATS(t).JetStream(t)

	start := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	c := &clock{t: time.Now()}
	ents := &fakeEntitlements{ent: entitlement.Entitlement{
		PeriodStart: start.AddDate(0, 0, -1), PeriodEnd: start.AddDate(0, 1, 0),
	}}
	srv := NewServer(
		corerecordings.NewChunkPublisher(js),
		eligibility.New(ents, c.Now),
		corerecordings.NewLimits(rd.Client, ch.Conn, cookieless.New(rd.Client), c.Now),
	)
	srv.now = c.Now
	return &fixture{srv: srv, rd: rd, ch: ch, js: js, ents: ents, clock: c, start: start}
}

func project() *dbread.Project {
	return &dbread.Project{
		ID:                     "test-project",
		OrgID:                  "org1",
		RecordingEnabled:       true,
		RecordingShare:         1,
		RecordingMinDurationMs: 10000,
		RecordingCapped:        true,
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
		SequenceNumber:   proto.Int32(int32(seq)),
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

func (f *fixture) published(t *testing.T) []*workerrecordingsv1.UploadedChunk {
	t.Helper()
	ctx := context.Background()
	s, err := f.js.Stream(ctx, natsdeps.RecordingsStream)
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
	var out []*workerrecordingsv1.UploadedChunk
	for msg := range batch.Messages() {
		var rec workerrecordingsv1.UploadedChunk
		if err := proto.Unmarshal(msg.Data(), &rec); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		out = append(out, &rec)
	}
	return out
}

func TestUploadPublishesTheChunk(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

	req := f.upload("s1", "t1", 3, 12*time.Second)
	req.Msg.SetStreamStartTime(timestamppb.New(f.start.Add(500 * time.Millisecond)))
	req.Msg.SetFirstEventTime(timestamppb.New(f.start.Add(time.Second)))
	req.Msg.SetSdkVersion("1.2.3")
	req.Msg.SetRageClickCount(4)
	req.Msg.SetDeadClickCount(2)
	if _, err := f.srv.UploadRecordingChunk(asProject(project()), req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := workerrecordingsv1.UploadedChunk_builder{
		ProjectId:        proto.String("test-project"),
		OrgId:            proto.String("org1"),
		SessionId:        proto.String(uid("s1")),
		StreamId:         proto.String(uid("t1")),
		SequenceNumber:   proto.Int32(3),
		DistinctId:       proto.String("user-1"),
		SessionStartTime: timestamppb.New(f.start),
		StreamStartTime:  timestamppb.New(f.start.Add(500 * time.Millisecond)),
		FirstEventTime:   timestamppb.New(f.start.Add(time.Second)),
		LastEventTime:    timestamppb.New(f.start.Add(12 * time.Second)),
		PageUrl:          proto.String("https://shop.example/"),
		Platform:         commonv1.RecordingPlatform_RECORDING_PLATFORM_WEB.Enum(),
		SdkVersion:       proto.String("1.2.3"),
		Trigger:          commonv1.RecordingTrigger_RECORDING_TRIGGER_SHARE.Enum(),
		RageClickCount:   proto.Int32(4),
		DeadClickCount:   proto.Int32(2),
		Data:             []byte("gzip bytes"),
		Counted:          proto.Bool(true), // 11 s, past the 10 s minimum
		Bot:              proto.Bool(false),
		ReceiveTime:      timestamppb.New(f.clock.Now()),
	}.Build()
	if pub := f.published(t); len(pub) != 1 || !proto.Equal(pub[0], want) {
		t.Fatalf("published %v, want %v", pub, want)
	}
}

// The largest upload the proto lets through fits in a NATS message, beside its record.
func TestTheLargestChunkFitsInNATS(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	req := f.upload("s1", "t1", 0, 12*time.Second)
	req.Msg.SetData(make([]byte, maxChunkBytes))
	req.Msg.SetPageUrl(strings.Repeat("p", 2048))
	req.Msg.SetDistinctId(strings.Repeat("d", 512))
	if _, err := f.srv.UploadRecordingChunk(asProject(project()), req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// A session counts once it is long enough as a whole, though each of its chunks is
// far shorter than the minimum.
func TestTheMinimumIsTheSessionsNotTheChunks(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	for seq, end := range []time.Duration{5 * time.Second, 12 * time.Second} {
		if _, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", uint32(seq), end)); err != nil {
			t.Fatalf("chunk %d: %v", seq, err)
		}
	}
	pub := f.published(t)
	if len(pub) != 2 || pub[0].GetCounted() || !pub[1].GetCounted() {
		t.Fatalf("published %v, want the second of two chunks counted", pub)
	}
}

func TestGetSettingsHidesWhy(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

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
	if on.Msg.GetMaskAllText() {
		t.Fatal("mask_all_text is on, and the project's is off")
	}
	masked := project()
	masked.RecordingMaskAllText = true
	masked.RecordingTriggers = []byte(`{"rage_clicks":true}`)
	on, err = f.srv.GetRecordingSettings(asProject(masked), connect.NewRequest(&sdkrecordingsv1.GetRecordingSettingsRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !on.Msg.GetMaskAllText() {
		t.Fatal("mask_all_text is off, and the project's is on")
	}
	if !on.Msg.GetTriggers().GetRageClicked() {
		t.Fatal("the project's rage-click trigger is missing")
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
	app.Header().Set("User-Agent", "okhttp/4.12.0") // on the crawler list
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

	if pub := f.published(t); len(pub) != 1 || pub[0].GetSequenceNumber() != 0 {
		t.Fatalf("published %v, want the first chunk alone", pub)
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
	if got := len(f.published(t)); got != 3 {
		t.Fatalf("published %d chunks, want 3", got)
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

// closingTab closes the visitor's tab while their chunk is checked.
type closingTab struct {
	*fakeEntitlements
	close context.CancelFunc
}

func (c closingTab) GetEntitlement(ctx context.Context, orgID string, now time.Time) (entitlement.Entitlement, error) {
	c.close()
	return c.fakeEntitlements.GetEntitlement(ctx, orgID, now)
}

// A chunk sent as the tab closes is often the visitor's last, so it still goes through.
func TestUploadOutlivesItsTab(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	ctx, cancel := context.WithCancel(asProject(project()))
	defer cancel()
	f.srv.elig = eligibility.New(closingTab{f.ents, cancel}, f.clock.Now)

	if _, err := f.srv.UploadRecordingChunk(ctx, f.upload("s1", "t1", 0, 12*time.Second)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pub := f.published(t); len(pub) != 1 || !pub[0].GetCounted() {
		t.Fatalf("published %v, want one counted chunk", pub)
	}
	if p, o := f.used(t); p != 1 || o != 1 {
		t.Fatalf("used = %d, %d, want 1, 1", p, o)
	}
}

// resizeStream leaves the stream room for spare bytes more than it holds.
func (f *fixture) resizeStream(t *testing.T, spare int64) {
	t.Helper()
	s, err := f.js.Stream(t.Context(), natsdeps.RecordingsStream)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cfg := s.CachedInfo().Config
	cfg.MaxBytes = int64(s.CachedInfo().State.Bytes) + spare
	if _, err := f.js.UpdateStream(t.Context(), cfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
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

func (f *fixture) bytesKey(owner string) string {
	return "rec:bytes:" + owner + ":" + f.clock.Now().UTC().Format("20060102")
}

func (f *fixture) bytesToday(t *testing.T) int64 {
	t.Helper()
	n, err := f.rd.Client.Get(context.Background(), f.bytesKey("test-project")).Int64()
	if err != nil && !errors.Is(err, redis.Nil) {
		t.Fatalf("unexpected error: %v", err)
	}
	return n
}

func firstMomentKey(session string) string { return "rec:first:test-project:" + uid(session) }

// An upload the byte budget refuses must not count its session or leave a key for it:
// it is never stored, so a count would spend a cap slot on nothing. An org with a limit
// has one budget, whichever of its projects spent it.
func TestUploadOverTheByteBudgetCountsNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	for name, tc := range map[string]struct {
		ent   entitlement.Entitlement
		owner string
		spent int64
	}{
		"the project's": {entitlement.Entitlement{}, "test-project", 24 << 20},
		"its org's":     {entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: new(int64(1000))}, "o:org1", 264 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.ents.set(tc.ent)
			if err := f.rd.Client.Set(context.Background(), f.bytesKey(tc.owner), tc.spent, 0).Err(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			_, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second))
			if got := codeOf(err); got != connect.CodeResourceExhausted {
				t.Fatalf("code = %v, want %v", got, connect.CodeResourceExhausted)
			}
			if p, o := f.used(t); p != 0 || o != 0 {
				t.Fatalf("used = %d, %d, want 0, 0", p, o)
			}
			if n := f.rd.Client.Exists(context.Background(), firstMomentKey("s1")).Val(); n != 0 {
				t.Error("the refused upload left its session's first moment in Redis")
			}
			f.publishedNothing(t, "s1")
		})
	}
}

// An upload that can't read its session's first moment gives its bytes back.
func TestUploadWithoutAFirstMomentReturnsItsBytes(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	// The key holds a list, so reading it as a moment fails.
	if err := f.rd.Client.RPush(context.Background(), firstMomentKey("s1"), "x").Err(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	_, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second))
	if got := codeOf(err); got != connect.CodeUnavailable {
		t.Fatalf("code = %v, want %v", got, connect.CodeUnavailable)
	}
	if n := f.bytesToday(t); n != 0 {
		t.Fatalf("bytes today = %d, want 0", n)
	}
	f.publishedNothing(t, "s1")
}

// publishedNothing checks a refused upload left nothing of session waiting.
func (f *fixture) publishedNothing(t *testing.T, session string) {
	t.Helper()
	for _, rec := range f.published(t) {
		if rec.GetSessionId() == uid(session) {
			t.Errorf("a refused upload was published")
		}
	}
}

// A session past the project's cap is refused whole.
func TestUploadPastTheCapPublishesNothing(t *testing.T) {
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
	f.publishedNothing(t, "s2")
	if n := f.bytesToday(t); n != int64(len("gzip bytes")) {
		t.Fatalf("bytes today = %d, want only the first session's %d", n, len("gzip bytes"))
	}
}

// The org's own limit refuses one too, on a project with no cap, and tells the SDK to stop.
func TestUploadPastTheOrgsLimitPublishesNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	f.ents.set(entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: new(int64(1))})
	uncapped := project()
	uncapped.RecordingCapped = false
	if _, err := f.srv.UploadRecordingChunk(asProject(uncapped), f.upload("s1", "t1", 0, 12*time.Second)); err != nil {
		t.Fatalf("first session: %v", err)
	}
	_, err := f.srv.UploadRecordingChunk(asProject(uncapped), f.upload("s2", "t1", 0, 12*time.Second))
	if got := codeOf(err); got != connect.CodeFailedPrecondition {
		t.Fatalf("code = %v, want %v", got, connect.CodeFailedPrecondition)
	}
	f.publishedNothing(t, "s2")

	settings, err := f.srv.GetRecordingSettings(asProject(uncapped), connect.NewRequest(&sdkrecordingsv1.GetRecordingSettingsRequest{}))
	if err != nil {
		t.Fatalf("GetRecordingSettings: %v", err)
	}
	if settings.Msg.GetEnabled() {
		t.Error("recording is on, and the org's limit is reached")
	}
}

// When Redis has lost a session's mark, the rows of the session's day still say it counted.
func TestASessionCountsOnceThoughRedisForgetsIt(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	if _, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second)); err != nil {
		t.Fatalf("first chunk: %v", err)
	}
	// What `pug cron recordings` would have written for that chunk.
	if err := corerecordings.InsertChunks(t.Context(), f.ch.Conn, []corerecordings.ChunkRow{{
		ProjectID: "test-project", OrgID: "org1", SessionDay: f.start.UTC().Truncate(24 * time.Hour),
		SessionID: uid("s1"), StreamID: uid("t1"), DistinctID: "user-1",
		SessionStartedAt: f.start, StreamStartedAt: f.start, FirstEventAt: f.start, LastEventAt: f.start.Add(12 * time.Second),
		Platform: "web", Trigger: "share", Counted: 1, ReceivedAt: f.start,
	}}); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
	if err := f.rd.Client.FlushDB(t.Context()).Err(); err != nil {
		t.Fatalf("flush Redis: %v", err)
	}

	if _, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 1, 25*time.Second)); err != nil {
		t.Fatalf("second chunk: %v", err)
	}
	if pub := f.published(t); len(pub) != 2 || !pub[0].GetCounted() || pub[1].GetCounted() {
		t.Fatalf("published %v, want only the first of two chunks counted", pub)
	}
}

// A full stream refuses new chunks and keeps those it holds. The refused chunk gives
// back its count and its bytes: the SDK retries it, and the retry must count it again.
func TestAFullStreamRefusesAnUploadAndGivesItBack(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	if _, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s0", "t1", 0, 12*time.Second)); err != nil {
		t.Fatalf("before it is full: %v", err)
	}
	before := f.bytesToday(t)
	f.resizeStream(t, 100)

	_, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second))
	if got := codeOf(err); got != connect.CodeUnavailable {
		t.Fatalf("code = %v, want %v", got, connect.CodeUnavailable)
	}
	if pub := f.published(t); len(pub) != 1 || pub[0].GetSessionId() != uid("s0") {
		t.Fatalf("the full stream holds %v, want the first session's chunk", pub)
	}
	if p, o := f.used(t); p != 1 || o != 1 {
		t.Fatalf("used = %d, %d after the refusal, want 1, 1", p, o)
	}
	if n := f.bytesToday(t); n != before {
		t.Fatalf("bytes today = %d after the refusal, want %d", n, before)
	}

	f.resizeStream(t, 1<<20)
	if _, err := f.srv.UploadRecordingChunk(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second)); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if pub := f.published(t); len(pub) != 2 || !pub[1].GetCounted() {
		t.Fatalf("after the retry: %v, want a second counted chunk", pub)
	}
	if p, o := f.used(t); p != 2 || o != 2 {
		t.Fatalf("used = %d, %d after the retry, want 2, 2", p, o)
	}
}
