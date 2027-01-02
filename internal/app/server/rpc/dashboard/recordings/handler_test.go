package recordings

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/core/recordings/eligibility"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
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
	ent := f.ent
	if ent.PeriodStart.IsZero() {
		// The resolver always sets a period, whatever billing says.
		ent.PeriodStart = time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
		ent.PeriodEnd = ent.PeriodStart.AddDate(0, 1, 0)
	}
	return ent, nil
}

type fixture struct {
	srv   *Server
	ch    *testutil.TestClickHouse
	s3    *testutil.TestS3
	today time.Time
}

// newFixture's ClickHouse runs in Asia/Kolkata: a self-hosted one needn't run in UTC,
// and a day read in its own zone is another day.
func newFixture(t *testing.T, ent entitlement.Entitlement, withStorage bool) *fixture {
	t.Helper()
	ch := testutil.SetupClickHouseIST(t)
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
		eligibility.New(ents, time.Now),
		corerecordings.NewLimits(rd.Client, ch.Conn, cookieless.New(rd.Client), time.Now))
	return &fixture{srv: srv, ch: ch, s3: s3, today: today}
}

func project() *dbread.Project {
	return &dbread.Project{
		ID: "proj1", OrgID: "org1", RecordingEnabled: true, RecordingShare: 1,
		RecordingMinDurationMs: 10000, RecordingCapped: true, RecordingMonthlyCap: 100, RecordingTriggers: []byte(`{}`),
	}
}

func asMember() context.Context {
	return authn.SetInfo(context.Background(), &rpc.Principal{
		AuthType: rpc.AuthTypeJWT, Customer: &dbread.Customer{ID: "cust1"}, Project: project(),
	})
}

// seed writes one chunk's row, of a session starting at start.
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
	if err := corerecordings.InsertChunks(context.Background(), f.ch.Conn, []corerecordings.ChunkRow{row}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// put stores a file, and returns a mutate for seed that places the chunk seq at offset in it.
func (f *fixture) put(t *testing.T, object string, data []byte) func(seq uint32, offset, size int) func(*corerecordings.ChunkRow) {
	t.Helper()
	if err := f.s3.Store.Put(t.Context(), object, bytes.NewReader(data)); err != nil {
		t.Fatalf("put %s: %v", object, err)
	}
	return func(seq uint32, offset, size int) func(*corerecordings.ChunkRow) {
		return func(r *corerecordings.ChunkRow) {
			r.Seq, r.Object, r.ObjectOffset, r.Bytes = seq, object, uint64(offset), uint32(size)
		}
	}
}

func ids(rs []*recordingsv1.RecordingSummary) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.GetSessionId())
	}
	return out
}

// list pages through every match one at a time: a filter that came after the page's cut
// would lose the matches behind it.
func (f *fixture) list(t *testing.T, filter *recordingsv1.RecordingFilter) []*recordingsv1.RecordingSummary {
	t.Helper()
	var out []*recordingsv1.RecordingSummary
	token := ""
	for range 10 {
		resp, err := f.srv.ListRecordings(asMember(), connect.NewRequest(recordingsv1.ListRecordingsRequest_builder{
			Filter: filter, PageSize: proto.Int32(1), PageToken: proto.String(token),
		}.Build()))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		out = append(out, resp.Msg.GetRecordings()...)
		if token = resp.Msg.GetNextPageToken(); token == "" {
			return out
		}
	}
	t.Fatalf("still more pages after %v", ids(out))
	return nil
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

	if got, want := ids(f.list(t, &recordingsv1.RecordingFilter{})), []string{uid("s2"), uid("s1")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := ids(f.list(t, recordingsv1.RecordingFilter_builder{IncludeBots: proto.Bool(true)}.Build())), []string{uid("s4"), uid("s2"), uid("s1")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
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
	f.seed(t, "newer", at.Add(4*time.Hour), nil)
	f.seed(t, "newest", at.Add(5*time.Hour), nil)

	if got, want := ids(f.list(t, recordingsv1.RecordingFilter_builder{RageClicked: proto.Bool(true)}.Build())), []string{uid("rage")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := ids(f.list(t, recordingsv1.RecordingFilter_builder{MinDuration: durationpb.New(5 * time.Minute)}.Build())), []string{uid("long")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := ids(f.list(t, recordingsv1.RecordingFilter_builder{PageContains: proto.String("checkout")}.Build())), []string{uid("checkout")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := ids(f.list(t, recordingsv1.RecordingFilter_builder{DistinctId: proto.String("user-long")}.Build())), []string{uid("long")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// The window is half-open: a session starting at its end is left out.
	window := commonv1.TimeRange_builder{From: timestamppb.New(at.Add(2 * time.Hour)), To: timestamppb.New(at.Add(3 * time.Hour))}.Build()
	if got, want := ids(f.list(t, recordingsv1.RecordingFilter_builder{TimeRange: window}.Build())), []string{uid("long")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("time range: got %v, want %v", got, want)
	}
}

// A session's summary keeps 50 of its URLs, and the filter finds the others too.
func TestListRecordingsFindsAPagePastTheFirst50(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	start := f.today.Add(-24 * time.Hour)
	rows := make([]corerecordings.ChunkRow, 51)
	for i := range rows {
		rows[i] = corerecordings.ChunkRow{
			ProjectID: "proj1", OrgID: "org1", SessionDay: start, SessionID: uid("s1"), StreamID: uid("s1/t1"), Seq: uint32(i),
			DistinctID: "user-1", SessionStartedAt: start, StreamStartedAt: start, FirstEventAt: start, LastEventAt: start.Add(time.Minute),
			PageURL: fmt.Sprintf("https://shop.example/p%d", i), Platform: "web", Trigger: "share", Counted: 1, ReceivedAt: start,
		}
	}
	rows[50].PageURL = "https://shop.example/checkout"
	// One insert, so the summary takes the URLs in this order.
	if err := corerecordings.InsertChunks(t.Context(), f.ch.Conn, rows); err != nil {
		t.Fatalf("insert chunks: %v", err)
	}
	if got, want := ids(f.list(t, recordingsv1.RecordingFilter_builder{PageContains: proto.String("checkout")}.Build())), []string{uid("s1")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// Times are stored to the millisecond, so a finer bound rounds up.
func TestListRecordingsBoundsFinerThanAMillisecond(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	at := f.today.Add(-24 * time.Hour)
	for i, s := range []string{"1ms", "2ms", "3ms"} {
		n := time.Duration(i+1) * time.Millisecond
		f.seed(t, s, at.Add(n), func(r *corerecordings.ChunkRow) { r.LastEventAt = r.FirstEventAt.Add(n) })
	}
	window := commonv1.TimeRange_builder{
		From: timestamppb.New(at.Add(1500 * time.Microsecond)), To: timestamppb.New(at.Add(2500 * time.Microsecond)),
	}.Build()
	if got, want := ids(f.list(t, recordingsv1.RecordingFilter_builder{TimeRange: window}.Build())), []string{uid("2ms")}; !reflect.DeepEqual(got, want) {
		t.Errorf("time range: got %v, want %v", got, want)
	}
	if got, want := ids(f.list(t, recordingsv1.RecordingFilter_builder{MinDuration: durationpb.New(1500 * time.Microsecond)}.Build())), []string{uid("3ms"), uid("2ms")}; !reflect.DeepEqual(got, want) {
		t.Errorf("minimum duration: got %v, want %v", got, want)
	}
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
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		got = append(got, ids(resp.Msg.GetRecordings())...)
		token = resp.Msg.GetNextPageToken()
		if token == "" {
			break
		}
	}
	if got, want := got, []string{uid("c"), uid("b"), uid("a")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestListRecordingsRefusesABadPageToken(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	for _, token := range []string{"not base64!", "e30", corerecordings.Cursor{SessionID: "not-a-uuid"}.Encode()} {
		_, err := f.srv.ListRecordings(asMember(), connect.NewRequest(recordingsv1.ListRecordingsRequest_builder{PageToken: proto.String(token)}.Build()))
		if got, want := codeOf(err), connect.CodeInvalidArgument; !reflect.DeepEqual(got, want) {
			t.Fatalf(token+": got %v, want %v", got, want)
		}
	}
}

func TestGetRecordingStreamsOldestFirst(t *testing.T) {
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

	resp, err := f.srv.GetRecording(asMember(), connect.NewRequest(recordingsv1.GetRecordingRequest_builder{SessionId: proto.String(uid("s1"))}.Build()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	streams := resp.Msg.GetStreams()
	if got := len(streams); got != 2 {
		t.Fatalf("len(streams) = %d, want %d", got, 2)
	}
	if got, want := streams[0].GetStreamId(), uid("s1/t1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := streams[0].GetChunkCount(), int32(2); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := streams[0].GetMaxSequenceNumber(), int32(1); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := streams[0].GetPageUrl(), "https://shop.example/home"; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := streams[1].GetStreamId(), uid("s1/t2"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestListRecordingChunksPagesAt4MiB(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	start := f.today.Add(-2 * time.Hour)
	const big = 3 << 19 // 1.5 MiB
	at := f.put(t, "recordings/1.gz", make([]byte, 3*big))
	for seq := range 3 {
		f.seed(t, "s1", start, at(uint32(seq), seq*big, big))
	}

	if got, want := f.chunkPages(t, "s1", "s1/t1", 0), [][]int32{{0, 1}, {2}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pages %v, want %v", got, want)
	}
}

func TestListRecordingChunksPagesByPageSize(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	start := f.today.Add(-2 * time.Hour)
	at := f.put(t, "recordings/1.gz", []byte("01234"))
	for seq := range 5 {
		f.seed(t, "s1", start, at(uint32(seq), seq, 1))
	}

	if got, want := f.chunkPages(t, "s1", "s1/t1", 2), [][]int32{{0, 1}, {2, 3}, {4}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pages %v, want %v", got, want)
	}
	// A page that ends exactly on the last chunk says there is no next one.
	if got, want := f.chunkPages(t, "s1", "s1/t1", 5), [][]int32{{0, 1, 2, 3, 4}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pages %v, want %v", got, want)
	}
}

func TestListRecordingChunksTakesIdsInCapitals(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	f.seed(t, "s1", f.today.Add(-2*time.Hour), f.put(t, "recordings/1.gz", []byte("a"))(0, 0, 1))
	resp, err := f.srv.ListRecordingChunks(asMember(), connect.NewRequest(recordingsv1.ListRecordingChunksRequest_builder{
		SessionId: proto.String(strings.ToUpper(uid("s1"))), StreamId: proto.String(strings.ToUpper(uid("s1/t1"))),
	}.Build()))
	if err != nil {
		t.Fatalf("ListRecordingChunks: %v", err)
	}
	if got := len(resp.Msg.GetChunks()); got != 1 {
		t.Fatalf("%d chunks, want 1", got)
	}
}

// A token pages only the stream it came from.
func TestListRecordingChunksRefusesAnotherStreamsToken(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	token := corerecordings.ChunkCursor{SessionID: uid("s1"), StreamID: uid("s1/t1"), Seq: 1}.Encode()
	for name, tok := range map[string]string{"another stream's": token, "garbage": "not-a-token"} {
		_, err := f.srv.ListRecordingChunks(asMember(), connect.NewRequest(recordingsv1.ListRecordingChunksRequest_builder{
			SessionId: proto.String(uid("s1")), StreamId: proto.String(uid("s1/t2")), PageToken: proto.String(tok),
		}.Build()))
		if got, want := codeOf(err), connect.CodeInvalidArgument; got != want {
			t.Errorf("%s token: code %v, want %v", name, got, want)
		}
	}
}

func TestStorageReadsWithoutStorage(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, false)

	_, err := f.srv.ListRecordingChunks(asMember(), connect.NewRequest(recordingsv1.ListRecordingChunksRequest_builder{
		SessionId: proto.String(uid("s1")), StreamId: proto.String(uid("t1")),
	}.Build()))
	if got, want := codeOf(err), connect.CodeFailedPrecondition; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	status, err := f.srv.GetRecordingStatus(asMember(), connect.NewRequest(&recordingsv1.GetRecordingStatusRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.Msg.GetAvailable() {
		t.Fatalf("want false: status.Msg.GetAvailable()")
	}
	if got, want := status.Msg.GetReason(), recordingsv1.UnavailableReason_UNAVAILABLE_REASON_NO_STORAGE; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if status.Msg.HasRetentionDays() {
		t.Fatalf("recordings are kept for %d days with nowhere to keep them", status.Msg.GetRetentionDays())
	}
}

func TestStatusReportsOrgNotEnabledAndUsage(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	off := newFixture(t, entitlement.Entitlement{BillingEnabled: true, RecordingsDays: 30}, true)
	status, err := off.srv.GetRecordingStatus(asMember(), connect.NewRequest(&recordingsv1.GetRecordingStatusRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.Msg.GetAvailable() {
		t.Fatalf("want false: status.Msg.GetAvailable()")
	}
	if got, want := status.Msg.GetReason(), recordingsv1.UnavailableReason_UNAVAILABLE_REASON_ORG_NOT_ENABLED; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// Those it made while it could are still there.
	if got := status.Msg.GetRetentionDays(); got != 30 {
		t.Fatalf("retention_days = %d, want 30", got)
	}

	// With billing off there is no org limit, which mustn't read as a limit of 0.
	noBilling := newFixture(t, entitlement.Entitlement{}, true)
	status, err = noBilling.srv.GetRecordingStatus(asMember(), connect.NewRequest(&recordingsv1.GetRecordingStatusRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !status.Msg.GetAvailable() || status.Msg.HasOrgMonthlyLimit() {
		t.Fatalf("with billing off: %v, want available with no org limit", status.Msg)
	}

	limit := int64(20_000)
	on := newFixture(t, entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit, RecordingsDays: 365}, true)
	at := on.today.Add(-24 * time.Hour)
	on.seed(t, "s1", at, nil)
	on.seed(t, "s2", at.Add(time.Hour), func(r *corerecordings.ChunkRow) { r.Bot = 1 })
	status, err = on.srv.GetRecordingStatus(asMember(), connect.NewRequest(&recordingsv1.GetRecordingStatusRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !status.Msg.GetAvailable() {
		t.Fatalf("want true: status.Msg.GetAvailable()")
	}
	if got, want := status.Msg.GetOrgMonthlyLimit(), int64(20_000); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := status.Msg.GetRetentionDays(); got != 365 {
		t.Fatalf("retention_days = %d, want 365", got)
	}
	if got, want := status.Msg.GetProjectRecordingCount(), int32(2); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := status.Msg.GetOrgRecordingCount(), int32(2); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := status.Msg.GetProjectFlaggedRecordingCount(), int32(1); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestEstimateRecordingsCountsConsentedWebSessionsOfTheMinimum(t *testing.T) {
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
		// one page, and a payment that fails later: passive, so it doesn't make the visit longer
		testutil.Event{EventID: uid("e11"), ProjectID: "proj1", DistinctID: "u5", Kind: "page_view", SessionID: uid("paid"), Auto: web, OccurTime: at},
		testutil.Event{EventID: uid("e12"), ProjectID: "proj1", DistinctID: "u5", Kind: "payment_failed", SessionID: uid("paid"), Auto: web, OccurTime: at.Add(time.Minute)},
		// long enough without its passive event, whose bot tag makes the whole session a bot's too
		testutil.Event{EventID: uid("e13"), ProjectID: "proj1", DistinctID: "u6", Kind: "page_view", SessionID: uid("pushed"), Auto: web, OccurTime: at},
		testutil.Event{EventID: uid("e14"), ProjectID: "proj1", DistinctID: "u6", Kind: "notification_received", SessionID: uid("pushed"), Auto: map[string]string{"$platform": "web", "$bot": "true"}, OccurTime: at.Add(10 * time.Second)},
		testutil.Event{EventID: uid("e15"), ProjectID: "proj1", DistinctID: "u6", Kind: "click", SessionID: uid("pushed"), Auto: web, OccurTime: at.Add(time.Minute)},
	)

	resp, err := f.srv.EstimateRecordings(asMember(), connect.NewRequest(&recordingsv1.EstimateRecordingsRequest{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := resp.Msg.GetRecentSessionCount(), int32(1); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// Another project holding the very same session and stream ids shows through no
// read: every query is scoped by the caller's project.
func TestReadsKeepToTheCallersProject(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	start := f.today.Add(-2 * time.Hour)
	f.seed(t, "s1", start, f.put(t, "recordings/mine.gz", []byte("mine"))(0, 0, 4))
	theirsAt := f.put(t, "recordings/theirs.gz", []byte("theirs"))
	for seq := range uint32(2) {
		f.seed(t, "s1", start, func(r *corerecordings.ChunkRow) {
			theirsAt(seq, 0, 6)(r)
			r.ProjectID, r.OrgID = "proj2", "org2"
			r.DistinctID, r.PageURL = "user-other", "https://other.example/"
		})
	}

	all := f.list(t, nil)
	if len(all) != 1 || all[0].GetDistinctId() != "user-s1" {
		t.Fatalf("list = %v, want proj1's session alone", all)
	}
	if theirs := f.list(t, recordingsv1.RecordingFilter_builder{DistinctId: proto.String("user-other")}.Build()); len(theirs) != 0 {
		t.Fatalf("list by proj2's distinct id = %v, want nothing", ids(theirs))
	}

	got, err := f.srv.GetRecording(asMember(), connect.NewRequest(recordingsv1.GetRecordingRequest_builder{
		SessionId: proto.String(uid("s1"))}.Build()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	streams := got.Msg.GetStreams()
	if len(streams) != 1 || streams[0].GetChunkCount() != 1 || streams[0].GetPageUrl() != "https://shop.example/home" {
		t.Fatalf("streams = %v, want proj1's one chunk", streams)
	}

	chunks, err := f.srv.ListRecordingChunks(asMember(), connect.NewRequest(recordingsv1.ListRecordingChunksRequest_builder{
		SessionId: proto.String(uid("s1")), StreamId: proto.String(uid("s1/t1")),
	}.Build()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c := chunks.Msg.GetChunks(); len(c) != 1 || string(c[0].GetData()) != "mine" {
		t.Fatalf("chunks = %v, want proj1's one chunk", c)
	}
}

// Chunks whose file went after their rows were read (an erasure or retention between
// the two) are skipped, and the rest still come. With no file left, the page is an
// error: an empty one would play as a recording with nothing in it.
func TestListRecordingChunksWithoutTheirFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	start := f.today.Add(-2 * time.Hour)
	gone := func(seq uint32) func(*corerecordings.ChunkRow) {
		return func(r *corerecordings.ChunkRow) { r.Seq, r.Object = seq, "recordings/gone.gz" }
	}
	f.seed(t, "s1", start, f.put(t, "recordings/1.gz", []byte("a"))(0, 0, 1))
	f.seed(t, "s1", start, gone(1))
	f.seed(t, "s1", start, f.put(t, "recordings/3.gz", []byte("c"))(2, 0, 1))
	if got, want := f.chunkPages(t, "s1", "s1/t1", 0), [][]int32{{0, 2}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pages %v, want %v", got, want)
	}

	f.seed(t, "s2", start, gone(0))
	_, err := f.srv.ListRecordingChunks(asMember(), connect.NewRequest(recordingsv1.ListRecordingChunksRequest_builder{
		SessionId: proto.String(uid("s2")), StreamId: proto.String(uid("s2/t1")),
	}.Build()))
	if got, want := codeOf(err), connect.CodeInternal; got != want {
		t.Fatalf("with no file left: code %v, want %v", got, want)
	}
}

// chunkPages follows next_page_token through a stream and returns each page's seqs.
func (f *fixture) chunkPages(t *testing.T, session, stream string, pageSize int32) [][]int32 {
	t.Helper()
	var pages [][]int32
	token := ""
	for range 20 {
		resp, err := f.srv.ListRecordingChunks(asMember(), connect.NewRequest(recordingsv1.ListRecordingChunksRequest_builder{
			SessionId: proto.String(uid(session)), StreamId: proto.String(uid(stream)),
			PageSize: proto.Int32(pageSize), PageToken: proto.String(token),
		}.Build()))
		if err != nil {
			t.Fatalf("ListRecordingChunks: %v", err)
		}
		var seqs []int32
		for _, c := range resp.Msg.GetChunks() {
			seqs = append(seqs, c.GetSequenceNumber())
		}
		pages = append(pages, seqs)
		if token = resp.Msg.GetNextPageToken(); token == "" {
			return pages
		}
	}
	t.Fatalf("no last page after 20: %v", pages)
	return nil
}

// A session is readable only once one of its chunks counted: below the project's
// minimum, or never recorded, both reads answer NOT_FOUND. A session in progress
// opens once a later chunk takes it past the minimum, earlier chunks included.
func TestRecordingReadsWaitForTheMinimum(t *testing.T) {
	if testing.Short() {
		t.Skip("needs containers")
	}
	f := newFixture(t, entitlement.Entitlement{}, true)
	start := f.today.Add(-2 * time.Hour)
	getRecording := func(session string) (*connect.Response[recordingsv1.GetRecordingResponse], error) {
		return f.srv.GetRecording(asMember(), connect.NewRequest(recordingsv1.GetRecordingRequest_builder{
			SessionId: proto.String(uid(session))}.Build()))
	}
	listChunks := func(session string) (*connect.Response[recordingsv1.ListRecordingChunksResponse], error) {
		return f.srv.ListRecordingChunks(asMember(), connect.NewRequest(recordingsv1.ListRecordingChunksRequest_builder{
			SessionId: proto.String(uid(session)), StreamId: proto.String(uid(session + "/t1"))}.Build()))
	}
	notFound := func(stage string) {
		t.Helper()
		for _, session := range []string{"s1", "never-recorded"} {
			if _, err := getRecording(session); codeOf(err) != connect.CodeNotFound {
				t.Fatalf("%s: GetRecording(%s) = %v, want NOT_FOUND", stage, session, err)
			}
			if _, err := listChunks(session); codeOf(err) != connect.CodeNotFound {
				t.Fatalf("%s: ListRecordingChunks(%s) = %v, want NOT_FOUND", stage, session, err)
			}
		}
	}

	at := f.put(t, "recordings/1.gz", []byte("01"))
	f.seed(t, "s1", start, func(r *corerecordings.ChunkRow) {
		at(0, 0, 1)(r)
		r.Counted = 0
	})
	notFound("below the minimum")

	f.seed(t, "s1", start, at(1, 1, 1))
	got, err := getRecording("s1")
	if err != nil {
		t.Fatalf("GetRecording past the minimum: %v", err)
	}
	if streams := got.Msg.GetStreams(); len(streams) != 1 || streams[0].GetChunkCount() != 2 {
		t.Fatalf("streams = %v, want one stream of both chunks", streams)
	}
	if got, want := f.chunkPages(t, "s1", "s1/t1", 0), [][]int32{{0, 1}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pages %v, want %v", got, want)
	}
	if _, err := getRecording("never-recorded"); codeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetRecording(never-recorded) = %v, want NOT_FOUND", err)
	}
}
