package checkcompat_test

import (
	"maps"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	protocolv1 "github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/sdkcompat/checkcompat"
)

const (
	served     = int32(protocolv1.PackageStatus_PACKAGE_STATUS_SERVED)
	deprecated = int32(protocolv1.PackageStatus_PACKAGE_STATUS_DEPRECATED)
	disabled   = int32(protocolv1.PackageStatus_PACKAGE_STATUS_DISABLED)
	removed    = int32(protocolv1.PackageStatus_PACKAGE_STATUS_REMOVED)
)

// dynamic is m as verify and compare see it: decoded with a capture's descriptors, not as one
// of pug's generated types.
func dynamic(t *testing.T, m proto.Message) protoreflect.Message {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	d := dynamicpb.NewMessage(m.ProtoReflect().Descriptor())
	if err := proto.Unmarshal(b, d); err != nil {
		t.Fatal(err)
	}
	return d
}

func pkg(name string, minor int32, status protocolv1.PackageStatus) *protocolv1.Package {
	return protocolv1.Package_builder{Name: proto.String(name), Minor: proto.Int32(minor), Status: status.Enum()}.Build()
}

// TestJudge is an SDK's rule for one package it requires at minor need.
func TestJudge(t *testing.T) {
	for _, tt := range []struct {
		name   string
		need   int32
		p      checkcompat.Package
		listed bool
		want   checkcompat.Verdict
	}{
		{"served above", 3, checkcompat.Package{Minor: 4, Status: served}, true, checkcompat.Runs},
		{"served at", 3, checkcompat.Package{Minor: 3, Status: served}, true, checkcompat.Runs},
		{"deprecated at", 3, checkcompat.Package{Minor: 3, Status: deprecated}, true, checkcompat.Runs},
		{"served below", 3, checkcompat.Package{Minor: 2, Status: served}, true, checkcompat.Older},
		{"deprecated below", 3, checkcompat.Package{Minor: 2, Status: deprecated}, true, checkcompat.Older},
		{"unlisted", 3, checkcompat.Package{Minor: 4, Status: served}, false, checkcompat.Older},
		{"disabled", 3, checkcompat.Package{Minor: 5, Status: disabled}, true, checkcompat.Disabled},
		{"removed", 3, checkcompat.Package{Minor: 5, Status: removed}, true, checkcompat.Removed},
		{"no status", 3, checkcompat.Package{Minor: 5}, true, checkcompat.Unknown},
		{"a status from a later pug", 3, checkcompat.Package{Minor: 5, Status: 7}, true, checkcompat.Unknown},
		{"need 0", 0, checkcompat.Package{Minor: 0, Status: served}, true, checkcompat.Runs},
		{"need below 0", -1, checkcompat.Package{Minor: 0, Status: served}, true, checkcompat.Runs},
	} {
		if got := checkcompat.Judge(tt.need, tt.p, tt.listed); got != tt.want {
			t.Errorf("%s: Judge(%d, %+v, %v) = %d, want %d", tt.name, tt.need, tt.p, tt.listed, got, tt.want)
		}
	}
}

func TestRequires(t *testing.T) {
	req := dynamic(t, protocolv1.CheckCompatibilityRequest_builder{Sdk: proto.String("sdk-go"), SdkVersion: proto.String("0.0.4"),
		RequiredMinors: map[string]int32{"sdk.events.v1": 4, "sdk.profiles.v1": -1}}.Build())
	got, err := checkcompat.Requires(req)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int32{"sdk.events.v1": 4, "sdk.profiles.v1": -1}; !maps.Equal(got, want) {
		t.Errorf("Requires = %v, want %v", got, want)
	}
}

// An SDK keeps the first entry for a package, so a server can't override it with a later one.
func TestAnswerFirstEntryCounts(t *testing.T) {
	resp := dynamic(t, protocolv1.CheckCompatibilityResponse_builder{
		Packages: []*protocolv1.Package{
			pkg("sdk.events.v1", 2, protocolv1.PackageStatus_PACKAGE_STATUS_SERVED),
			pkg("sdk.profiles.v1", 1, protocolv1.PackageStatus_PACKAGE_STATUS_DEPRECATED),
			pkg("sdk.events.v1", 5, protocolv1.PackageStatus_PACKAGE_STATUS_SERVED),
			protocolv1.Package_builder{Name: proto.String("shared.insights.v1")}.Build(),
		},
		ServerVersion: proto.String("0.0.69"),
	}.Build())
	got, version, err := checkcompat.Answer(resp)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]checkcompat.Package{
		"sdk.events.v1":      {Minor: 2, Status: served},
		"sdk.profiles.v1":    {Minor: 1, Status: deprecated},
		"shared.insights.v1": {},
	}
	if !maps.Equal(got, want) || version != "0.0.69" {
		t.Errorf("Answer = %v, %q; want %v, %q", got, version, want, "0.0.69")
	}
}

// A capture's descriptors that describe the method with other messages give an error that
// names what is missing, never a panic.
func TestMissingFieldsAreErrors(t *testing.T) {
	other := dynamic(t, eventsv1.BatchCreateRequest_builder{}.Build())
	if _, err := checkcompat.Requires(other); err == nil || !strings.Contains(err.Error(), "required_minors") {
		t.Errorf("Requires of a %s: %v, want an error naming required_minors", other.Descriptor().FullName(), err)
	}
	if _, _, err := checkcompat.Answer(other); err == nil || !strings.Contains(err.Error(), "packages") {
		t.Errorf("Answer of a %s: %v, want an error naming packages", other.Descriptor().FullName(), err)
	}
}
