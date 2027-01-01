package profiles

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
)

// countingConn counts the queries sent through it.
type countingConn struct {
	driver.Conn
	queries atomic.Int32
}

func (c *countingConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	c.queries.Add(1)
	return c.Conn.Query(ctx, query, args...)
}

// TestList_PageSize pins page_size as a request for one page: List sends it, ends
// the stream and queries no page after it, which would cost as much as the one
// the client reads. With page_size unset or 0, List streams every page, since the
// SDKs' profiles.list reads the stream to its end to list everyone.
func TestList_PageSize(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	projectID := xid.New().String()
	const people = pageSize + 1
	seedCHProfiles(t, ctx, ch, projectID, people)

	conn := &countingConn{Conn: ch.Conn}
	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, conn), nil), projectID)

	var everyone []string
	for _, page := range receiveListPages(t, ctx, client, &profilesv1.ListRequest{}) {
		everyone = append(everyone, pageIDs(page)...)
	}
	if n := len(slices.Compact(slices.Sorted(slices.Values(everyone)))); len(everyone) != people || n != people {
		t.Fatalf("the stream listed %d people, %d of them distinct, want %d", len(everyone), n, people)
	}

	type call struct {
		pageSize *int32
		messages []int // how many people each message carries
	}
	for _, tc := range []struct {
		name string
		// calls run in order, each sending the token the one before it ended on.
		calls []call
	}{
		{"unset streams every page", []call{{nil, []int{pageSize, 1}}}},
		{"0 streams every page", []call{{proto.Int32(0), []int{pageSize, 1}}}},
		{"a page at a time", []call{
			{proto.Int32(40), []int{40}},
			{proto.Int32(40), []int{40}},
			{proto.Int32(40), []int{21}},
		}},
		{"as large as a streamed page", []call{
			{proto.Int32(pageSize), []int{pageSize}},
			{proto.Int32(pageSize), []int{1}},
		}},
		{"everyone in one page", []call{{proto.Int32(1000), []int{people}}}},
		{"exactly everyone", []call{{proto.Int32(people), []int{people}}}},
		{"the rest streamed from a page's token", []call{
			{proto.Int32(40), []int{40}},
			{nil, []int{61}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var listed []string
			token := ""
			for i, c := range tc.calls {
				conn.queries.Store(0)
				// A list's start also asks whether the project has passive events.
				queries := len(c.messages)
				if token == "" {
					queries++
				}
				var messages []int
				for _, page := range receiveListPages(t, ctx, client, profilesv1.ListRequest_builder{
					PageToken: proto.String(token),
					PageSize:  c.pageSize,
				}.Build()) {
					messages = append(messages, len(page.GetProfiles()))
					listed = append(listed, pageIDs(page)...)
					token = page.GetNextPageToken()
					if left := people - len(listed); (token != "") != (left > 0) {
						t.Errorf("call %d: next_page_token = %q with %d people left", i, token, left)
					}
				}
				if !slices.Equal(messages, c.messages) {
					t.Fatalf("call %d: people per message = %v, want %v", i, messages, c.messages)
				}
				if got := int(conn.queries.Load()); got != queries {
					t.Errorf("call %d: ran %d queries for %d messages, want %d", i, got, len(messages), queries)
				}
			}
			if !slices.Equal(listed, everyone[:len(listed)]) {
				t.Errorf("listed %v, want the first %d of %v", listed, len(listed), everyone)
			}
		})
	}
}

// TestList_NoOneSendsNoMessage: a list with no one in it is an empty stream, with
// page_size or without, so a client that asks for one page may get no message.
func TestList_NoOneSendsNoMessage(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	client := newProfilesTestClient(t, NewServer(coreprofiles.NewService(nil, ch.Conn), nil), xid.New().String())

	for name, size := range map[string]*int32{"unset": nil, "page_size 40": proto.Int32(40)} {
		t.Run(name, func(t *testing.T) {
			pages := receiveListPages(t, ctx, client, profilesv1.ListRequest_builder{PageSize: size}.Build())
			if len(pages) != 0 {
				t.Errorf("messages = %d, want none", len(pages))
			}
		})
	}
}
