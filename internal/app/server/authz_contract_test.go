package server

import (
	"maps"
	"testing"

	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
)

// TestAssertServedServicesMatch exercises the runtime AUTHZ CONTRACT check used
// by start(): the mounted RPC-service set must equal the authz permission
// registry. It runs in short mode (no infra): it only exercises the pure
// comparison against pogrpc.ServedServiceNames().
func TestAssertServedServicesMatch(t *testing.T) {
	names := pogrpc.ServedServiceNames()
	if len(names) == 0 {
		t.Fatal("ServedServiceNames returned empty; expected the served RPC services")
	}

	full := make(map[string]bool, len(names))
	for _, n := range names {
		full[n] = true
	}

	// The exact served set satisfies the contract.
	if err := assertServedServicesMatch(full, nil); err != nil {
		t.Fatalf("full served set must satisfy the contract: %v", err)
	}

	// A service mounted without an authz decision must fail (the case the
	// contract exists to catch: a new service shipped without a registry entry).
	withExtra := map[string]bool{"bogus.unregistered.v1.Service": true}
	for n := range full {
		withExtra[n] = true
	}
	if err := assertServedServicesMatch(withExtra, nil); err == nil {
		t.Error("expected error for a mounted service with no authz decision")
	}

	// An authorized service that isn't mounted must also fail (stale registry).
	missing := make(map[string]bool, len(full))
	for n := range full {
		missing[n] = true
	}
	delete(missing, names[0])
	if err := assertServedServicesMatch(missing, nil); err == nil {
		t.Error("expected error for an authz decision with no mounted service")
	}

	// A configurable package's services may go unmounted, since CheckCompatibility then
	// reports the package disabled; another package's may not.
	withoutEvents := maps.Clone(full)
	delete(withoutEvents, "sdk.events.v1.EventsService")
	if err := assertServedServicesMatch(withoutEvents, map[string]bool{"sdk.events.v1": true}); err != nil {
		t.Errorf("an unmounted service of a configurable package must satisfy the contract: %v", err)
	}
	if err := assertServedServicesMatch(withoutEvents, map[string]bool{"shared.insights.v1": true}); err == nil {
		t.Error("expected error for an unmounted service whose own package is not configurable")
	}
}
