package releases

import "testing"

func TestRobotsAllow(t *testing.T) {
	for _, tt := range []struct {
		name, robots, path string
		want               bool
	}{
		{"no rules", "", "/", true},
		{"a page instead of rules", "<!doctype html>\n<title>Example: shop</title>", "/", true},
		{"PugBot turned away", "User-agent: PugBot\nDisallow: /", "/", false},
		{"in any case", "user-agent: pugbot\ndisallow: /", "/", false},
		{"with its version", "User-agent: PugBot/1.0\nDisallow: /", "/", false},
		{"with comments and other line ends", "\ufeffUser-agent: PugBot # ours\r\nDisallow: / # all of it\r\n", "/", false},
		{"in a group of several", "User-agent: Other\nUser-agent: PugBot\nDisallow: /", "/", false},
		{"with a line of another kind between", "User-agent: PugBot\nSitemap: https://example.com/s.xml\nDisallow: /", "/", false},
		{"everyone turned away", "User-agent: *\nDisallow: /", "/", false},
		{"everyone but PugBot", "User-agent: *\nDisallow: /\n\nUser-agent: PugBot\nAllow: /", "/", true},
		{"everyone but PugBot, with nothing disallowed", "User-agent: *\nDisallow: /\n\nUser-agent: PugBot\nDisallow:", "/", true},
		{"another path", "User-agent: *\nDisallow: /p/", "/", true},
		{"another robot", "User-agent: PugBotter\nDisallow: /", "/", true},
		{"both of its groups count", "User-agent: PugBot\nDisallow: /a/\n\nUser-agent: *\nDisallow: /\n\nUser-agent: PugBot\nDisallow: /b/", "/b/x.js", false},
		{"the longest rule wins", "User-agent: PugBot\nDisallow: /assets/\nAllow: /assets/index-", "/assets/index-A1.js", true},
		{"whatever the order", "User-agent: PugBot\nAllow: /\nDisallow: /assets/", "/assets/index-A1.js", false},
		{"allowed on a tie", "User-agent: PugBot\nDisallow: /a\nAllow: /a", "/a", true},
		{"a pattern to the end", "User-agent: PugBot\nDisallow: /*.js$", "/a.js", false},
		{"a pattern to the end, past it", "User-agent: PugBot\nDisallow: /*.js$", "/a.js?v=1", true},
		{"a pattern in the middle", "User-agent: PugBot\nDisallow: /*/private/*.js", "/x/private/y/a.js", false},
		{"a pattern whose parts overlap", "User-agent: PugBot\nDisallow: /aba*aba$", "/aba", true},
		{"rules before any name", "Disallow: /\nUser-agent: PugBot\nAllow: /a", "/b", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := robotsAllow([]byte(tt.robots), tt.path); got != tt.want {
				t.Errorf("robotsAllow(%q, %q) = %t, want %t", tt.robots, tt.path, got, tt.want)
			}
		})
	}
}
