package main

import "testing"

func TestResolveTakesTheOneFlagSetTrue(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		sent, ok bool
	}{
		{[]string{"--sent"}, true, true},
		{[]string{"--resend"}, false, true},
		{[]string{"--resend=false"}, false, false},
		{[]string{"--sent=false"}, false, false},
	} {
		cmd, _, err := newAffiliatesCmd().Find([]string{"resolve"})
		if err != nil {
			t.Fatalf("find resolve: %v", err)
		}
		if err := cmd.ParseFlags(tc.args); err != nil {
			t.Fatalf("parse %v: %v", tc.args, err)
		}
		if sent, err := resolveSent(cmd); sent != tc.sent || (err == nil) != tc.ok {
			t.Errorf("%v: resolveSent = %v, %v", tc.args, sent, err)
		}
	}
}
