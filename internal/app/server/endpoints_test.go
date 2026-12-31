package server

import (
	"bytes"
	"testing"

	"connectrpc.com/connect"

	coreendpoints "github.com/pug-sh/pug/internal/core/endpoints"
	endpointv1 "github.com/pug-sh/pug/internal/gen/proto/public/endpoint/v1"
)

// The answer is signed with the server's secret, and an internal network's address counts as a visitor's only when it is
// allowed to.
func TestNewEndpointCheck(t *testing.T) {
	secret, challenge := []byte("a secret"), []byte("a challenge of the check")
	prover, err := coreendpoints.NewProver(secret)
	if err != nil {
		t.Fatal(err)
	}
	for setting, allowed := range map[string]bool{"": false, "true": true} {
		t.Setenv("PUG_PROXY_ALLOW_PRIVATE", setting)
		_, answers, err := newEndpointCheck(t.Context(), secret)
		if err != nil {
			t.Fatal(err)
		}
		req := connect.NewRequest(endpointv1.CheckRequest_builder{Challenge: challenge}.Build())
		req.Header().Set("CF-Connecting-IP", "198.51.100.4")
		req.Header().Set("X-Pug-Visitor", "ip=10.0.0.5")
		resp, err := answers.Check(t.Context(), req)
		if err != nil || !bytes.Equal(resp.Msg.GetProof(), prover.Prove(challenge)) || resp.Msg.GetVisitorPassedOn() != allowed {
			t.Errorf("PUG_PROXY_ALLOW_PRIVATE=%q: %v, %v; want proof, and the visitor %t", setting, resp, err, allowed)
		}
	}
	t.Setenv("PUG_PROXY_ALLOW_PRIVATE", "perhaps")
	if _, _, err := newEndpointCheck(t.Context(), secret); err == nil {
		t.Error("PUG_PROXY_ALLOW_PRIVATE=perhaps: want a startup error")
	}
}
