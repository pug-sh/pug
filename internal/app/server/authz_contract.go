package server

import (
	"fmt"
	"strings"

	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
)

// assertServedServicesMatch verifies the set of RPC services mounted by start()
// matches the authz permission registry (pogrpc.ServedServiceNames). A mismatch
// is a wiring bug, either a service mounted without an authz decision or an
// authz decision with no mounted service, so start() fails fast rather than
// serve an unauthorized (or dead) route.
//
// One unmounted service is not a bug: one whose package configurable names,
// such as "sdk.recordings.v1". The version table marks such a package as served
// only when the deployment configures it, and CheckCompatibility reports it as disabled when
// the server leaves it unmounted.
//
// This is the SERVICE-level half of the "no RPC ships without an authz decision"
// contract: the mounted services and the registry's are the same set. The
// PROCEDURE-level half, that the registry's procedures and the generated ones
// are the same set, is rpc.AssertRegistryMatchesServedProcedures, which start()
// runs right after this and which rpc.TestPermissionRegistryCoversAllProcedures
// also asserts in CI. Together they close the loop: a service can't be mounted
// without an authz decision, and a method can't be served without one either.
func assertServedServicesMatch(mounted, configurable map[string]bool) error {
	authorized := make(map[string]bool, len(mounted))
	for _, name := range pogrpc.ServedServiceNames() {
		authorized[name] = true
	}
	for name := range mounted {
		if !authorized[name] {
			return fmt.Errorf("server: RPC service %q is mounted but has no authz decision in the permission registry", name)
		}
	}
	for name := range authorized {
		pkg := name[:max(strings.LastIndexByte(name, '.'), 0)]
		if !mounted[name] && !configurable[pkg] {
			return fmt.Errorf("server: authz registry lists %q but it is not mounted", name)
		}
	}
	return nil
}
