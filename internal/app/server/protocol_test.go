package server

import (
	"testing"

	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
	protocolrpc "github.com/pug-sh/pug/internal/app/server/rpc/public/protocol"
)

// start mounts every service of the authz registry, then answers CheckCompatibility from
// the version table, and fails when the two disagree: a package protocol.json
// lists as unserved while the registry serves it, or a versioned package the
// registry dropped. This finds that disagreement in CI, before a deploy does.
func TestVersionTableMatchesServedServices(t *testing.T) {
	mounted := map[string]bool{}
	for _, name := range pogrpc.ServedServiceNames() {
		mounted[name] = true
	}
	if _, err := protocolrpc.Answer(protocolrpc.Table(), mounted, ""); err != nil {
		t.Fatal(err)
	}
}
