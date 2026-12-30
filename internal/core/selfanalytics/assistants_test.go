package selfanalytics

import (
	"testing"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
)

func TestAssistants(t *testing.T) {
	f := newFixture(t)
	ada, demo := f.newCustomer("ada@example.com", day(1)), f.newCustomer(coreauth.DemoUserEmail, day(1))
	// used and revoked are days of December, or 0 for never.
	grant := func(customer string, used, revoked int) string {
		id := newID()
		f.exec(`insert into mcp_grants (client_id, client_name, code_challenge, code_expires_at, code_hash, customer_id, id, redirect_uri, create_time)
			values ('https://assistant.example', 'Assistant', '', $1, $2, $3, $4, '', $1)`, day(1), newID(), customer, id)
		if used > 0 {
			f.exec("update mcp_grants set code_used_at = $1 where id = $2", day(used), id)
		}
		if revoked > 0 {
			f.exec("update mcp_grants set revoke_time = $1 where id = $2", day(revoked), id)
		}
		return id
	}
	on, off := grant(ada, 2, 0), grant(ada, 3, 4)
	grant(ada, 0, 0) // approved, and the assistant never came back
	grant(ada, 0, 5)
	grant(demo, 2, 3)
	f.exec("update mcp_grants set project_id = $1 where id = $2", f.project, grant(ada, 2, 3)) // pug ended all of these itself

	s := f.service()
	got := f.tells(s, s.assistants, "integration_connected "+on, "integration_connected "+off, "integration_disconnected "+off)
	check(t, "connected", got["integration_connected "+on], ada, day(2), props{"integrationId": text(on), "integrationType": text("mcp")})
	check(t, "connected for a day", got["integration_connected "+off], ada, day(3), props{"integrationId": text(off), "integrationType": text("mcp")})
	check(t, "disconnected", got["integration_disconnected "+off], ada, day(4), props{"integrationId": text(off), "integrationType": text("mcp")})

	f.exec("update mcp_grants set revoke_time = $1 where id = $2", day(6), on)
	if err := f.service().assistants(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rows, _, _ := f.outbox(); rows != 4 {
		t.Errorf("%d events are stored, want the 3 and the one about the later disconnection", rows)
	}
}
