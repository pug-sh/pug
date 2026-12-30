package orgs_test

import (
	"testing"

	orgs "github.com/pug-sh/pug/internal/core/orgs"
)

func TestInviteSender(t *testing.T) {
	const nina = "nina@example.com"
	for _, tt := range []struct {
		name        string
		displayName string
		email       string
		verified    bool
		wantName    string
		wantAddress string
	}{
		{"a name and an address", "Nina Berg", nina, true, "Nina Berg", nina},
		{"no name", "", nina, true, "", nina},
		{"a name of spaces", "  ", nina, true, "", nina},
		{"a name with a space at its end", "Nina Berg ", nina, true, "Nina Berg", nina},
		{"an address never proved", "Nina Berg", nina, false, "Nina Berg", ""},
		{"an account that is gone", "", "", false, "", ""},
		{"a name that is an address", "help@example.org", nina, true, "", nina},
		{"a name with an address in it", "Nina (help@example.org)", nina, true, "", nina},
		{"a name with a wide @", "help＠example.org", nina, true, "", nina},
		{"a name with a small @", "help﹫example.org", nina, true, "", nina},
		{"an address with every character one may have", "", "a.B1!#$%&'*+/=?^_`{|}~-@mail.example.com", true, "", "a.B1!#$%&'*+/=?^_`{|}~-@mail.example.com"},
		{"an address with another in it", "Nina Berg", "help@example.org (nina@example.com", true, "Nina Berg", ""},
		{"an address after a word", "Nina Berg", "Acme nina@example.com", true, "Nina Berg", ""},
		{"an address with a quoted part", "Nina Berg", `"nina berg"@example.com`, true, "Nina Berg", ""},
		{"an address with a line break", "Nina Berg", "nina\n@example.com", true, "Nina Berg", ""},
		{"an address with a line break at its end", "Nina Berg", "nina@example.com\n", true, "Nina Berg", ""},
		{"an address without a domain", "Nina Berg", "nina@", true, "Nina Berg", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			name, address := orgs.InviteSender(tt.displayName, tt.email, tt.verified)
			if name != tt.wantName || address != tt.wantAddress {
				t.Errorf("InviteSender = %q, %q; want %q, %q", name, address, tt.wantName, tt.wantAddress)
			}
		})
	}
}
