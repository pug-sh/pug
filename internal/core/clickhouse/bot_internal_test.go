package clickhouse

import (
	"testing"

	"github.com/pug-sh/pug/internal/autoprop"
)

// botColumn restates a name promotedAutoColumns owns; nothing links the two.
func TestBotColumnMatchesPromotedMapping(t *testing.T) {
	if got := promotedAutoByProperty[autoprop.PropBot].Column; got != botColumn {
		t.Errorf("botColumn = %q, promoted mapping says %q", botColumn, got)
	}
}

func TestBotFilter(t *testing.T) {
	if c := BotFilter(true, ""); !c.IsZero() {
		t.Errorf("inclusion must be the zero condition (skipped by Where), got %q", c.SQL())
	}
	if c := BotFilter(false, ""); c.SQL() != "bot = 0" || len(c.Args()) != 0 {
		t.Errorf("unaliased cond = %q args=%v, want %q with no args", c.SQL(), c.Args(), "bot = 0")
	}
	if c := BotFilter(false, "e"); c.SQL() != "e.bot = 0" {
		t.Errorf("aliased cond = %q, want %q", c.SQL(), "e.bot = 0")
	}
}

// With bots included, or for all events, there is nothing to add: on its own, "or it's a bot's" would read a bot's events alone.
func TestSessionsOf(t *testing.T) {
	for _, tc := range []struct {
		alias         string
		cond          Condition
		includeBots   bool
		where, having string
	}{
		{"", Active(""), false, "\nAND (NOT passive OR bot)", "\nHAVING max(bot) = 0"},
		{"e", Active("e"), false, "\nAND (NOT e.passive OR e.bot)", "\nHAVING max(bot) = 0"},
		{"", Active(""), true, "\nAND NOT passive", ""},
		{"", Condition{}, false, "", "\nHAVING max(bot) = 0"},
		{"", Condition{}, true, "", ""},
	} {
		q := NewQuery().Select("session_id").From("events").Where(Eq("project_id", "p")).GroupBy("session_id")
		SessionsOf(q, tc.alias, tc.cond, tc.includeBots)
		got, _, err := q.Build()
		if err != nil {
			t.Fatal(err)
		}
		if want := "SELECT session_id\nFROM events\nWHERE project_id = ?" + tc.where + "\nGROUP BY session_id" + tc.having; got != want {
			t.Errorf("%q with bots %t:\ngot  %q\nwant %q", tc.cond.SQL(), tc.includeBots, got, want)
		}
	}
}
