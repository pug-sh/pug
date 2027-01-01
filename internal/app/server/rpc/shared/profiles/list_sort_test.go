package profiles

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/core/insights"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	profilesv1connect "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// profileListSort is where the requested sort becomes the query's ordering
// column. A wrong arm serves another column's order under the requested header.
func TestProfileListSort(t *testing.T) {
	for _, tc := range []struct {
		in   profilesv1.ProfileListSort
		want coreprofiles.ListSort
	}{
		{profilesv1.ProfileListSort_PROFILE_LIST_SORT_UNSPECIFIED, coreprofiles.ListSortCreateTime},
		{profilesv1.ProfileListSort_PROFILE_LIST_SORT_CREATE_TIME, coreprofiles.ListSortCreateTime},
		{profilesv1.ProfileListSort_PROFILE_LIST_SORT_FIRST_SEEN, coreprofiles.ListSortFirstSeen},
		{profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_SEEN, coreprofiles.ListSortLastSeen},
		{profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_PASSIVE_EVENT, coreprofiles.ListSortLastPassiveEvent},
		{profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_EVENT, coreprofiles.ListSortLastEvent},
		{profilesv1.ProfileListSort_PROFILE_LIST_SORT_PAGEVIEWS, coreprofiles.ListSortPageviews},
		{profilesv1.ProfileListSort_PROFILE_LIST_SORT_TOTAL_EVENTS, coreprofiles.ListSortTotalEvents},
		{profilesv1.ProfileListSort_PROFILE_LIST_SORT_SESSIONS, coreprofiles.ListSortSessions},
		{profilesv1.ProfileListSort_PROFILE_LIST_SORT_PROPERTY, coreprofiles.ListSortProperty},
		{profilesv1.ProfileListSort_PROFILE_LIST_SORT_EVENT, coreprofiles.ListSortEventCount},
	} {
		if got := profileListSort(tc.in); got != tc.want {
			t.Errorf("profileListSort(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// sortProperty builds a request's sort property.
func sortProperty(name string, source commonv1.PropertySource) *profilesv1.ProfileListSortProperty {
	return profilesv1.ProfileListSortProperty_builder{Property: proto.String(name), Source: source.Enum()}.Build()
}

// profileListOrder is where the request becomes the list's order. An unset
// direction is descending, the only order clients had before they could pick
// one, and a property keeps the source it was asked for. An event sorts by its
// measure when it has one, and else by how often.
func TestProfileListOrder(t *testing.T) {
	lastSeen := profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_SEEN.Enum()
	propertySort := profilesv1.ProfileListSort_PROFILE_LIST_SORT_PROPERTY.Enum()
	eventSort := profilesv1.ProfileListSort_PROFILE_LIST_SORT_EVENT.Enum()
	for _, tc := range []struct {
		name string
		req  *profilesv1.ListRequest
		want coreprofiles.ListOrder
	}{
		{"default", &profilesv1.ListRequest{}, coreprofiles.ListOrder{Sort: coreprofiles.ListSortCreateTime}},
		{"descending", profilesv1.ListRequest_builder{
			Sort:          lastSeen,
			SortDirection: profilesv1.ProfileListSortDirection_PROFILE_LIST_SORT_DIRECTION_DESCENDING.Enum(),
		}.Build(), coreprofiles.ListOrder{Sort: coreprofiles.ListSortLastSeen}},
		{"ascending", profilesv1.ListRequest_builder{
			Sort:          lastSeen,
			SortDirection: profilesv1.ProfileListSortDirection_PROFILE_LIST_SORT_DIRECTION_ASCENDING.Enum(),
		}.Build(), coreprofiles.ListOrder{Sort: coreprofiles.ListSortLastSeen, Ascending: true}},
		{"trait", profilesv1.ListRequest_builder{
			Sort: propertySort, SortProperty: sortProperty("plan.tier", commonv1.PropertySource_PROPERTY_SOURCE_PROFILE),
		}.Build(), coreprofiles.ListOrder{
			Sort:     coreprofiles.ListSortProperty,
			Property: coreprofiles.ListProperty{Name: "plan.tier", Source: coreprofiles.PropertySourceProfile},
		}},
		{"auto property", profilesv1.ListRequest_builder{
			Sort: propertySort, SortProperty: sortProperty("$country", commonv1.PropertySource_PROPERTY_SOURCE_AUTO),
		}.Build(), coreprofiles.ListOrder{
			Sort:     coreprofiles.ListSortProperty,
			Property: coreprofiles.ListProperty{Name: "$country", Source: coreprofiles.PropertySourceAuto},
		}},
		{"event", profilesv1.ListRequest_builder{
			Sort: eventSort, EventCondition: didOn("purchase", 7, nil),
		}.Build(), coreprofiles.ListOrder{Sort: coreprofiles.ListSortEventCount}},
		{"event with a measure", profilesv1.ListRequest_builder{
			Sort: eventSort, EventCondition: didOn("purchase", 7, sumOf("amount")),
		}.Build(), coreprofiles.ListOrder{Sort: coreprofiles.ListSortEventValue}},
		{"another column of a list by event", profilesv1.ListRequest_builder{
			Sort: lastSeen, EventCondition: didOn("purchase", 7, sumOf("amount")),
		}.Build(), coreprofiles.ListOrder{Sort: coreprofiles.ListSortLastSeen}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := profileListOrder(tc.req)
			if err != nil {
				t.Fatalf("profileListOrder: %v", err)
			}
			if got != tc.want {
				t.Fatalf("order = %+v, want %+v", got, tc.want)
			}
		})
	}

	_, err := profileListOrder(profilesv1.ListRequest_builder{
		Sort: propertySort, SortProperty: sortProperty("$pathname", commonv1.PropertySource_PROPERTY_SOURCE_AUTO),
	}.Build())
	if !errors.Is(err, coreprofiles.ErrInvalidListOrder) {
		t.Fatalf("$pathname: want ErrInvalidListOrder, got %v", err)
	}
}

// A token's seek values are keys in the order it was issued under. Seeking
// another order on them would skip or repeat people, so the handler refuses a
// token from any other order before it reads anything: another column, the
// other direction, or another property, even one of the same name from the
// other source.
func TestList_RejectsTokenFromAnotherSort(t *testing.T) {
	lastSeen := profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_SEEN.Enum()
	propertySort := profilesv1.ProfileListSort_PROFILE_LIST_SORT_PROPERTY.Enum()
	for _, tc := range []struct {
		name  string
		token coreprofiles.ListOrder
		req   *profilesv1.ListRequest
	}{
		{
			"sort",
			coreprofiles.ListOrder{Sort: coreprofiles.ListSortLastSeen},
			profilesv1.ListRequest_builder{Sort: profilesv1.ProfileListSort_PROFILE_LIST_SORT_FIRST_SEEN.Enum()}.Build(),
		},
		{
			"direction",
			coreprofiles.ListOrder{Sort: coreprofiles.ListSortLastSeen, Ascending: true},
			profilesv1.ListRequest_builder{Sort: lastSeen}.Build(),
		},
		{
			"property",
			coreprofiles.ListOrder{
				Sort:     coreprofiles.ListSortProperty,
				Property: coreprofiles.ListProperty{Name: "plan", Source: coreprofiles.PropertySourceProfile},
			},
			profilesv1.ListRequest_builder{Sort: propertySort, SortProperty: sortProperty("tier", commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)}.Build(),
		},
		{
			"property source",
			coreprofiles.ListOrder{
				Sort:     coreprofiles.ListSortProperty,
				Property: coreprofiles.ListProperty{Name: "$country", Source: coreprofiles.PropertySourceAuto},
			},
			profilesv1.ListRequest_builder{Sort: propertySort, SortProperty: sortProperty("$country", commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)}.Build(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token, err := profileListCursor{Order: tc.token, Key: coreprofiles.ListKey{ID: "anon-1", HasValue: true}}.encode()
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			tc.req.SetPageToken(token)

			s := NewServer(coreprofiles.NewService(nil, nil), nil)
			err = s.List(authCtx("proj_1"), connect.NewRequest(tc.req), nil)
			var ae *apperr.Error
			if !errors.As(err, &ae) || ae.Code() != connect.CodeInvalidArgument {
				t.Fatalf("want apperr CodeInvalidArgument, got %v (%T)", err, err)
			}
			if ae.Reason() != apperr.ReasonInvalidPageToken {
				t.Fatalf("want INVALID_PAGE_TOKEN reason, got %q", ae.Reason())
			}
		})
	}
}

// An auto property the activity summary does not carry has a valid shape, so
// it passes the proto rules. The handler refuses it by name, before it reads
// anything, rather than fail the query.
func TestList_RejectsUnsupportedSortProperty(t *testing.T) {
	s := NewServer(coreprofiles.NewService(nil, nil), nil)
	err := s.List(authCtx("proj_1"), connect.NewRequest(profilesv1.ListRequest_builder{
		Sort:         profilesv1.ProfileListSort_PROFILE_LIST_SORT_PROPERTY.Enum(),
		SortProperty: sortProperty("$pathname", commonv1.PropertySource_PROPERTY_SOURCE_AUTO),
	}.Build()), nil)
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code() != connect.CodeInvalidArgument {
		t.Fatalf("want apperr CodeInvalidArgument, got %v (%T)", err, err)
	}
	if ae.Reason() != apperr.ReasonInvalidProfileSort {
		t.Fatalf("want INVALID_PROFILE_SORT reason, got %q", ae.Reason())
	}
}

// TestList_SortedPagesResumeFromToken pins the order through the handler. Both
// the stream's own second page and a client resuming from page one's token
// must continue in the requested order. Each person's last seen runs opposite
// to its first seen, so a dropped sort or direction streams the list
// reversed. A cursor carrying create time instead of last seen seeks past the
// remaining person. A push arrives in between, in an order of its own. Resuming
// under the default sort checks that a sort-less request accepts the token a
// sort-less request was issued. Person i's $osVersion is i, which sorts by
// number only where 10 follows 9. Everyone did as many events, so by event
// their ids order them.
func TestList_SortedPagesResumeFromToken(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()

	// anon-000 to anon-100: person i is first seen at base+i ms and last seen at
	// base+1000-i ms. The latest push is person 50's, and after person 0's comes
	// person 100's. base sits mid-second, so a token that drops milliseconds
	// skips the remaining person under either sort.
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour + 500*time.Millisecond)
	ids := make([]string, pageSize+1)
	var events []testutil.Event
	for i := range ids {
		ids[i] = fmt.Sprintf("anon-%03d", i)
		for _, e := range []struct {
			kind string
			ms   int
		}{{"page_view", i}, {"notification_received", 200 + (i+50)%len(ids)}, {"page_view", 1000 - i}} {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: ids[i], Kind: e.kind,
				SessionID: uuid.NewString(), Auto: map[string]string{"$osVersion": strconv.Itoa(i)},
				OccurTime: base.Add(time.Duration(e.ms) * time.Millisecond),
			})
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)
	newestFirst := slices.Clone(ids)
	slices.Reverse(newestFirst)

	lastSeen := profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_SEEN.Enum()
	ascending := profilesv1.ProfileListSortDirection_PROFILE_LIST_SORT_DIRECTION_ASCENDING.Enum()
	service := coreprofiles.NewService(nil, ch.Conn).WithLimitedReader(insights.NewExecutor(ch.Conn))
	client := newProfilesTestClient(t, NewServer(service, nil), projectID)
	for _, tc := range []struct {
		name string
		req  *profilesv1.ListRequest
		want []string
	}{
		{"default", &profilesv1.ListRequest{}, newestFirst},
		{"last seen", profilesv1.ListRequest_builder{Sort: lastSeen}.Build(), ids},
		{"last seen ascending", profilesv1.ListRequest_builder{Sort: lastSeen, SortDirection: ascending}.Build(), newestFirst},
		{"last passive event", profilesv1.ListRequest_builder{
			Sort: profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_PASSIVE_EVENT.Enum(),
		}.Build(), slices.Concat(newestFirst[50:], newestFirst[:50])},
		{"last event", profilesv1.ListRequest_builder{
			Sort: profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_EVENT.Enum(),
		}.Build(), ids},
		{"os version ascending", profilesv1.ListRequest_builder{
			Sort:          profilesv1.ProfileListSort_PROFILE_LIST_SORT_PROPERTY.Enum(),
			SortDirection: ascending,
			SortProperty:  sortProperty("$osVersion", commonv1.PropertySource_PROPERTY_SOURCE_AUTO),
		}.Build(), ids},
		{"event", profilesv1.ListRequest_builder{
			Sort: profilesv1.ProfileListSort_PROFILE_LIST_SORT_EVENT.Enum(),
			EventCondition: profilesv1.ProfileListEventCondition_builder{
				Event: &commonv1.EventFilter{},
				TimeRange: commonv1.TimeRange_builder{
					From: timestamppb.New(base.Add(-time.Hour)), To: timestamppb.New(base.Add(time.Hour)),
				}.Build(),
			}.Build(),
		}.Build(), newestFirst},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := receiveListPages(t, ctx, client, tc.req)
			if len(pages) != 2 {
				t.Fatalf("pages = %d, want 2", len(pages))
			}
			if got := append(pageIDs(pages[0]), pageIDs(pages[1])...); !slices.Equal(got, tc.want) {
				t.Fatalf("streamed order = %v, want %v", got, tc.want)
			}

			resume := proto.CloneOf(tc.req)
			resume.SetPageToken(pages[0].GetNextPageToken())
			resumed := receiveListPages(t, ctx, client, resume)
			if len(resumed) != 1 || !slices.Equal(pageIDs(resumed[0]), tc.want[pageSize:]) {
				t.Fatalf("resumed pages = %v, want one page of %v", resumed, tc.want[pageSize:])
			}
		})
	}
}

func receiveListPages(
	t *testing.T, ctx context.Context, client profilesv1connect.ProfilesServiceClient, req *profilesv1.ListRequest,
) []*profilesv1.ListResponse {
	t.Helper()
	stream, err := client.List(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var pages []*profilesv1.ListResponse
	for stream.Receive() {
		pages = append(pages, stream.Msg())
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}
	return pages
}

func pageIDs(page *profilesv1.ListResponse) []string {
	ids := make([]string, len(page.GetProfiles()))
	for i, p := range page.GetProfiles() {
		ids[i] = p.GetId()
	}
	return ids
}
