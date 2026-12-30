package server

import (
	"testing"

	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
	protocolrpc "github.com/pug-sh/pug/internal/app/server/rpc/public/protocol"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1/sdkprofilesv1connect"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/recordings/v1/sdkrecordingsv1connect"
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

// Without file storage, start leaves session replay's uploads unmounted, and with
// PUG_PROFILES_ENABLED=false, identify.
func TestServerStartsWithoutConfigurableServices(t *testing.T) {
	mounted := map[string]bool{}
	for _, name := range pogrpc.ServedServiceNames() {
		mounted[name] = true
	}
	delete(mounted, sdkrecordingsv1connect.RecordingsServiceName)
	delete(mounted, sdkprofilesv1connect.ProfilesSDKServiceName)

	table := protocolrpc.Table()
	if err := assertServedServicesMatch(mounted, protocolrpc.ConfigurablePackages(table)); err != nil {
		t.Error(err)
	}
	if _, err := protocolrpc.Answer(table, mounted, ""); err != nil {
		t.Error(err)
	}
}
