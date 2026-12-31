package profiles_test

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/profiles"
)

// recordingConn is a driver.Conn whose Query records the SQL it was sent and
// fails. Every other Conn method is nil-embedded and panics if called. It is
// also the reader a list by event goes through, which does the same.
type recordingConn struct {
	driver.Conn
	queries []string
}

var errRecorded = errors.New("query recorded")

func (c *recordingConn) Query(_ context.Context, query string, _ ...any) (driver.Rows, error) {
	c.queries = append(c.queries, query)
	return nil, errRecorded
}

func (c *recordingConn) EachRow(_ context.Context, _, _, sql string, _ []any, _ func(driver.Rows) error) error {
	c.queries = append(c.queries, sql)
	return errRecorded
}

// TestPersonReadsComputeAnonymousPeopleOnce pins how many times one person read
// scans each table. ClickHouse runs a CTE again at every reference instead of
// computing it once, so a second reference to the anonymous people CTE, or to
// any CTE that reads it, repeats the GROUP BY over every distinct_id in the
// project, on every page.
func TestPersonReadsComputeAnonymousPeopleOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		read func(*profiles.Service) error
		want map[string]int
	}{
		{
			name: "List",
			read: func(s *profiles.Service) error {
				_, err := s.List(context.Background(), profiles.ListParams{
					ProjectID: "p_scans",
					PageSize:  50,
					Order:     profiles.ListOrder{Sort: profiles.ListSortLastSeen},
				})
				return err
			},
			want: map[string]int{
				// Identified people's activity, and anonymous people.
				"distinct_id_activity_states": 2,
				// Identified people, the ids and the external ids that claim a
				// distinct_id, and the identity union.
				"profiles": 4,
				// The ids that claim a distinct_id, and the identity union.
				"profile_aliases": 2,
			},
		},
		{
			name: "List by event",
			read: func(s *profiles.Service) error {
				_, err := s.List(context.Background(), profiles.ListParams{
					ProjectID: "p_scans",
					PageSize:  50,
					Event:     &profiles.ListEvent{},
				})
				return err
			},
			want: map[string]int{
				"events": 1,
				// As in List, and the identity union again: the people who did
				// the event are found by their ids.
				"distinct_id_activity_states": 2,
				"profiles":                    5,
				"profile_aliases":             3,
			},
		},
		{
			name: "List by funnel",
			read: func(s *profiles.Service) error {
				people, err := insights.NewExecutor(&recordingConn{}).FunnelPeople("p_scans", funnelOf("page_view", "purchase"), insights.FunnelAt{}, time.Now())
				if err != nil {
					return err
				}
				_, err = s.List(context.Background(), profiles.ListParams{ProjectID: "p_scans", PageSize: 50, Insight: people})
				return err
			},
			want: map[string]int{
				"events": 1,
				// As in a list by event.
				"distinct_id_activity_states": 2,
				"profiles":                    5,
				"profile_aliases":             3,
			},
		},
		{
			name: "List by path",
			read: func(s *profiles.Service) error {
				people, err := insights.NewExecutor(&recordingConn{}).PathPeople("p_scans", pathAfter("sign_up"), insights.PathAt{}, time.Now())
				if err != nil {
					return err
				}
				_, err = s.List(context.Background(), profiles.ListParams{ProjectID: "p_scans", PageSize: 50, Insight: people})
				return err
			},
			want: map[string]int{
				// The event that a path starts at, and what comes after it.
				"events": 2,
				// As in List, and the identity union again for each of these.
				"distinct_id_activity_states": 2,
				"profiles":                    6,
				"profile_aliases":             4,
			},
		},
		{
			name: "CountInsight by funnel",
			read: func(s *profiles.Service) error {
				people, err := insights.NewExecutor(&recordingConn{}).FunnelPeople("p_scans", funnelOf("page_view", "purchase"), insights.FunnelAt{}, time.Now())
				if err != nil {
					return err
				}
				_, err = s.CountInsight(context.Background(), "p_scans", people, false)
				return err
			},
			want: map[string]int{
				"events":                      1,
				"distinct_id_activity_states": 2,
				"profiles":                    5,
				"profile_aliases":             3,
			},
		},
		{
			name: "CountInsight by path",
			read: func(s *profiles.Service) error {
				people, err := insights.NewExecutor(&recordingConn{}).PathPeople("p_scans", pathAfter("sign_up"), insights.PathAt{}, time.Now())
				if err != nil {
					return err
				}
				_, err = s.CountInsight(context.Background(), "p_scans", people, false)
				return err
			},
			want: map[string]int{
				"events":                      2,
				"distinct_id_activity_states": 2,
				"profiles":                    6,
				"profile_aliases":             4,
			},
		},
		{
			name: "GetByID",
			read: func(s *profiles.Service) error {
				_, err := s.GetByID(context.Background(), "p_scans", "anon-1", false)
				return err
			},
			// One person's activity: their own ids, or the id asked for.
			want: map[string]int{"distinct_id_activity_states": 1},
		},
		{
			name: "GetByExternalID",
			read: func(s *profiles.Service) error {
				_, err := s.GetByExternalID(context.Background(), "p_scans", "ext-1", false)
				return err
			},
			want: map[string]int{"distinct_id_activity_states": 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &recordingConn{}
			if err := tc.read(profiles.NewService(nil, conn).WithLimitedReader(conn)); !errors.Is(err, errRecorded) {
				t.Fatalf("err = %v, want the recorded query's error", err)
			}
			if len(conn.queries) != 1 {
				t.Fatalf("sent %d queries, want 1", len(conn.queries))
			}
			got := tableScans(t, conn.queries[0])
			for table, n := range tc.want {
				if got[table] != n {
					t.Errorf("scans %s %d times, want %d", table, got[table], n)
				}
			}
		})
	}
}

// TestPersonsUnionBranchesAlign checks that the two halves of the persons union
// name the same columns in the same order. UNION ALL matches by position, so a
// column out of place in one half would hand every identified person's browser
// version to their browser, say, with no error while the types agree.
func TestPersonsUnionBranchesAlign(t *testing.T) {
	conn := &recordingConn{}
	_, err := profiles.NewService(nil, conn).List(context.Background(), profiles.ListParams{ProjectID: "p_union", PageSize: 50})
	if !errors.Is(err, errRecorded) {
		t.Fatalf("err = %v, want the recorded query's error", err)
	}
	ctes, _ := splitCTEs(t, conn.queries[0])
	i := slices.IndexFunc(ctes, func(c cteDef) bool { return c.name == "persons" })
	if i < 0 {
		t.Fatal("no persons CTE")
	}
	_, from, ok := strings.Cut(ctes[i].body, "FROM (")
	if !ok {
		t.Fatalf("persons reads no subquery: %.80q", ctes[i].body)
	}
	branches := strings.Split(from[:closingParen(t, from)], "UNION ALL")
	if len(branches) != 2 {
		t.Fatalf("persons unions %d branches, want 2", len(branches))
	}
	identified, anonymous := selectedNames(t, branches[0]), selectedNames(t, branches[1])
	if !slices.Equal(identified, anonymous) {
		t.Errorf("the union's branches name different columns:\nidentified %v\nanonymous  %v", identified, anonymous)
	}
}

// selectedNames returns the names a branch's SELECT list puts out, in order.
func selectedNames(t *testing.T, branch string) []string {
	t.Helper()
	_, list, ok := strings.Cut(branch, "SELECT")
	if !ok {
		t.Fatalf("no SELECT in %.40q", branch)
	}
	list, _, ok = strings.Cut(list, "\nFROM ")
	if !ok {
		t.Fatalf("no FROM after %.40q", list)
	}
	var names []string
	for _, item := range topLevelItems(list) {
		item = strings.TrimSpace(item)
		if i := strings.LastIndex(item, " AS "); i >= 0 {
			item = item[i+len(" AS "):]
		}
		names = append(names, item[strings.LastIndex(item, ".")+1:])
	}
	return names
}

// topLevelItems splits a SELECT list on the commas outside parentheses and
// string literals.
func topLevelItems(list string) []string {
	var items []string
	depth, start := 0, 0
	for i := 0; i < len(list); i++ {
		switch list[i] {
		case '\'':
			i = literalEnd(list, i)
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				items = append(items, list[start:i])
				start = i + 1
			}
		}
	}
	return append(items, list[start:])
}

// tableScans returns how many times ClickHouse reads each table the person
// query names to run sql: the references in the main query, plus those in each
// CTE body times the number of times that CTE runs.
func tableScans(t *testing.T, sql string) map[string]int {
	t.Helper()
	ctes, main := splitCTEs(t, sql)
	runs := make(map[string]int, len(ctes))
	// A CTE can reference only the ones defined before it, so walking them
	// backwards counts every run of a referencing CTE before it is needed.
	for i, c := range slices.Backward(ctes) {
		n := references(main, c.name)
		for _, later := range ctes[i+1:] {
			n += references(later.body, c.name) * runs[later.name]
		}
		runs[c.name] = n
	}
	scans := map[string]int{}
	for _, table := range []string{"events", "distinct_id_activity_states", "profiles", "profile_aliases"} {
		n := references(main, table)
		for _, c := range ctes {
			n += references(c.body, table) * runs[c.name]
		}
		scans[table] = n
	}
	return scans
}

// references counts the places sql reads name as a relation.
func references(sql, name string) int {
	re := regexp.MustCompile(`(?i)\b(?:FROM|JOIN|IN)\s+` + regexp.QuoteMeta(name) + `\b`)
	return len(re.FindAllStringIndex(sql, -1))
}

type cteDef struct {
	name string
	body string
}

// splitCTEs splits SQL rendered by chq.Query.Build into its CTEs, in
// definition order, and the main query.
func splitCTEs(t *testing.T, sql string) ([]cteDef, string) {
	t.Helper()
	rest, ok := strings.CutPrefix(sql, "WITH ")
	if !ok {
		return nil, sql
	}
	var ctes []cteDef
	for {
		name, after, ok := strings.Cut(rest, " AS (")
		if !ok {
			t.Fatalf("no CTE body after %.40q", rest)
		}
		end := closingParen(t, after)
		ctes = append(ctes, cteDef{name: strings.TrimSpace(name), body: after[:end]})
		rest = strings.TrimLeft(after[end+1:], "\n")
		next, more := strings.CutPrefix(rest, ", ")
		if !more {
			return ctes, rest
		}
		rest = next
	}
}

// closingParen returns the index of the parenthesis in s that closes one opened
// just before s, skipping string literals.
func closingParen(t *testing.T, s string) int {
	t.Helper()
	depth := 1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			i = literalEnd(s, i)
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	t.Fatalf("unbalanced parentheses in %.80q", s)
	return 0
}

// literalEnd returns the index of the quote that closes the string literal
// opened at s[open], or len(s) when it never closes.
func literalEnd(s string, open int) int {
	i := open + 1
	for i < len(s) && s[i] != '\'' {
		if s[i] == '\\' {
			i++
		}
		i++
	}
	return i
}
