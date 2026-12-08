package recordings

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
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
	return f.ent, nil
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
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)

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
	return &fixture{srv: srv, store: s3.Store, js: js, ents: ents, clock: c, start: start}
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

func (f *fixture) upload(session, stream string, seq uint32, span time.Duration) *connect.Request[sdkrecordingsv1.UploadRequest] {
	first := f.start.Add(time.Duration(seq) * 10 * time.Second)
	req := connect.NewRequest(sdkrecordingsv1.UploadRequest_builder{
		SessionId:        proto.String(uid(session)),
		StreamId:         proto.String(uid(stream)),
		Seq:              proto.Uint32(seq),
		DistinctId:       proto.String("user-1"),
		SessionStartedAt: timestamppb.New(f.start),
		StreamStartedAt:  timestamppb.New(f.start),
		FirstEventAt:     timestamppb.New(first),
		LastEventAt:      timestamppb.New(f.start.Add(span)),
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
	require.NoError(t, err)
	c, err := s.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{})
	require.NoError(t, err)
	batch, err := c.FetchNoWait(100)
	require.NoError(t, err)
	var out []*workerrecordingsv1.ChunkIndexed
	for msg := range batch.Messages() {
		var rec workerrecordingsv1.ChunkIndexed
		require.NoError(t, proto.Unmarshal(msg.Data(), &rec))
		out = append(out, &rec)
	}
	return out
}

func TestUploadStoresObjectAndPublishesIndex(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

	_, err := f.srv.Upload(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second))
	require.NoError(t, err)

	got, err := f.store.Get(context.Background(), corerecordings.ChunkKey(f.start, "test-project", uid("s1"), uid("t1"), 0))
	require.NoError(t, err)
	require.Equal(t, []byte("gzip bytes"), got) // stored byte for byte

	pub := f.published(t)
	require.Len(t, pub, 1)
	require.True(t, pub[0].GetCounted()) // 12 s reaches the 10 s minimum
	require.False(t, pub[0].GetBot())
	require.Equal(t, "org1", pub[0].GetOrgId())
	require.Equal(t, int64(len("gzip bytes")), pub[0].GetBytes())
}

func TestUploadShorterThanTheMinimumIsStoredUncounted(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

	_, err := f.srv.Upload(asProject(project()), f.upload("s1", "t1", 0, 5*time.Second))
	require.NoError(t, err)
	pub := f.published(t)
	require.Len(t, pub, 1)
	require.False(t, pub[0].GetCounted())
}

func TestGetSettingsHidesWhy(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	ctx := context.Background()

	on, err := f.srv.GetSettings(asProject(project()), connect.NewRequest(&sdkrecordingsv1.GetSettingsRequest{}))
	require.NoError(t, err)
	require.True(t, on.Msg.GetEnabled())
	require.InDelta(t, 1.0, on.Msg.GetShare(), 1e-9)
	require.Equal(t, int32(10000), on.Msg.GetMinDurationMs())

	off := sdkrecordingsv1.GetSettingsResponse_builder{Enabled: proto.Bool(false)}.Build()

	switchedOff := project()
	switchedOff.RecordingEnabled = false
	got, err := f.srv.GetSettings(asProject(switchedOff), connect.NewRequest(&sdkrecordingsv1.GetSettingsRequest{}))
	require.NoError(t, err)
	require.True(t, proto.Equal(off, got.Msg), "switched off: %v", got.Msg)

	capped := project()
	capped.RecordingMonthlyCap = 0
	got, err = f.srv.GetSettings(asProject(capped), connect.NewRequest(&sdkrecordingsv1.GetSettingsRequest{}))
	require.NoError(t, err)
	require.True(t, proto.Equal(off, got.Msg), "cap reached: %v", got.Msg)

	f.ents.set(entitlement.Entitlement{BillingEnabled: true}) // billing on, org not enabled
	f.clock.advance(time.Minute + time.Second)
	got, err = f.srv.GetSettings(asProject(project()), connect.NewRequest(&sdkrecordingsv1.GetSettingsRequest{}))
	require.NoError(t, err)
	require.True(t, proto.Equal(off, got.Msg), "org not enabled: %v", got.Msg)
	_ = ctx
}

func TestCrawlerRefusedOnWebOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

	web := f.upload("s1", "t1", 0, 12*time.Second)
	web.Header().Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/131.0.0.0 Safari/537.36")
	_, err := f.srv.Upload(asProject(project()), web)
	require.Equal(t, connect.CodePermissionDenied, codeOf(err))

	app := f.upload("s2", "t1", 0, 12*time.Second)
	app.Msg.SetPlatform(commonv1.RecordingPlatform_RECORDING_PLATFORM_APP)
	app.Header().Set("User-Agent", "Dart/3.5 (dart:io)")
	_, err = f.srv.Upload(asProject(project()), app)
	require.NoError(t, err)
}

func TestDatacenterASNAcceptedFlaggedAndCounted(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

	req := f.upload("s1", "t1", 0, 12*time.Second)
	req.Header().Set("X-Pug-ASN", "8075") // Microsoft (Azure), where GitHub's runners are
	_, err := f.srv.Upload(asProject(project()), req)
	require.NoError(t, err)

	pub := f.published(t)
	require.Len(t, pub, 1)
	require.True(t, pub[0].GetBot())
	require.True(t, pub[0].GetCounted())
}

func TestUploadAfterSwitchOffIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)

	_, err := f.srv.Upload(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second))
	require.NoError(t, err)

	off := project()
	off.RecordingEnabled = false
	_, err = f.srv.Upload(asProject(off), f.upload("s1", "t1", 1, 22*time.Second))
	require.Equal(t, connect.CodeFailedPrecondition, codeOf(err))

	_, err = f.store.Get(context.Background(), corerecordings.ChunkKey(f.start, "test-project", uid("s1"), uid("t1"), 0))
	require.NoError(t, err) // the chunk stored before stays
}

func TestClearedEntitlementDisablesWithinCacheTTL(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	limit := int64(100)
	f.ents.set(entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit,
		PeriodStart: f.start.AddDate(0, 0, -1), PeriodEnd: f.start.AddDate(0, 1, 0)})

	_, err := f.srv.Upload(asProject(project()), f.upload("s1", "t1", 0, 12*time.Second))
	require.NoError(t, err)

	f.ents.set(entitlement.Entitlement{BillingEnabled: true}) // `pug billing clear`
	f.clock.advance(61 * time.Second)
	_, err = f.srv.Upload(asProject(project()), f.upload("s1", "t1", 1, 22*time.Second))
	require.Equal(t, connect.CodeFailedPrecondition, codeOf(err))
}

func TestOutOfOrderSeqsAreAccepted(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t)
	ctx := asProject(project())

	for _, seq := range []uint32{2, 0, 1} {
		_, err := f.srv.Upload(ctx, f.upload("s1", "t1", seq, 30*time.Second))
		require.NoError(t, err)
	}
	for _, seq := range []uint32{0, 1, 2} {
		_, err := f.store.Get(context.Background(), corerecordings.ChunkKey(f.start, "test-project", uid("s1"), uid("t1"), seq))
		require.NoError(t, err)
	}
}

func TestAnswersDoNotDependOnBillingSwitch(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	off := newFixture(t) // billing off
	on := newFixture(t)
	limit := int64(1000)
	on.ents.set(entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit,
		PeriodStart: on.start.AddDate(0, 0, -1), PeriodEnd: on.start.AddDate(0, 1, 0)})

	a, err := off.srv.GetSettings(asProject(project()), connect.NewRequest(&sdkrecordingsv1.GetSettingsRequest{}))
	require.NoError(t, err)
	b, err := on.srv.GetSettings(asProject(project()), connect.NewRequest(&sdkrecordingsv1.GetSettingsRequest{}))
	require.NoError(t, err)
	require.True(t, proto.Equal(a.Msg, b.Msg), "billing off %v, billing on %v", a.Msg, b.Msg)

	_, errOff := off.srv.Upload(asProject(project()), off.upload("s1", "t1", 0, 12*time.Second))
	_, errOn := on.srv.Upload(asProject(project()), on.upload("s1", "t1", 0, 12*time.Second))
	require.NoError(t, errOff)
	require.NoError(t, errOn)
}
