package savedevents

import (
	"strings"
	"testing"

	"github.com/rs/xid"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
)

// Whoever deletes a saved event has to know what stops counting: each of the project's tiles and links to a chart, once.
func TestListCountsUses(t *testing.T) {
	s := newStore(t)
	event := []*commonv1.EventFilter{did("account_created")}
	signedUp, demo, unused := s.create(t, "Signed up", event...), s.create(t, "Asked for a demo", event...), s.create(t, "Unused", event...)
	board := func(project string, queries ...string) {
		t.Helper()
		id := xid.New().String()
		s.exec(t, "insert into dashboards (id, project_id, display_name) values ($1, $2, 'Board')", id, project)
		for _, query := range queries {
			s.exec(t, "insert into dashboard_tiles (id, dashboard_id, kind, insight_query) values ($1, $2, 1, $3::text::jsonb)", xid.New().String(), id, query)
		}
		s.exec(t, "insert into dashboard_tiles (id, dashboard_id, kind, markdown_body) values ($1, $2, 2, $3)", xid.New().String(), id, "@"+signedUp.ID)
	}
	link := func(project, query string) {
		t.Helper()
		s.exec(t, `insert into insight_shares (id, project_id, share_token, display_name, insight_query, view_mode, granularity, rolling_range)
			values ($1::text, $2, rpad($1::text, 64, '0'), 'Link', $3::text::jsonb, 'line', 'GRANULARITY_DAY', 'ROLLING_RANGE_LAST_30_DAYS')`, xid.New().String(), project, query)
	}
	of := func(kinds ...string) string {
		events := []string{"{}"}
		for _, kind := range kinds {
			events = append(events, `{"event": {"kind": "`+kind+`"}}`)
		}
		return `{"insightType": "INSIGHT_TYPE_TRENDS", "events": [` + strings.Join(events, ", ") + `]}`
	}
	first, second := "@"+signedUp.ID, "@"+demo.ID
	board(s.project, of(first, first, "page_view"), of(first, second), of("page_view"), `{"insightType": "INSIGHT_TYPE_MAP"}`)
	board(s.project, of(first))
	board(s.other, of(first))
	link(s.project, of(second, second))
	link(s.project, of("page_view", first))
	link(s.project, of(second))
	link(s.other, of(second))

	listed, err := s.List(t.Context(), s.project, false)
	if err != nil {
		t.Fatal(err)
	}
	type uses struct{ tiles, links int }
	got := map[string]uses{}
	for _, e := range listed {
		got[e.ID] = uses{e.Tiles, e.Links}
	}
	for id, want := range map[string]uses{signedUp.ID: {3, 1}, demo.ID: {1, 2}, unused.ID: {}} {
		if got[id] != want {
			t.Errorf("%s is in %+v, want %+v", id, got[id], want)
		}
	}
}
