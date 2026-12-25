package goals

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// newClickHouse is an empty ClickHouse database.
func newClickHouse(t *testing.T) driver.Conn {
	t.Helper()
	if testing.Short() {
		t.Skip("requires ClickHouse")
	}
	return testutil.SetupClickHouse(t).Conn
}

// at is h:m UTC on March d, 2026.
func at(d, h, m int) time.Time { return time.Date(2026, 3, d, h, m, 0, 0, time.UTC) }

// act is an event of kind by visitor at t, on the page path unless it is "", with custom properties custom.
func act(project, visitor, kind string, t time.Time, path string, custom map[string]string) testutil.Event {
	auto := map[string]string{autoprop.PropPlatform: "web"}
	if path != "" {
		auto[attribution.PropPathname] = path
	}
	return testutil.Event{
		EventID: uuid.NewString(), ProjectID: project, DistinctID: visitor, Kind: kind, SessionID: uuid.NewString(),
		Auto: auto, Custom: custom, OccurTime: t,
	}
}

// identify leaves in ClickHouse what identify() does: a profile of the external id, with the anonymous one as its alias.
func identify(t *testing.T, ch driver.Conn, project, anonymous, external string) {
	t.Helper()
	profile := "profile-" + external
	if err := ch.Exec(t.Context(), "insert into profiles (project_id, id, external_id, properties) values (?, ?, ?, '{}')",
		project, profile, external); err != nil {
		t.Fatal(err)
	}
	if err := ch.Exec(t.Context(), "insert into profile_aliases (project_id, profile_id, alias_id) values (?, ?, ?)",
		project, profile, anonymous); err != nil {
		t.Fatal(err)
	}
}

func TestCount(t *testing.T) {
	ch := newClickHouse(t)
	s := NewService(nil, insights.NewExecutor(ch))
	now := at(20, 12, 0)
	start := now.AddDate(0, 0, -30)
	asked := []*commonv1.EventFilter{
		signup(),
		visited("/pricing", "/pricing/"),
		commonv1.EventFilter_builder{
			Kind: proto.String("purchase"),
			Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("amount"),
				Operator: commonv1.FilterOperator_FILTER_OPERATOR_GTE.Enum(),
				Value:    proto.String("100"),
			}.Build()},
		}.Build(),
	}

	type did struct {
		visitor, kind string
		at            time.Time
		path          string
		amount        string
	}
	for i, c := range []struct {
		name                     string
		did                      []did
		identified               string // the id that ada's visits end up under
		bot                      bool
		signups, pricing, bought Counts
	}{
		{
			name:    "landing on the page isn't reaching it",
			did:     []did{{visitor: "ada", kind: "page_view", at: at(10, 9, 0), path: "/pricing"}},
			pricing: Counts{Visitors: 1},
		},
		{
			name: "a minute after arriving",
			did: []did{
				{visitor: "ada", kind: "page_view", at: at(10, 9, 0), path: "/"},
				{visitor: "ada", kind: "page_view", at: at(10, 9, 1), path: "/pricing/"},
			},
			pricing: Counts{Visitors: 1, AfterArriving: 1},
		},
		{
			name: "a day and an hour after arriving",
			did: []did{
				{visitor: "ada", kind: "page_view", at: at(10, 9, 0), path: "/"},
				{visitor: "ada", kind: "page_view", at: at(11, 10, 0), path: "/pricing"},
			},
			pricing: Counts{Visitors: 1},
		},
		{
			name: "on one visit and not on the other",
			did: []did{
				{visitor: "ada", kind: "page_view", at: at(10, 9, 0), path: "/pricing"},
				{visitor: "ada", kind: "page_view", at: at(12, 9, 0), path: "/"},
				{visitor: "ada", kind: "page_view", at: at(12, 9, 5), path: "/pricing"},
			},
			pricing: Counts{Visitors: 1, AfterArriving: 1},
		},
		// A note counts the next two as well, since it looks a day ahead of each arrival.
		{
			name: "on a visit that goes on past midnight UTC",
			did: []did{
				{visitor: "ada", kind: "page_view", at: at(10, 23, 59), path: "/"},
				{visitor: "ada", kind: "page_view", at: at(11, 0, 1), path: "/pricing"},
			},
			pricing: Counts{Visitors: 1, AfterArriving: 1},
		},
		{
			name: "back within a day, straight to the page",
			did: []did{
				{visitor: "ada", kind: "page_view", at: at(10, 20, 0), path: "/pricing"},
				{visitor: "ada", kind: "page_view", at: at(11, 9, 0), path: "/pricing"},
			},
			pricing: Counts{Visitors: 1, AfterArriving: 1},
		},
		{
			name: "under the id that signing in gives",
			did: []did{
				{visitor: "ada", kind: "page_view", at: at(10, 9, 0), path: "/"},
				{visitor: "ada@example.com", kind: "signup", at: at(10, 9, 10)},
			},
			identified: "ada@example.com",
			signups:    Counts{Visitors: 1, AfterArriving: 1},
		},
		{
			name: "sent by a server, whose events are no arrivals",
			did: []did{
				{visitor: "ada@example.com", kind: "purchase", at: at(10, 9, 0)},
				{visitor: "ada@example.com", kind: "signup", at: at(10, 9, 10)},
			},
			signups: Counts{Visitors: 1},
		},
		{
			name: "a cookieless visitor, who has another id after midnight",
			did: []did{
				{visitor: "cookieless-a", kind: "page_view", at: at(10, 23, 59), path: "/"},
				{visitor: "cookieless-b", kind: "page_view", at: at(11, 0, 1), path: "/pricing"},
			},
			pricing: Counts{Visitors: 1},
		},
		{
			name: "a bot",
			did: []did{
				{visitor: "ada", kind: "page_view", at: at(10, 9, 0), path: "/"},
				{visitor: "ada", kind: "page_view", at: at(10, 9, 1), path: "/pricing"},
			},
			bot: true,
		},
		{
			name: "arriving just before the 30 days",
			did: []did{
				{visitor: "ada", kind: "page_view", at: start.Add(-time.Minute), path: "/"},
				{visitor: "ada", kind: "page_view", at: start.Add(time.Minute), path: "/pricing"},
			},
			pricing: Counts{Visitors: 1, AfterArriving: 1},
		},
		{
			name: "over a day after that day's first page view, which is from before the 30 days and a day",
			did: []did{
				{visitor: "ada", kind: "page_view", at: start.Add(-27 * time.Hour), path: "/"},
				{visitor: "ada", kind: "page_view", at: start.Add(-23 * time.Hour), path: "/"},
				{visitor: "ada", kind: "signup", at: start.Add(30 * time.Minute)},
			},
			signups: Counts{Visitors: 1},
		},
		{
			name: "before the 30 days, and dated after now",
			did: []did{
				{visitor: "ada", kind: "page_view", at: start.Add(-time.Hour), path: "/"},
				{visitor: "ada", kind: "page_view", at: start.Add(-time.Minute), path: "/pricing"},
				{visitor: "bo", kind: "page_view", at: now.Add(-time.Minute), path: "/"},
				{visitor: "bo", kind: "page_view", at: now, path: "/pricing"},
			},
		},
		{
			name: "an app sends screens, and its first one is the arrival",
			did: []did{
				{visitor: "ada", kind: "signup", at: at(10, 8, 59)},
				{visitor: "bo", kind: "screen_view", at: at(10, 9, 0)},
				{visitor: "bo", kind: "signup", at: at(10, 9, 1)},
			},
			signups: Counts{Visitors: 2, AfterArriving: 1},
		},
		{
			name: "in the app in the morning, and over a day later but within a day of a visit to the site",
			did: []did{
				{visitor: "ada", kind: "screen_view", at: at(10, 8, 0)},
				{visitor: "ada", kind: "page_view", at: at(10, 20, 0), path: "/"},
				{visitor: "ada", kind: "signup", at: at(11, 9, 0)},
			},
			signups: Counts{Visitors: 1, AfterArriving: 1},
		},
		{
			name: "a filter on a number",
			did: []did{
				{visitor: "ada", kind: "page_view", at: at(10, 9, 0), path: "/"},
				{visitor: "ada", kind: "purchase", at: at(10, 9, 5), amount: "150"},
				{visitor: "bo", kind: "page_view", at: at(10, 9, 0), path: "/"},
				{visitor: "bo", kind: "purchase", at: at(10, 9, 5), amount: "50"},
				{visitor: "cy", kind: "page_view", at: at(10, 9, 0), path: "/"},
				{visitor: "cy", kind: "purchase", at: at(10, 9, 5)},
			},
			bought: Counts{Visitors: 1, AfterArriving: 1},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			project := fmt.Sprintf("site-%d", i)
			var events []testutil.Event
			for _, d := range c.did {
				var custom map[string]string
				if d.amount != "" {
					custom = map[string]string{"amount": d.amount}
				}
				e := act(project, d.visitor, d.kind, d.at, d.path, custom)
				if c.bot {
					e.Auto[autoprop.PropBot] = "true"
				}
				events = append(events, e)
			}
			testutil.InsertEvents(t.Context(), t, ch, events...)
			if c.identified != "" {
				identify(t, ch, project, "ada", c.identified)
			}
			got, err := s.Count(t.Context(), project, asked, now)
			if want := []Counts{c.signups, c.pricing, c.bought}; err != nil || !slices.Equal(got, want) {
				t.Errorf("counts of a sign-up, a visit to the pricing page and a purchase over 100 = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

// brokenReader answers every query with err.
type brokenReader struct{ err error }

func (r brokenReader) EachRow(context.Context, string, string, string, []any, func(driver.Rows) error) error {
	return r.err
}

// Whoever asked must hear which limit a query hit, and what to do about it.
func TestCountPassesLimitsOn(t *testing.T) {
	want := &insights.LimitError{Message: "too slow"}
	s := newStore(t)
	s.ch = brokenReader{want}
	if _, err := s.Count(t.Context(), s.project, []*commonv1.EventFilter{signup()}, at(20, 12, 0)); !errors.Is(err, want) {
		t.Errorf("Count = %v, want %v", err, want)
	}
	if _, err := s.Suggest(t.Context(), s.project, at(20, 12, 0)); !errors.Is(err, want) {
		t.Errorf("Suggest = %v, want %v", err, want)
	}
}
