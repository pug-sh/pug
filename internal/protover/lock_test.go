package protover

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

// golden is the lock testdata/protocol.json and testdata/table.proto hold.
var golden = Lock{
	Unserved: []string{"sdk.devices.v1"},
	Packages: map[string]Entry{
		"sdk.events.v1":      {Minor: 3, Status: StatusServed, Internal: []string{"EventBatch"}, Digest: "sha256:aa"},
		"sdk.recordings.v1":  {Minor: 1, Status: StatusServed, Configurable: "S3-compatible storage", Digest: "sha256:bb"},
		"shared.insights.v1": {Minor: 2, Status: StatusDeprecated, Sunset: "2027-06-01", Digest: "sha256:cc"},
	},
}

func TestMarshalGolden(t *testing.T) {
	want, err := os.ReadFile("testdata/protocol.json")
	if err != nil {
		t.Fatal(err)
	}
	if got := golden.Marshal(); string(got) != string(want) {
		t.Errorf("Marshal:\n%s\nwant:\n%s", got, want)
	}
	parsed, err := ParseLock(want)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(parsed, golden) {
		t.Errorf("ParseLock = %#v, want %#v", parsed, golden)
	}
}

func TestParseLockRefuses(t *testing.T) {
	for name, doc := range map[string]string{
		"format 2":               `{"format": 2, "packages": {}}`,
		"no format":              `{"packages": {}}`,
		"unknown status":         `{"format": 1, "packages": {"sdk.x.v1": {"status": "gone"}}}`,
		"sunset format":          `{"format": 1, "packages": {"sdk.x.v1": {"sunset": "June 2027"}}}`,
		"configurable quote":     `{"format": 1, "packages": {"sdk.x.v1": {"configurable": "say \"hi\""}}}`,
		"internal name":          `{"format": 1, "packages": {"sdk.x.v1": {"internal": ["Event Batch"]}}}`,
		"unserved and versioned": `{"format": 1, "unserved": ["sdk.x.v1"], "packages": {"sdk.x.v1": {}}}`,
		"typo in a key":          `{"format": 1, "packages": {"sdk.x.v1": {"configurble": "S3"}}}`,
	} {
		if _, err := ParseLock([]byte(doc)); err == nil {
			t.Errorf("%s: parsed, want an error", name)
		}
	}
}

// A seed holds only the hand-written fields; make rpc fills in the rest.
func TestParseLockAcceptsSeed(t *testing.T) {
	got, err := ParseLock([]byte(`{"format": 1, "unserved": ["sdk.devices.v1"], "packages": {"sdk.events.v1": {"internal": ["EventBatch"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := Lock{
		Unserved: []string{"sdk.devices.v1"},
		Packages: map[string]Entry{"sdk.events.v1": {Internal: []string{"EventBatch"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseLock = %#v, want %#v", got, want)
	}
}

const d1, d2, d3, d9 = "sha256:d1", "sha256:d2", "sha256:d3", "sha256:d9"

// p is a lock holding sdk.x.v1 only, s a served entry, x what the protos hold
// for sdk.x.v1 alone.
func p(e Entry) Lock { return Lock{Packages: map[string]Entry{"sdk.x.v1": e}} }

func s(minor uint32, digest string) Entry {
	return Entry{Minor: minor, Status: StatusServed, Digest: digest}
}

func x(c Contract) map[string]Contract { return map[string]Contract{"sdk.x.v1": c} }

func TestUpdate(t *testing.T) {
	cases := []struct {
		name                string
		base, current, want Lock
		found               map[string]Contract
	}{
		{"new package", Lock{}, Lock{}, p(s(1, d1)), x(Contract{Digest: d1})},
		{"same digest", p(s(4, d1)), Lock{}, p(s(4, d1)), x(Contract{Digest: d1})},
		{"changed digest", p(s(4, d1)), Lock{}, p(s(5, d2)), x(Contract{Digest: d2})},
		{"second change in one PR", p(s(4, d1)), p(s(5, d2)), p(s(5, d3)), x(Contract{Digest: d3})},
		{
			"deprecated service", p(s(4, d1)), Lock{},
			p(Entry{Minor: 4, Status: StatusDeprecated, Digest: d1}),
			x(Contract{Digest: d1, Deprecated: true}),
		},
		{
			"hand-written fields kept", p(s(4, d1)),
			p(Entry{Sunset: "2027-06-01", Configurable: "S3", Internal: []string{"Batch"}}),
			p(Entry{Minor: 4, Status: StatusDeprecated, Sunset: "2027-06-01", Configurable: "S3", Internal: []string{"Batch"}, Digest: d1}),
			x(Contract{Digest: d1, Deprecated: true}),
		},
		{
			"removed kept", p(Entry{Minor: 4, Status: StatusRemoved, Digest: d1}),
			p(Entry{Status: StatusRemoved}),
			p(Entry{Minor: 4, Status: StatusRemoved, Digest: d1}),
			x(Contract{Digest: d1}),
		},
		{
			// The usual path to removal: deprecated first, then marked removed
			// while the protos still say deprecated.
			"removed beats deprecated", p(s(4, d1)),
			p(Entry{Status: StatusRemoved}),
			p(Entry{Minor: 4, Status: StatusRemoved, Digest: d1}),
			x(Contract{Digest: d1, Deprecated: true}),
		},
		{
			// An import's change reaches a removed package's digest. Its version
			// stays the one it was last served at.
			"removed keeps its minor when the protos change", p(Entry{Minor: 4, Status: StatusRemoved, Digest: d1}),
			p(Entry{Status: StatusRemoved}),
			p(Entry{Minor: 4, Status: StatusRemoved, Digest: d1}),
			x(Contract{Digest: d2}),
		},
		{
			"removed in the PR that changes its protos", p(s(4, d1)),
			p(Entry{Status: StatusRemoved}),
			p(Entry{Minor: 4, Status: StatusRemoved, Digest: d1}),
			x(Contract{Digest: d2}),
		},
		{
			"removed and gone from proto", p(s(4, d1)),
			p(Entry{Minor: 4, Status: StatusRemoved, Digest: d1}),
			p(Entry{Minor: 4, Status: StatusRemoved, Digest: d1}),
			map[string]Contract{},
		},
		{
			// Nobody edits a minor or a digest by hand, and if someone does, the
			// version main last served the package at still wins.
			"removed and gone from proto, edited by hand", p(s(4, d1)),
			p(Entry{Minor: 9, Status: StatusRemoved, Digest: d9}),
			p(Entry{Minor: 4, Status: StatusRemoved, Digest: d1}),
			map[string]Contract{},
		},
		{
			"unserved kept", Lock{}, Lock{Unserved: []string{"sdk.y.v1"}},
			Lock{Unserved: []string{"sdk.y.v1"}, Packages: map[string]Entry{"sdk.x.v1": s(1, d1)}},
			map[string]Contract{"sdk.x.v1": {Digest: d1}, "sdk.y.v1": {Digest: d9}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Update(c.base, c.current, c.found)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("Update = %#v\nwant %#v", got, c.want)
			}
		})
	}
}

func TestUpdateRefuses(t *testing.T) {
	cases := []struct {
		name          string
		base, current Lock
		found         map[string]Contract
		contains      string
	}{
		{"gone from proto", p(s(4, d1)), Lock{}, map[string]Contract{}, "mark it removed"},
		{"versioned on main, now unserved", p(s(4, d1)), Lock{Unserved: []string{"sdk.x.v1"}}, x(Contract{Digest: d1}), "mark it removed"},
		{
			"removed on main, now unserved", p(Entry{Minor: 4, Status: StatusRemoved, Digest: d1}),
			Lock{Unserved: []string{"sdk.x.v1"}}, x(Contract{Digest: d1}), "leaves only as removed",
		},
		{"unserved names no package", Lock{}, Lock{Unserved: []string{"sdk.nope.v1"}}, map[string]Contract{}, "sdk.nope.v1"},
		{"sunset without deprecation", Lock{}, p(Entry{Sunset: "2027-06-01"}), x(Contract{Digest: d1}), "sunset"},
		{
			"sunset kept on removal", p(s(4, d1)),
			p(Entry{Minor: 4, Status: StatusRemoved, Sunset: "2027-06-01", Digest: d1}),
			map[string]Contract{}, "sunset",
		},
		{
			"entry for no package", Lock{},
			Lock{Packages: map[string]Entry{"sdk.nope.v1": {Internal: []string{"X"}}}},
			map[string]Contract{}, "sdk.nope.v1",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Update(c.base, c.current, c.found); err == nil || !strings.Contains(err.Error(), c.contains) {
				t.Errorf("Update = %v, want an error containing %q", err, c.contains)
			}
		})
	}
}
