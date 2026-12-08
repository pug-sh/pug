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
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	recordingsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/recordings/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func uid(name string) string { return uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String() }

func codeOf(err error) connect.Code {
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		return ae.Code()
	}
	return connect.CodeOf(err)
}

type fakeEntitlements struct {
	mu  sync.Mutex
	ent entitlement.Entitlement
}

func (f *fakeEntitlements) GetEntitlement(context.Context, string, time.Time) (entitlement.Entitlement, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ent, nil
}

type fixture struct {
	srv   *Server
	ch    *testutil.TestClickHouse
	s3    *testutil.TestS3
	today time.Time
}

func newFixture(t *testing.T, ent entitlement.Entitlement, withStorage bool) *fixture {
	t.Helper()
	ch := testutil.SetupClickHouse(t)
	rd := testutil.SetupRedis(t)
	var store corerecordings.Store
	var s3 *testutil.TestS3
	if withStorage {
		s3 = testutil.SetupS3(t)
		store = s3.Store
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	if ent.PeriodStart.IsZero() {
		ent.PeriodStart, ent.PeriodEnd = today.AddDate(0, 0, -10), today.AddDate(0, 0, 20)
	}
	ents := &fakeEntitlements{ent: ent}
	srv := NewServer(ch.Conn, store,
		corerecordings.NewEligibility(ents, time.Now),
		corerecordings.NewLimits(rd.Client, ch.Conn, cookieless.New(rd.Client), time.Now))
	return &fixture{srv: srv, ch: ch, s3: s3, today: today}
}

func project() *dbread.Project {
	return &dbread.Project{
		ID: "proj1", OrgID: "org1", RecordingEnabled: true, RecordingShare: 1,
		RecordingMinDurationMs: 10000, RecordingMonthlyCap: 100, RecordingTriggers: []byte(`{}`),
	}
}

func asMember() context.Context {
	return authn.SetInfo(context.Background(), &rpc.Principal{
		AuthType: rpc.AuthTypeJWT, Customer: &dbread.Customer{ID: "cust1"}, Project: project(),
	})
}

// seed stores one session's chunks as the index worker would, starting at start.
func (f *fixture) seed(t *testing.T, session string, start time.Time, mutate func(*corerecordings.ChunkRow)) {
	t.Helper()
	row := corerecordings.ChunkRow{
		ProjectID: "proj1", OrgID: "org1",
		SessionDay:       time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC),
		SessionID:        uid(session),
		StreamID:         uid(session + "/t1"),
		DistinctID:       "user-" + session,
		SessionStartedAt: start, StreamStartedAt: start,
		FirstEventAt: start, LastEventAt: start.Add(30 * time.Second),
		PageURL: "https://shop.example/home", Platform: "web", Trigger: "share",
		Bytes: 10, Counted: 1, ReceivedAt: start.Add(time.Minute),
	}
	if mutate != nil {
		mutate(&row)
	}
	require.NoError(t, corerecordings.InsertChunks(context.Background(), f.ch.Conn, []corerecordings.ChunkRow{row}))
}

func ids(rs []*recordingsv1.RecordingSummary) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.GetSessionId())
	}
	return out
}

func (f *fixture) list(t *testing.T, filter *recordingsv1.RecordingFilter) []*recordingsv1.RecordingSummary {
	t.Helper()
	resp, err := f.srv.ListRecordings(asMember(), connect.NewRequest(recordingsv1.ListRecordingsRequest_builder{Filter: filter}.Build()))
	require.NoError(t, err)
	return resp.Msg.GetRecordings()
}

func TestListRecordingsNewestFirstCountedOnlyNoBotsByDefault(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	at := f.today.Add(-24 * time.Hour)
	f.seed(t, "s1", at.Add(10*time.Hour), nil)
	f.seed(t, "s2", at.Add(11*time.Hour), nil)
	f.seed(t, "s3", at.Add(12*time.Hour), func(r *corerecordings.ChunkRow) { r.Counted = 0 })
	f.seed(t, "s4", at.Add(13*time.Hour), func(r *corerecordings.ChunkRow) { r.Bot = 1 })

	require.Equal(t, []string{uid("s2"), uid("s1")}, ids(f.list(t, &recordingsv1.RecordingFilter{})))
	require.Equal(t, []string{uid("s4"), uid("s2"), uid("s1")},
		ids(f.list(t, recordingsv1.RecordingFilter_builder{IncludeBots: proto.Bool(true)}.Build())))
}

func TestListRecordingsFilters(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	at := f.today.Add(-24 * time.Hour)
	f.seed(t, "rage", at.Add(time.Hour), func(r *corerecordings.ChunkRow) { r.RageClicks = 3 })
	f.seed(t, "long", at.Add(2*time.Hour), func(r *corerecordings.ChunkRow) { r.LastEventAt = r.FirstEventAt.Add(10 * time.Minute) })
	f.seed(t, "checkout", at.Add(3*time.Hour), func(r *corerecordings.ChunkRow) { r.PageURL = "https://shop.example/Checkout?step=2" })

	require.Equal(t, []string{uid("rage")}, ids(f.list(t, recordingsv1.RecordingFilter_builder{RageClicks: proto.Bool(true)}.Build())))
	require.Equal(t, []string{uid("long")}, ids(f.list(t, recordingsv1.RecordingFilter_builder{MinDurationMs: proto.Int64(5 * 60 * 1000)}.Build())))
	require.Equal(t, []string{uid("checkout")}, ids(f.list(t, recordingsv1.RecordingFilter_builder{PageContains: proto.String("checkout")}.Build())))
	require.Equal(t, []string{uid("long")}, ids(f.list(t, recordingsv1.RecordingFilter_builder{DistinctId: proto.String("user-long")}.Build())))
}

func TestListRecordingsPagesNewestFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	at := f.today.Add(-24 * time.Hour)
	for i, s := range []string{"a", "b", "c"} {
		f.seed(t, s, at.Add(time.Duration(i)*time.Hour), nil)
	}
	var got []string
	token := ""
	for range 4 {
		resp, err := f.srv.ListRecordings(asMember(), connect.NewRequest(recordingsv1.ListRecordingsRequest_builder{
			PageSize: proto.Int32(2), PageToken: proto.String(token),
		}.Build()))
		require.NoError(t, err)
		got = append(got, ids(resp.Msg.GetRecordings())...)
		token = resp.Msg.GetNextPageToken()
		if token == "" {
			break
		}
	}
	require.Equal(t, []string{uid("c"), uid("b"), uid("a")}, got)
}

func TestListRecordingsRefusesABadPageToken(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	for _, token := range []string{"not base64!", "e30", corerecordings.Cursor{SessionID: "not-a-uuid"}.Encode()} {
		_, err := f.srv.ListRecordings(asMember(), connect.NewRequest(recordingsv1.ListRecordingsRequest_builder{PageToken: proto.String(token)}.Build()))
		require.Equal(t, connect.CodeInvalidArgument, codeOf(err), token)
	}
}

func TestGetSessionRecordingStreamsOldestFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	start := f.today.Add(-2 * time.Hour)
	f.seed(t, "s1", start, nil)
	f.seed(t, "s1", start, func(r *corerecordings.ChunkRow) {
		r.StreamID, r.Seq = uid("s1/t2"), 0
		r.StreamStartedAt, r.FirstEventAt, r.LastEventAt = start.Add(5*time.Minute), start.Add(5*time.Minute), start.Add(6*time.Minute)
		r.PageURL = "https://shop.example/cart"
	})
	f.seed(t, "s1", start, func(r *corerecordings.ChunkRow) { r.Seq = 1; r.PageURL = "" })

	resp, err := f.srv.GetSessionRecording(asMember(), connect.NewRequest(recordingsv1.GetSessionRecordingRequest_builder{SessionId: proto.String(uid("s1"))}.Build()))
	require.NoError(t, err)
	streams := resp.Msg.GetStreams()
	require.Len(t, streams, 2)
	require.Equal(t, uid("s1/t1"), streams[0].GetStreamId())
	require.Equal(t, uint32(2), streams[0].GetChunkCount())
	require.Equal(t, uint32(1), streams[0].GetMaxSeq())
	require.Equal(t, "https://shop.example/home", streams[0].GetPageUrl())
	require.Equal(t, uid("s1/t2"), streams[1].GetStreamId())
	require.True(t, resp.Msg.GetCounted())
}

func TestGetRecordingChunksCapsAt4MiB(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	start := f.today.Add(-2 * time.Hour)
	big := make([]byte, 3<<19) // 1.5 MiB
	for seq := range uint32(3) {
		f.seed(t, "s1", start, func(r *corerecordings.ChunkRow) { r.Seq, r.Bytes = seq, uint32(len(big)) })
		require.NoError(t, f.s3.Store.Put(context.Background(), corerecordings.ChunkKey(start, "proj1", uid("s1"), uid("s1/t1"), seq), big))
	}

	req := recordingsv1.GetRecordingChunksRequest_builder{
		SessionId: proto.String(uid("s1")), StreamId: proto.String(uid("s1/t1")), FromSeq: proto.Uint32(0), ToSeq: proto.Uint32(2),
	}.Build()
	resp, err := f.srv.GetRecordingChunks(asMember(), connect.NewRequest(req))
	require.NoError(t, err)
	require.Len(t, resp.Msg.GetChunks(), 2)
	require.Equal(t, uint32(2), resp.Msg.GetNextSeq())
	require.False(t, resp.Msg.GetDone())

	req.SetFromSeq(2)
	resp, err = f.srv.GetRecordingChunks(asMember(), connect.NewRequest(req))
	require.NoError(t, err)
	require.Len(t, resp.Msg.GetChunks(), 1)
	require.True(t, resp.Msg.GetDone())
}

func TestStorageReadsWithoutStorage(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, false)

	_, err := f.srv.GetRecordingChunks(asMember(), connect.NewRequest(recordingsv1.GetRecordingChunksRequest_builder{
		SessionId: proto.String(uid("s1")), StreamId: proto.String(uid("t1")),
	}.Build()))
	require.Equal(t, connect.CodeFailedPrecondition, codeOf(err))

	status, err := f.srv.GetRecordingStatus(asMember(), connect.NewRequest(&recordingsv1.GetRecordingStatusRequest{}))
	require.NoError(t, err)
	require.False(t, status.Msg.GetAvailable())
	require.Equal(t, recordingsv1.Unavailable_UNAVAILABLE_NO_STORAGE, status.Msg.GetReason())
}

func TestStatusReportsOrgNotEnabledAndUsage(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	off := newFixture(t, entitlement.Entitlement{BillingEnabled: true}, true)
	status, err := off.srv.GetRecordingStatus(asMember(), connect.NewRequest(&recordingsv1.GetRecordingStatusRequest{}))
	require.NoError(t, err)
	require.False(t, status.Msg.GetAvailable())
	require.Equal(t, recordingsv1.Unavailable_UNAVAILABLE_ORG_NOT_ENABLED, status.Msg.GetReason())

	limit := int64(20_000)
	on := newFixture(t, entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit}, true)
	at := on.today.Add(-24 * time.Hour)
	on.seed(t, "s1", at, nil)
	on.seed(t, "s2", at.Add(time.Hour), func(r *corerecordings.ChunkRow) { r.Bot = 1 })
	status, err = on.srv.GetRecordingStatus(asMember(), connect.NewRequest(&recordingsv1.GetRecordingStatusRequest{}))
	require.NoError(t, err)
	require.True(t, status.Msg.GetAvailable())
	require.Equal(t, int64(20_000), status.Msg.GetOrgMonthlyLimit())
	require.Equal(t, int64(2), status.Msg.GetProjectUsed())
	require.Equal(t, int64(2), status.Msg.GetOrgUsed())
	require.Equal(t, int64(1), status.Msg.GetProjectUsedFlagged())
}

func TestGetRecordingEstimateCountsConsentedWebSessionsOfTheMinimum(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	ctx := context.Background()
	at := time.Now().Add(-48 * time.Hour)
	web := map[string]string{"$platform": "web"}
	testutil.InsertEvents(ctx, t, f.ch.Conn,
		// long enough, consented, web: counts
		testutil.Event{EventID: uid("e1"), ProjectID: "proj1", DistinctID: "u1", Kind: "page_view", SessionID: uid("long"), Auto: web, OccurTime: at},
		testutil.Event{EventID: uid("e2"), ProjectID: "proj1", DistinctID: "u1", Kind: "click", SessionID: uid("long"), Auto: web, OccurTime: at.Add(20 * time.Second)},
		// shorter than the 10 s minimum
		testutil.Event{EventID: uid("e3"), ProjectID: "proj1", DistinctID: "u2", Kind: "page_view", SessionID: uid("short"), Auto: web, OccurTime: at},
		testutil.Event{EventID: uid("e4"), ProjectID: "proj1", DistinctID: "u2", Kind: "click", SessionID: uid("short"), Auto: web, OccurTime: at.Add(5 * time.Second)},
		// cookieless: no consent, never recorded
		testutil.Event{EventID: uid("e5"), ProjectID: "proj1", DistinctID: "cookieless-abc", Kind: "page_view", SessionID: uid("anon"), Auto: web, OccurTime: at},
		testutil.Event{EventID: uid("e6"), ProjectID: "proj1", DistinctID: "cookieless-abc", Kind: "click", SessionID: uid("anon"), Auto: web, OccurTime: at.Add(time.Minute)},
		// a bot tag on one event makes the whole session a bot's, even though its
		// other events alone would span the minimum
		testutil.Event{EventID: uid("e7"), ProjectID: "proj1", DistinctID: "u3", Kind: "page_view", SessionID: uid("bot"), Auto: web, OccurTime: at},
		testutil.Event{EventID: uid("e8"), ProjectID: "proj1", DistinctID: "u3", Kind: "click", SessionID: uid("bot"), Auto: map[string]string{"$platform": "web", "$bot": "true"}, OccurTime: at.Add(time.Minute)},
		testutil.Event{EventID: uid("e8b"), ProjectID: "proj1", DistinctID: "u3", Kind: "click", SessionID: uid("bot"), Auto: web, OccurTime: at.Add(2 * time.Minute)},
		// an app session: replay is web only for now
		testutil.Event{EventID: uid("e9"), ProjectID: "proj1", DistinctID: "u4", Kind: "screen_view", SessionID: uid("app"), Auto: map[string]string{"$platform": "ios"}, OccurTime: at},
		testutil.Event{EventID: uid("e10"), ProjectID: "proj1", DistinctID: "u4", Kind: "tap", SessionID: uid("app"), Auto: map[string]string{"$platform": "ios"}, OccurTime: at.Add(time.Minute)},
	)

	resp, err := f.srv.GetRecordingEstimate(asMember(), connect.NewRequest(&recordingsv1.GetRecordingEstimateRequest{}))
	require.NoError(t, err)
	require.Equal(t, int64(1), resp.Msg.GetRecentSessions())
}
