package protocol

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1"
)

// fixture is the version table the handler tests share, with the services a
// server mounted for it: one package served, one configurable and off, one
// deprecated with a sunset, one removed. answer is Answer's response for them.
func fixture(t *testing.T) (table []*protocolv1.TableEntry, mounted map[string]bool, answer *protocolv1.CheckCompatibilityResponse) {
	t.Helper()
	served, deprecated, removed := protocolv1.PackageStatus_PACKAGE_STATUS_SERVED.Enum(), protocolv1.PackageStatus_PACKAGE_STATUS_DEPRECATED.Enum(), protocolv1.PackageStatus_PACKAGE_STATUS_REMOVED.Enum()
	table = []*protocolv1.TableEntry{
		protocolv1.TableEntry_builder{Name: proto.String("sdk.events.v1"), Minor: proto.Int32(4), Status: served}.Build(),
		protocolv1.TableEntry_builder{Name: proto.String("sdk.recordings.v1"), Minor: proto.Int32(1), Status: served, ConfigurationRequirement: proto.String("S3-compatible storage")}.Build(),
		protocolv1.TableEntry_builder{Name: proto.String("shared.insights.v1"), Minor: proto.Int32(2), Status: deprecated, SunsetDate: proto.String("2027-06-01")}.Build(),
		protocolv1.TableEntry_builder{Name: proto.String("shared.old.v1"), Minor: proto.Int32(7), Status: removed}.Build(),
	}
	mounted = map[string]bool{
		"sdk.events.v1.EventsService":        true,
		"shared.insights.v1.InsightsService": true,
		"public.auth.v1.AuthService":         true,
		"dashboard.orgs.v1.OrgsService":      true,
	}
	answer, err := Answer(table, mounted, "")
	if err != nil {
		t.Fatal(err)
	}
	return table, mounted, answer
}

func TestTableReadsGeneratedOptions(t *testing.T) {
	table := Table()
	if len(table) == 0 {
		t.Fatal("Table() is empty")
	}
	if !slices.IsSortedFunc(table, func(a, b *protocolv1.TableEntry) int { return strings.Compare(a.GetName(), b.GetName()) }) {
		t.Error("Table() is not sorted by name")
	}
	i := slices.IndexFunc(table, func(e *protocolv1.TableEntry) bool { return e.GetName() == "sdk.events.v1" })
	if i < 0 {
		t.Fatal("Table() has no sdk.events.v1")
	}
	if e := table[i]; e.GetMinor() < 1 || e.GetStatus() != protocolv1.PackageStatus_PACKAGE_STATUS_SERVED {
		t.Errorf("sdk.events.v1: minor %d, %s; want minor 1 or more, PACKAGE_STATUS_SERVED", e.GetMinor(), e.GetStatus())
	}
}

func TestAnswer(t *testing.T) {
	table, mounted, _ := fixture(t)
	pkg := func(name string, minor int32, status protocolv1.PackageStatus) *protocolv1.Package {
		return protocolv1.Package_builder{Name: proto.String(name), Minor: proto.Int32(minor), Status: status.Enum()}.Build()
	}
	insights := pkg("shared.insights.v1", 2, protocolv1.PackageStatus_PACKAGE_STATUS_DEPRECATED)
	insights.SetSunsetDate("2027-06-01")
	want := protocolv1.CheckCompatibilityResponse_builder{
		Packages: []*protocolv1.Package{
			pkg("sdk.events.v1", 4, protocolv1.PackageStatus_PACKAGE_STATUS_SERVED),
			pkg("sdk.recordings.v1", 1, protocolv1.PackageStatus_PACKAGE_STATUS_DISABLED),
			insights,
			pkg("shared.old.v1", 7, protocolv1.PackageStatus_PACKAGE_STATUS_REMOVED),
		},
		ServerVersion: proto.String("0.0.72"),
	}.Build()
	got, err := Answer(table, mounted, "0.0.72")
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, want) {
		t.Errorf("Answer = %v\nwant %v", got, want)
	}

	got, err = Answer(table, mounted, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.HasServerVersion() {
		t.Errorf("Answer with no version: server_version = %q, want unset", got.GetServerVersion())
	}

	mounted["sdk.recordings.v1.RecordingsService"] = true
	got, err = Answer(table, mounted, "")
	if err != nil {
		t.Fatal(err)
	}
	if s := got.GetPackages()[1].GetStatus(); s != protocolv1.PackageStatus_PACKAGE_STATUS_SERVED {
		t.Errorf("recordings mounted: status %s, want PACKAGE_STATUS_SERVED", s)
	}
}

func TestAnswerRefuses(t *testing.T) {
	cases := []struct {
		name   string
		change func(mounted map[string]bool)
		names  string
	}{
		{"mounted with no entry", func(m map[string]bool) { m["sdk.new.v1.NewService"] = true }, "sdk.new.v1"},
		{"served and not mounted", func(m map[string]bool) { delete(m, "sdk.events.v1.EventsService") }, "sdk.events.v1"},
		{"removed and mounted", func(m map[string]bool) { m["shared.old.v1.OldService"] = true }, "shared.old.v1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			table, mounted, _ := fixture(t)
			c.change(mounted)
			if _, err := Answer(table, mounted, ""); err == nil || !strings.Contains(err.Error(), c.names) {
				t.Errorf("Answer = %v, want an error naming %s", err, c.names)
			}
		})
	}
}

// A versioned package nothing mounts is one of two kinds: one no release has
// served yet, which belongs under unserved, or one being taken away, which is
// marked removed. The error names every fix. Offered only removed, someone
// holding a new package back would mark it removed, and the release that
// ships would tell the compatibility page it was taken away.
func TestAnswerUnmountedNamesEveryFix(t *testing.T) {
	table, mounted, _ := fixture(t)
	delete(mounted, "sdk.events.v1.EventsService")
	_, err := Answer(table, mounted, "")
	if err == nil {
		t.Fatal("Answer = nil, want an error")
	}
	for _, fix := range []string{"mount it", "unserved", "removed"} {
		if !strings.Contains(err.Error(), fix) {
			t.Errorf("Answer = %v, want it to name the fix %q", err, fix)
		}
	}
}

// make rpc writes only served, deprecated and removed. Disabled is a server's
// to say, by its configuration, and a table holding it, unspecified, or a
// status this binary has no name for was edited by hand.
func TestAnswerRefusesTableStatus(t *testing.T) {
	for _, status := range []protocolv1.PackageStatus{
		protocolv1.PackageStatus_PACKAGE_STATUS_DISABLED,
		protocolv1.PackageStatus_PACKAGE_STATUS_UNSPECIFIED,
		protocolv1.PackageStatus(9),
	} {
		table, mounted, _ := fixture(t)
		table = append(table, protocolv1.TableEntry_builder{Name: proto.String("sdk.x.v1"), Minor: proto.Int32(1), Status: status.Enum()}.Build())
		if _, err := Answer(table, mounted, ""); err == nil || !strings.Contains(err.Error(), "sdk.x.v1") {
			t.Errorf("%s: Answer = %v, want an error naming sdk.x.v1", status, err)
		}
	}
}
