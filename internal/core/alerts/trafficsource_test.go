package alerts

import (
	"strings"
	"testing"
	"time"
)

func TestSourcesToEmail(t *testing.T) {
	const minute = time.Minute
	ago := func(d time.Duration) time.Time { return start.Add(-d) }
	// surge is a note written 5 minutes ago, about a source that still sends
	// visitors to a project with 50 on a usual day.
	surge := func(id string, visitors int64, changes ...func(*sourceNote)) sourceNote {
		n := sourceNote{
			id: id, projectID: "acme", visitors: visitors,
			usualVisitors: 28 * 50, usualDays: 28, counted: true,
			end: start, created: ago(5 * minute),
		}
		for _, change := range changes {
			change(&n)
		}
		return n
	}
	ended := func(d time.Duration) func(*sourceNote) { return func(n *sourceNote) { n.end = ago(d) } }
	created := func(d time.Duration) func(*sourceNote) { return func(n *sourceNote) { n.created = ago(d) } }
	usual := func(visitors int64, days float64) func(*sourceNote) {
		return func(n *sourceNote) { n.usualVisitors, n.usualDays = visitors, days }
	}
	uncounted := func(n *sourceNote) { n.usualVisitors, n.counted = 0, false }
	heard := func(id string, visitors int64, d time.Duration) heardSource {
		return heardSource{id: id, projectID: "acme", visitors: visitors, queued: ago(d)}
	}
	elsewhere := heard("b", 80, 60*minute)
	elsewhere.projectID = "another"

	for _, tc := range []struct {
		name  string
		notes []sourceNote
		heard []heardSource
		want  string // the ids to email about, in order
		held  int
	}{
		{"a surge", []sourceNote{surge("a", 27)}, nil, "a", 0},
		{"over an hour ago", []sourceNote{surge("a", 27, ended(60*minute))}, nil, "a", 0},
		{"over for longer", []sourceNote{surge("a", 27, ended(61*minute))}, nil, "", 0},
		{"a fifth of a usual day", []sourceNote{surge("a", 30, usual(28*150, 28))}, nil, "a", 0},
		{"less than a fifth", []sourceNote{surge("a", 29, usual(28*150, 28))}, nil, "", 0},
		{"a fifth, project 2 days old", []sourceNote{surge("a", 30, usual(300, 2))}, nil, "a", 0},
		{"less than a fifth, project 2 days old", []sourceNote{surge("a", 29, usual(300, 2))}, nil, "", 0},
		{"a usual day not counted yet", []sourceNote{surge("a", 27, uncounted)}, nil, "", 0},
		{"two in one pass", []sourceNote{surge("a", 30), surge("b", 50)}, nil, "b", 1},
		{"as big as one today", []sourceNote{surge("a", 30)}, []heardSource{heard("b", 30, 120*minute)}, "", 1},
		{"bigger than one today", []sourceNote{surge("a", 31)}, []heardSource{heard("b", 30, 120*minute)}, "a", 0},
		{"a third today", []sourceNote{surge("a", 500)}, []heardSource{heard("b", 30, 120*minute), heard("c", 50, 60*minute)}, "", 1},
		{"held since yesterday", []sourceNote{surge("a", 30, created(1410*minute))}, []heardSource{heard("b", 80, 1470*minute)}, "", 1},
		{"a day after another", []sourceNote{surge("a", 30)}, []heardSource{heard("b", 80, 1500*minute)}, "a", 0},
		{"another project's today", []sourceNote{surge("a", 30)}, []heardSource{elsewhere}, "a", 0},
		{"some have heard already", []sourceNote{surge("a", 30)}, []heardSource{heard("a", 30, 60*minute)}, "a", 0},
		{"some have heard, and of a bigger one", []sourceNote{surge("a", 30)}, []heardSource{heard("a", 30, 60*minute), heard("b", 80, 60*minute)}, "a", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			send, held := sourcesToEmail(tc.notes, tc.heard, start)
			var ids []string
			for _, n := range send {
				ids = append(ids, n.id)
			}
			if got := strings.Join(ids, " "); got != tc.want || held != tc.held {
				t.Errorf("sourcesToEmail = %q, %d held back, want %q, %d", got, held, tc.want, tc.held)
			}
		})
	}
}
