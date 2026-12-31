package savedevents

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestPreview counts "Signed up": a view of /welcome, an account_created, or a page view from India.
func TestPreview(t *testing.T) {
	if testing.Short() {
		t.Skip("requires ClickHouse")
	}
	ch := testutil.SetupClickHouse(t).Conn
	s := NewService(nil, insights.NewExecutor(ch))
	now := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)
	fromIndia := commonv1.EventFilter_builder{
		Kind: proto.String("page_view"),
		Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("IN"),
		}.Build()},
	}.Build()
	asked := []*commonv1.EventFilter{viewed("/welcome", "/welcome/"), did("account_created"), fromIndia}

	type event struct {
		who, kind, path, country string
		at                       time.Time // an hour ago when it is zero
		bot                      bool
	}
	welcome := event{who: "ada", kind: "page_view", path: "/welcome"}
	created := event{who: "ada", kind: "account_created"}
	for i, c := range []struct {
		name       string
		did        []event
		identified string // the id that ada's events before signing in belong to
		want       Preview
	}{
		{name: "nobody did any", did: []event{{who: "ada", kind: "page_view", path: "/pricing"}, {who: "ada", kind: "signup"}}},
		{
			name: "one event that fits two of them",
			did:  []event{{who: "ada", kind: "page_view", path: "/welcome", country: "IN"}},
			want: Preview{Total: Counts{1, 1}, Each: []Counts{{1, 1}, {}, {1, 1}}},
		},
		{
			name: "two events of one person",
			did:  []event{welcome, created},
			want: Preview{Total: Counts{2, 1}, Each: []Counts{{1, 1}, {1, 1}, {}}, Several: 1},
		},
		{
			name: "one of them twice",
			did:  []event{welcome, {who: "ada", kind: "page_view", path: "/welcome/"}},
			want: Preview{Total: Counts{2, 1}, Each: []Counts{{2, 1}, {}, {}}},
		},
		{
			name: "one event that fits two of them, and one of them again",
			did:  []event{{who: "ada", kind: "page_view", path: "/welcome", country: "IN"}, welcome},
			want: Preview{Total: Counts{2, 1}, Each: []Counts{{2, 1}, {}, {1, 1}}},
		},
		{
			name:       "one before signing in, and one after",
			did:        []event{welcome, {who: "ada@example.com", kind: "account_created"}},
			identified: "ada@example.com",
			want:       Preview{Total: Counts{2, 2}, Each: []Counts{{1, 1}, {1, 1}, {}}, Several: 1},
		},
		{
			name: "two people, one each",
			did:  []event{welcome, {who: "bob", kind: "account_created"}},
			want: Preview{Total: Counts{2, 2}, Each: []Counts{{1, 1}, {1, 1}, {}}},
		},
		{
			name: "a visitor without a cookie",
			did: []event{
				{who: cookieless.IDPrefix + "a", kind: "page_view", path: "/welcome"}, {who: cookieless.IDPrefix + "a", kind: "account_created"},
			},
			want: Preview{Total: Counts{2, 0}, Each: []Counts{{1, 0}, {1, 0}, {}}},
		},
		{
			name: "a bot",
			did:  []event{{who: "crawler", kind: "page_view", path: "/welcome", bot: true}, welcome},
			want: Preview{Total: Counts{1, 1}, Each: []Counts{{1, 1}, {}, {}}},
		},
		{
			name: "30 days, and no more",
			did: []event{
				{who: "ada", kind: "account_created", at: now.AddDate(0, 0, -30)},
				{who: "bob", kind: "account_created", at: now.AddDate(0, 0, -30).Add(-time.Second)},
				{who: "eve", kind: "account_created", at: now},
			},
			want: Preview{Total: Counts{1, 1}, Each: []Counts{{}, {1, 1}, {}}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			project := fmt.Sprintf("preview-%d", i)
			var events []testutil.Event
			for _, e := range c.did {
				auto := map[string]string{autoprop.PropPlatform: "web"}
				for property, value := range map[string]string{"$pathname": e.path, "$country": e.country} {
					if value != "" {
						auto[property] = value
					}
				}
				if e.bot {
					auto[autoprop.PropBot] = "true"
				}
				if e.at.IsZero() {
					e.at = now.Add(-time.Hour)
				}
				events = append(events, testutil.Event{
					EventID: uuid.NewString(), ProjectID: project, DistinctID: e.who, Kind: e.kind, SessionID: uuid.NewString(), Auto: auto, OccurTime: e.at,
				})
			}
			testutil.InsertEvents(t.Context(), t, ch, events...)
			if c.identified != "" {
				profile := "profile-" + project
				if err := ch.Exec(t.Context(), "insert into profiles (project_id, id, external_id, properties) values (?, ?, ?, '{}')",
					project, profile, c.identified); err != nil {
					t.Fatal(err)
				}
				if err := ch.Exec(t.Context(), "insert into profile_aliases (project_id, profile_id, alias_id) values (?, ?, 'ada')",
					project, profile); err != nil {
					t.Fatal(err)
				}
			}
			if c.want.Each == nil {
				c.want.Each = make([]Counts, len(asked))
			}
			if got, err := s.Preview(t.Context(), project, asked, now); err != nil || !reflect.DeepEqual(got, c.want) {
				t.Errorf("preview = %+v, %v, want %+v", got, err, c.want)
			}
		})
	}
}
