package server

import "testing"

func TestNewAffiliates(t *testing.T) {
	for _, tc := range []struct {
		secret, orgID string
		on, fails     bool
	}{
		{},
		{secret: "sec", orgID: "org", on: true},
		{secret: "sec", fails: true},
		{orgID: "org", fails: true},
	} {
		t.Setenv("PUG_ENDORSELY_API_SECRET", tc.secret)
		t.Setenv("PUG_ENDORSELY_ORG_ID", tc.orgID)
		svc, err := newAffiliates(t.Context(), nil)
		if (err != nil) != tc.fails || (svc != nil) != tc.on {
			t.Errorf("secret %q, org %q: newAffiliates = %v, %v", tc.secret, tc.orgID, svc, err)
		}
	}
}
