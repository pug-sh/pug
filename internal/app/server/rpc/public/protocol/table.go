package protocol

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1"
)

// Table is the version table make rpc generated into table.proto: every
// SDK-facing package's minor and status, sorted by package name.
func Table() []*protocolv1.TableEntry {
	return proto.GetExtension(protocolv1.File_public_protocol_v1_table_proto.Options(), protocolv1.E_Packages).([]*protocolv1.TableEntry)
}

// ConfigurablePackages names the table's packages a deployment may leave off
// by configuration. Answer reports one it didn't mount as disabled.
func ConfigurablePackages(table []*protocolv1.TableEntry) map[string]bool {
	out := map[string]bool{}
	for _, e := range table {
		if e.GetConfigurationRequirement() != "" && e.GetStatus() != protocolv1.PackageStatus_PACKAGE_STATUS_REMOVED {
			out[e.GetName()] = true
		}
	}
	return out
}

// Answer builds the response CheckCompatibility gives every caller, from the table and the
// full names of the services this server mounted. It refuses a table that
// disagrees with what is mounted: a package served with no version, a package
// served that the table removed, or a versioned package missing with no
// configuration to explain it.
func Answer(table []*protocolv1.TableEntry, mounted map[string]bool, serverVersion string) (*protocolv1.CheckCompatibilityResponse, error) {
	served := map[string]bool{}
	for service := range mounted {
		pkg := service[:max(strings.LastIndexByte(service, '.'), 0)]
		if strings.HasPrefix(pkg, "sdk.") || strings.HasPrefix(pkg, "shared.") {
			served[pkg] = true
		}
	}
	entries := map[string]*protocolv1.TableEntry{}
	for _, e := range table {
		entries[e.GetName()] = e
	}
	for _, pkg := range slices.Sorted(maps.Keys(served)) {
		e, ok := entries[pkg]
		switch {
		case !ok:
			return nil, fmt.Errorf("%s is mounted but the version table has no entry for it", pkg)
		case e.GetStatus() == protocolv1.PackageStatus_PACKAGE_STATUS_REMOVED:
			return nil, fmt.Errorf("%s is mounted but the version table marks it removed", pkg)
		}
	}

	var packages []*protocolv1.Package
	for _, e := range table {
		p := protocolv1.Package_builder{Name: proto.String(e.GetName()), Minor: proto.Int32(e.GetMinor())}.Build()
		switch e.GetStatus() {
		case protocolv1.PackageStatus_PACKAGE_STATUS_SERVED, protocolv1.PackageStatus_PACKAGE_STATUS_DEPRECATED:
			switch {
			case served[e.GetName()]:
				p.SetStatus(e.GetStatus())
				if e.GetSunsetDate() != "" {
					p.SetSunsetDate(e.GetSunsetDate())
				}
			case e.GetConfigurationRequirement() != "":
				p.SetStatus(protocolv1.PackageStatus_PACKAGE_STATUS_DISABLED)
			default:
				return nil, fmt.Errorf("%s is versioned but not mounted, and nothing configures it off: mount it, or in protocol.json list it as unserved if no release has served it, or mark it removed if one has (docs/architecture/protocol.md)", e.GetName())
			}
		case protocolv1.PackageStatus_PACKAGE_STATUS_REMOVED:
			p.SetStatus(protocolv1.PackageStatus_PACKAGE_STATUS_REMOVED)
		case protocolv1.PackageStatus_PACKAGE_STATUS_DISABLED:
			fallthrough
		default:
			// make rpc writes only served, deprecated and removed. Disabled is a
			// server's to say, by its configuration, so a table holding it,
			// unspecified, or a status this binary has no name for was edited by
			// hand.
			return nil, fmt.Errorf("the version table gives %s status %s; make rpc writes only served, deprecated and removed", e.GetName(), e.GetStatus())
		}
		packages = append(packages, p)
	}
	res := protocolv1.CheckCompatibilityResponse_builder{Packages: packages}.Build()
	if serverVersion != "" {
		res.SetServerVersion(serverVersion)
	}
	return res, nil
}
