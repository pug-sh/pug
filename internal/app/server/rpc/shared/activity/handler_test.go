package activity

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/core/events"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	"github.com/pug-sh/pug/internal/core/recordings"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ctxWithProject returns a context carrying a project-only principal.
func ctxWithProject(ctx context.Context) context.Context {
	return authn.SetInfo(ctx, &rpc.Principal{
		AuthType: rpc.AuthTypePrivateKey,
		Project:  &dbread.Project{},
	})
}

// The pickers ask through the insights service, under its limits.
func TestAPickerAtItsLimitSaysSo(t *testing.T) {
	s := &server{insightsService: coreinsights.NewService(coreinsights.NewExecutor(insightstest.OverMemory{}), insightstest.NoRedis())}
	ctx := ctxWithProject(t.Context())
	for name, ask := range map[string]func() error{
		"GetFilterSchema": func() error {
			_, err := s.GetFilterSchema(ctx, connect.NewRequest(&commonv1.GetFilterSchemaRequest{}))
			return err
		},
		"GetPropertyValues": func() error {
			_, err := s.GetPropertyValues(ctx, connect.NewRequest(activityv1.GetPropertyValuesRequest_builder{
				PropertyKey: proto.String("plan"), Source: commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM.Enum(),
			}.Build()))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ae, ok := errors.AsType[*apperr.Error](ask())
			if !ok || ae.Code() != connect.CodeResourceExhausted || ae.Reason() != "QUERY_TOO_MUCH_MEMORY" || ae.Message() != insightstest.PickerTooMuchMemory {
				t.Errorf("err = %v, want QUERY_TOO_MUCH_MEMORY: %s", ae, insightstest.PickerTooMuchMemory)
			}
		})
	}
}

func TestMapToStruct(t *testing.T) {
	t.Run("converts typed map to struct", func(t *testing.T) {
		m := map[string]any{"$country": "US", "plan": "pro", "$verified_bot": true, "$bot_score": int64(5)}
		s, err := mapToStruct(m)
		if err != nil {
			t.Fatalf("mapToStruct: %v", err)
		}
		if s.Fields["$country"].GetStringValue() != "US" {
			t.Errorf("expected $country=US, got %v", s.Fields["$country"])
		}
		if s.Fields["plan"].GetStringValue() != "pro" {
			t.Errorf("expected plan=pro, got %v", s.Fields["plan"])
		}
		if !s.Fields["$verified_bot"].GetBoolValue() {
			t.Errorf("expected $verified_bot=true, got %v", s.Fields["$verified_bot"])
		}
		if got := s.Fields["$bot_score"].GetNumberValue(); got != 5 {
			t.Errorf("expected $bot_score=5, got %v", got)
		}
	})

	t.Run("empty map returns empty struct", func(t *testing.T) {
		s, err := mapToStruct(map[string]any{})
		if err != nil {
			t.Fatalf("mapToStruct: %v", err)
		}
		if len(s.Fields) != 0 {
			t.Errorf("expected 0 fields, got %d", len(s.Fields))
		}
	})

	t.Run("nil map returns empty struct", func(t *testing.T) {
		s, err := mapToStruct(nil)
		if err != nil {
			t.Fatalf("mapToStruct: %v", err)
		}
		// structpb.NewStruct with empty map returns a valid struct
		if s == nil {
			t.Error("expected non-nil struct for nil map")
		}
	})
}

func TestMapToStruct_AllValuesAreStrings(t *testing.T) {
	// Verify that all values in the output are protobuf string values,
	// not some other type.
	m := map[string]any{"key": "value"}
	s, err := mapToStruct(m)
	if err != nil {
		t.Fatalf("mapToStruct: %v", err)
	}
	v := s.Fields["key"]
	if _, ok := v.Kind.(*structpb.Value_StringValue); !ok {
		t.Errorf("expected StringValue, got %T", v.Kind)
	}
}

func TestGetActivityFeed_InvalidPageToken(t *testing.T) {
	s := &server{}
	req := connect.NewRequest(activityv1.GetActivityFeedRequest_builder{
		PageToken: proto.String("!!!not-valid-base64!!!"),
	}.Build())
	// Inject a project principal so we reach the page-token decode path.
	ctx := ctxWithProject(context.Background())
	_, err := s.GetActivityFeed(ctx, req)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("want *apperr.Error, got %T: %v", err, err)
	}
	if ae.Code() != connect.CodeInvalidArgument {
		t.Errorf("want CodeInvalidArgument, got %v", ae.Code())
	}
	if ae.Reason() != apperr.ReasonInvalidPageToken {
		t.Errorf("want reason %q, got %q", apperr.ReasonInvalidPageToken, ae.Reason())
	}
}

func TestGetEventExplorer_InvalidPageToken(t *testing.T) {
	s := &server{}
	ctx := ctxWithProject(context.Background())
	asc := activityv1.EventExplorerSortDirection_EVENT_EXPLORER_SORT_DIRECTION_ASCENDING
	desc := activityv1.EventExplorerSortDirection_EVENT_EXPLORER_SORT_DIRECTION_DESCENDING

	for _, tc := range []struct {
		name      string
		token     string
		direction activityv1.EventExplorerSortDirection
	}{
		{"malformed", "!!!not-valid-base64!!!", desc},
		{"newest-first token, oldest first", mustEventToken(t, false), asc},
		{"oldest-first token, newest first", mustEventToken(t, true), desc},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.GetEventExplorer(ctx, connect.NewRequest(activityv1.GetEventExplorerRequest_builder{
				PageToken:     proto.String(tc.token),
				SortDirection: tc.direction.Enum(),
			}.Build()))
			assertInvalidPageToken(t, err)
		})
	}
}

// The feed reads newest first only, so the explorer's oldest-first token is
// refused rather than seeking the wrong way.
func TestGetActivityFeed_OldestFirstPageToken(t *testing.T) {
	s := &server{}
	_, err := s.GetActivityFeed(ctxWithProject(context.Background()), connect.NewRequest(activityv1.GetActivityFeedRequest_builder{
		DistinctId: proto.String("user-1"),
		PageToken:  proto.String(mustEventToken(t, true)),
	}.Build()))
	assertInvalidPageToken(t, err)
}

func mustEventToken(t *testing.T, ascending bool) string {
	t.Helper()
	c := &events.EventCursor{OccurTime: time.Date(2026, 3, 26, 12, 0, 0, 0, time.UTC), EventID: uuid.NewString(), Ascending: ascending}
	token, err := c.Encode()
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	return token
}

func assertInvalidPageToken(t *testing.T, err error) {
	t.Helper()
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("want *apperr.Error, got %T: %v", err, err)
	}
	if ae.Code() != connect.CodeInvalidArgument {
		t.Errorf("want CodeInvalidArgument, got %v", ae.Code())
	}
	if ae.Reason() != apperr.ReasonInvalidPageToken {
		t.Errorf("want reason %q, got %q", apperr.ReasonInvalidPageToken, ae.Reason())
	}
}

// Pins the direction through encode, response, decode and seek: dropping it
// from the request mapping or the token fails here.
func TestGetEventExplorer_OldestFirstPageTokenRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	const projectID = "proj-explorer-asc"
	oldest := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	var want []string
	for i := range 3 {
		id := uuid.NewString()
		want = append(want, id)
		testutil.InsertEvent(ctx, t, ch.Conn, id, projectID, "user-1", "page_view", uuid.NewString(),
			map[string]string{}, map[string]string{}, oldest.Add(time.Duration(i)*time.Millisecond))
	}

	srv := NewServer(ch.Conn, nil, dbread.New(pg.PgRO))
	reqCtx := authn.SetInfo(ctx, &rpc.Principal{
		AuthType: rpc.AuthTypePrivateKey,
		Project:  &dbread.Project{ID: projectID},
	})

	var got []string
	token := ""
	for page := 0; ; page++ {
		if page > 3 {
			t.Fatal("pagination did not terminate")
		}
		resp, err := srv.GetEventExplorer(reqCtx, connect.NewRequest(activityv1.GetEventExplorerRequest_builder{
			PageSize:      proto.Int32(1),
			PageToken:     proto.String(token),
			SortDirection: activityv1.EventExplorerSortDirection_EVENT_EXPLORER_SORT_DIRECTION_ASCENDING.Enum(),
		}.Build()))
		if err != nil {
			t.Fatalf("GetEventExplorer page %d: %v", page, err)
		}
		for _, e := range resp.Msg.GetEvents() {
			got = append(got, e.GetEventId())
		}
		token = resp.Msg.GetNextPageToken()
		if token == "" {
			break
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("paged %q, want oldest first %q", got, want)
	}
}

func TestGetProfileSessions_InvalidPageToken(t *testing.T) {
	s := &server{}
	ctx := ctxWithProject(context.Background())

	for _, tc := range []struct {
		name  string
		token string
		sort  activityv1.ProfileSessionSort
	}{
		{"malformed", "!!!not-valid-base64!!!", activityv1.ProfileSessionSort_PROFILE_SESSION_SORT_STARTED_AT},
		{"issued for another sort", mustSessionToken(t, events.ProfileSessionSortStartedAt),
			activityv1.ProfileSessionSort_PROFILE_SESSION_SORT_DURATION},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.GetProfileSessions(ctx, connect.NewRequest(activityv1.GetProfileSessionsRequest_builder{
				DistinctId: proto.String("user-1"),
				PageToken:  proto.String(tc.token),
				Sort:       tc.sort.Enum(),
			}.Build()))
			var ae *apperr.Error
			if !errors.As(err, &ae) {
				t.Fatalf("want *apperr.Error, got %T: %v", err, err)
			}
			if ae.Code() != connect.CodeInvalidArgument {
				t.Errorf("want CodeInvalidArgument, got %v", ae.Code())
			}
			if ae.Reason() != apperr.ReasonInvalidPageToken {
				t.Errorf("want reason %q, got %q", apperr.ReasonInvalidPageToken, ae.Reason())
			}
		})
	}
}

func mustSessionToken(t *testing.T, sort events.ProfileSessionSort) string {
	t.Helper()
	c := &events.ProfileSessionCursor{Sort: sort, Value: 1, SessionID: uuid.NewString()}
	token, err := c.Encode()
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	return token
}

func TestGetProfileSessions_Unauthenticated(t *testing.T) {
	s := &server{}
	_, err := s.GetProfileSessions(context.Background(), connect.NewRequest(&activityv1.GetProfileSessionsRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

// Enumerating the enum descriptor is what makes the next sort added to the proto
// fail here rather than silently ordering by started_at in production.
func TestProfileSessionSort_MapsEveryProtoValue(t *testing.T) {
	values := activityv1.ProfileSessionSort(0).Descriptor().Values()
	seen := make(map[events.ProfileSessionSort]string, values.Len())
	for i := range values.Len() {
		value := values.Get(i)
		mode := activityv1.ProfileSessionSort(value.Number())
		if mode == activityv1.ProfileSessionSort_PROFILE_SESSION_SORT_UNSPECIFIED {
			continue
		}
		got := profileSessionSort(mode)
		if got == events.ProfileSessionSortStartedAt && mode != activityv1.ProfileSessionSort_PROFILE_SESSION_SORT_STARTED_AT {
			t.Errorf("profileSessionSort(%s) fell through to %q; add it to the switch", value.Name(), got)
			continue
		}
		if prev, dup := seen[got]; dup {
			t.Errorf("profileSessionSort(%s) and (%s) both map to %q", value.Name(), prev, got)
		}
		seen[got] = string(value.Name())
	}
	if len(seen) != values.Len()-1 {
		t.Errorf("mapped %d sorts, want %d", len(seen), values.Len()-1)
	}
}

func TestExplorerSort_MapsEveryProtoValue(t *testing.T) {
	values := activityv1.EventExplorerSort(0).Descriptor().Values()
	seen := make(map[events.ExplorerSort]string, values.Len())
	for i := range values.Len() {
		value := values.Get(i)
		sort := activityv1.EventExplorerSort(value.Number())
		if sort == activityv1.EventExplorerSort_EVENT_EXPLORER_SORT_UNSPECIFIED {
			if got := explorerSort(sort); got != events.ExplorerSortTime {
				t.Errorf("an unset sort maps to %q, want time", got)
			}
			continue
		}
		got := explorerSort(sort)
		if got == events.ExplorerSortTime && sort != activityv1.EventExplorerSort_EVENT_EXPLORER_SORT_TIME {
			t.Errorf("explorerSort(%s) fell through to time; add it to the switch", value.Name())
			continue
		}
		if prev, dup := seen[got]; dup {
			t.Errorf("explorerSort(%s) and (%s) both map to %q", value.Name(), prev, got)
		}
		seen[got] = string(value.Name())
	}
	if len(seen) != values.Len()-1 {
		t.Errorf("mapped %d sorts, want %d", len(seen), values.Len()-1)
	}
}

// Pins the sort, its direction and its property through the handler: a
// handler that drops one of them passes every core test.
func TestGetEventExplorer_SortReachesTheReader(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	// Newest first, these list a, c, b; no sort below lists them so.
	const projectID = "proj-explorer-sort"
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	kinds := map[string]string{}
	for i, e := range []struct{ kind, country string }{{"b", "IN"}, {"c", "US"}, {"a", "DE"}} {
		id := uuid.NewString()
		kinds[id] = e.kind
		testutil.InsertEvent(ctx, t, ch.Conn, id, projectID, "user-1", e.kind, uuid.NewString(),
			map[string]string{"$country": e.country}, nil, base.Add(time.Duration(i)*time.Minute))
	}

	srv := NewServer(ch.Conn, nil, dbread.New(pg.PgRO))
	reqCtx := authn.SetInfo(ctx, &rpc.Principal{
		AuthType: rpc.AuthTypePrivateKey,
		Project:  &dbread.Project{ID: projectID},
	})

	for _, tc := range []struct {
		name string
		req  *activityv1.GetEventExplorerRequest
		want []string
	}{
		{"event name, ascending", activityv1.GetEventExplorerRequest_builder{
			Sort:          activityv1.EventExplorerSort_EVENT_EXPLORER_SORT_KIND.Enum(),
			SortDirection: activityv1.EventExplorerSortDirection_EVENT_EXPLORER_SORT_DIRECTION_ASCENDING.Enum(),
			PageSize:      proto.Int32(2),
		}.Build(), []string{"a", "b"}},
		{"country, descending", activityv1.GetEventExplorerRequest_builder{
			Sort: activityv1.EventExplorerSort_EVENT_EXPLORER_SORT_PROPERTY.Enum(),
			SortProperty: activityv1.EventExplorerSortProperty_builder{
				Property: proto.String("$country"),
				Source:   commonv1.PropertySource_PROPERTY_SOURCE_AUTO.Enum(),
			}.Build(),
			PageSize: proto.Int32(2),
		}.Build(), []string{"c", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := srv.GetEventExplorer(reqCtx, connect.NewRequest(tc.req))
			if err != nil {
				t.Fatalf("GetEventExplorer: %v", err)
			}
			if resp.Msg.GetNextPageToken() != "" {
				t.Error("a sorted order returned a page token")
			}
			var got []string
			for _, e := range resp.Msg.GetEvents() {
				got = append(got, kinds[e.GetEventId()])
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGetActivityHeatmap_Unauthenticated(t *testing.T) {
	s := &server{}
	_, err := s.GetActivityHeatmap(context.Background(), connect.NewRequest(&activityv1.GetActivityHeatmapRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

func TestGetProfileStats_Unauthenticated(t *testing.T) {
	s := &server{}
	_, err := s.GetProfileStats(context.Background(), connect.NewRequest(&activityv1.GetProfileStatsRequest{}))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeUnauthenticated {
		t.Fatalf("want unauthenticated apperr, got %v (%T)", err, err)
	}
}

// TestIncludeBots_ReachesTheReader pins the proto field through the handler for all
// five activity RPCs. The core-layer toggle is covered by events.TestBotExclusion;
// what is untested without this is the plumbing: a handler that drops the field or
// hardcodes it passes every core test.
func TestIncludeBots_ReachesTheReader(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	projectID := "proj-activity-bots"
	const distinctID = "user-1"
	now := time.Now().UTC().Truncate(time.Second)

	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, distinctID, "page_view",
		uuid.NewString(), map[string]string{}, map[string]string{}, now.Add(-2*time.Hour))
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, distinctID, "page_view",
		uuid.NewString(), map[string]string{"$bot": "true", "$bot_reason": "user_agent"}, map[string]string{}, now.Add(-time.Hour))

	srv := NewServer(ch.Conn, nil, dbread.New(pg.PgRO))
	reqCtx := authn.SetInfo(ctx, &rpc.Principal{
		AuthType: rpc.AuthTypePrivateKey,
		Project:  &dbread.Project{ID: projectID},
	})
	timeRange := commonv1.TimeRange_builder{
		From: timestamppb.New(now.AddDate(0, 0, -1)),
		To:   timestamppb.New(now.Add(time.Hour)),
	}.Build()

	for _, tc := range []struct {
		name string
		want int64
		call func(includeBots bool) (int64, error)
	}{
		{"GetActivityFeed", 0, func(b bool) (int64, error) {
			resp, err := srv.GetActivityFeed(reqCtx, connect.NewRequest(activityv1.GetActivityFeedRequest_builder{
				DistinctId: proto.String(distinctID), TimeRange: timeRange, IncludeBots: proto.Bool(b),
			}.Build()))
			if err != nil {
				return 0, err
			}
			return int64(len(resp.Msg.GetEvents())), nil
		}},
		{"GetEventExplorer", 0, func(b bool) (int64, error) {
			resp, err := srv.GetEventExplorer(reqCtx, connect.NewRequest(activityv1.GetEventExplorerRequest_builder{
				TimeRange: timeRange, IncludeBots: proto.Bool(b),
			}.Build()))
			if err != nil {
				return 0, err
			}
			return int64(len(resp.Msg.GetEvents())), nil
		}},
		{"GetActivityHeatmap", 0, func(b bool) (int64, error) {
			resp, err := srv.GetActivityHeatmap(reqCtx, connect.NewRequest(activityv1.GetActivityHeatmapRequest_builder{
				DistinctId: proto.String(distinctID), TimeRange: timeRange, IncludeBots: proto.Bool(b),
			}.Build()))
			if err != nil {
				return 0, err
			}
			var total int64
			for _, d := range resp.Msg.GetDays() {
				total += d.GetCount()
			}
			return total, nil
		}},
		{"GetProfileSessions", 0, func(b bool) (int64, error) {
			resp, err := srv.GetProfileSessions(reqCtx, connect.NewRequest(activityv1.GetProfileSessionsRequest_builder{
				DistinctId: proto.String(distinctID), IncludeBots: proto.Bool(b),
			}.Build()))
			if err != nil {
				return 0, err
			}
			return int64(len(resp.Msg.GetSessions())), nil
		}},
		{"GetProfileStats", 0, func(b bool) (int64, error) {
			resp, err := srv.GetProfileStats(reqCtx, connect.NewRequest(activityv1.GetProfileStatsRequest_builder{
				DistinctId: proto.String(distinctID), IncludeBots: proto.Bool(b),
			}.Build()))
			if err != nil {
				return 0, err
			}
			return resp.Msg.GetStats().GetTotalEvents(), nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			excluded, err := tc.call(false)
			if err != nil {
				t.Fatalf("%s(include_bots=false): %v", tc.name, err)
			}
			if excluded != 1 {
				t.Errorf("%s with bots excluded = %d, want 1", tc.name, excluded)
			}
			included, err := tc.call(true)
			if err != nil {
				t.Fatalf("%s(include_bots=true): %v", tc.name, err)
			}
			if included != 2 {
				t.Errorf("%s with bots included = %d, want 2; the field is not reaching the reader", tc.name, included)
			}
		})
	}
}

// Pins encode, response, decode and seek. Without it, dropping the NextPageToken
// assignment in the handler fails nothing, the same shape as the bug this RPC fixes.
func TestGetProfileSessions_PageTokenRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)

	projectID := "proj-activity-sessions"
	const distinctID = "user-1"
	now := time.Now().UTC().Truncate(time.Second)

	want := make(map[string]bool, 3)
	for i := range 3 {
		sessionID := uuid.NewString()
		want[sessionID] = true
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, distinctID, "page_view",
			sessionID, map[string]string{}, map[string]string{}, now.Add(-time.Duration(i)*time.Hour))
	}

	srv := NewServer(ch.Conn, nil, dbread.New(pg.PgRO))
	reqCtx := authn.SetInfo(ctx, &rpc.Principal{
		AuthType: rpc.AuthTypePrivateKey,
		Project:  &dbread.Project{ID: projectID},
	})

	got := make(map[string]bool, 3)
	token := ""
	for page := 0; ; page++ {
		if page > 3 {
			t.Fatal("pagination did not terminate")
		}
		resp, err := srv.GetProfileSessions(reqCtx, connect.NewRequest(activityv1.GetProfileSessionsRequest_builder{
			DistinctId: proto.String(distinctID),
			PageSize:   proto.Int32(1),
			PageToken:  proto.String(token),
		}.Build()))
		if err != nil {
			t.Fatalf("GetProfileSessions page %d: %v", page, err)
		}
		for _, sess := range resp.Msg.GetSessions() {
			got[sess.GetSessionId()] = true
		}
		token = resp.Msg.GetNextPageToken()
		if token == "" {
			break
		}
	}
	if len(got) != len(want) {
		t.Fatalf("paged %d sessions, want %d", len(got), len(want))
	}
	for id := range want {
		if !got[id] {
			t.Errorf("session %s never returned", id)
		}
	}
}

func TestGetProfileSessionsCarriesTheRecordingMark(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	pg := testutil.SetupPostgres(t)
	ch := testutil.SetupClickHouse(t)
	const projectID, distinctID = "proj-activity-recorded", "user-1"
	now := time.Now().UTC().Truncate(time.Second)
	sessionID := uuid.NewString()
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, distinctID, "page_view",
		sessionID, map[string]string{}, map[string]string{}, now)
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if err := recordings.InsertChunks(ctx, ch.Conn, []recordings.ChunkRow{{
		ProjectID: projectID, OrgID: "org-1", SessionDay: day, SessionID: sessionID, StreamID: uuid.NewString(),
		DistinctID: distinctID, SessionStartedAt: now, StreamStartedAt: now, FirstEventAt: now, LastEventAt: now.Add(time.Minute),
		Platform: "web", Trigger: "share", Counted: 1, ReceivedAt: now,
	}}); err != nil {
		t.Fatalf("insert recording chunk: %v", err)
	}

	srv := NewServer(ch.Conn, nil, dbread.New(pg.PgRO))
	reqCtx := authn.SetInfo(ctx, &rpc.Principal{AuthType: rpc.AuthTypePrivateKey, Project: &dbread.Project{ID: projectID}})
	resp, err := srv.GetProfileSessions(reqCtx, connect.NewRequest(activityv1.GetProfileSessionsRequest_builder{DistinctId: proto.String(distinctID)}.Build()))
	if err != nil {
		t.Fatalf("GetProfileSessions: %v", err)
	}
	if got := resp.Msg.GetSessions(); len(got) != 1 || !got[0].GetRecorded() {
		t.Fatalf("sessions: got %v, want one recorded", got)
	}
}
