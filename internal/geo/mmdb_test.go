package geo

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/oschwald/maxminddb-golang/v2"
)

func english(name string) mmdbtype.Map {
	return mmdbtype.Map{"names": mmdbtype.Map{"en": mmdbtype.String(name)}}
}

func country(continent, code string) mmdbtype.Map {
	return mmdbtype.Map{
		"continent": mmdbtype.Map{"code": mmdbtype.String(continent)},
		"country":   mmdbtype.Map{"iso_code": mmdbtype.String(code)},
	}
}

func writeMMDB(t *testing.T, ipVersion int, networks map[string]mmdbtype.Map) string {
	t.Helper()
	tree, err := mmdbwriter.New(mmdbwriter.Options{
		DatabaseType: "Test", BuildEpoch: 1700000000, IPVersion: ipVersion, IncludeReservedNetworks: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for cidr, record := range networks {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		if err := tree.Insert(network, record); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "geo.mmdb")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tree.WriteTo(f); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func openMMDB(t *testing.T, path string) *MMDBProvider {
	t.Helper()
	p, err := OpenMMDB(path)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func forwardedFor(ip string) http.Header {
	return http.Header{"X-Forwarded-For": {ip}}
}

func TestMMDBProvider_Locate(t *testing.T) {
	full := country("EU", "GB")
	full["subdivisions"] = mmdbtype.Slice{english("England"), english("Greater London")}
	full["city"] = english("London (Camden Town)")
	full["postal"] = mmdbtype.Map{"code": mmdbtype.String("NW1")}
	full["location"] = mmdbtype.Map{
		"latitude": mmdbtype.Float64(51.5142), "longitude": mmdbtype.Float64(-0.0931),
		"time_zone": mmdbtype.String("Europe/London"),
	}
	fullLoc := Location{
		PropContinent: "EU", PropCountry: "GB", PropRegion: "England", PropCity: "London", PropPostalCode: "NW1",
		PropLatitude: "51.5142", PropLongitude: "-0.0931", PropTimezone: "Europe/London",
	}
	equator := country("AS", "ID")
	equator["city"] = english("Lubuk Sikaping")
	equator["location"] = mmdbtype.Map{"latitude": mmdbtype.Float64(0), "longitude": mmdbtype.Float64(100.4)}
	unknown := country("ZZ", "ZZ")
	unknown["location"] = mmdbtype.Map{"latitude": mmdbtype.Float64(0), "longitude": mmdbtype.Float64(0)}

	p := openMMDB(t, writeMMDB(t, 6, map[string]mmdbtype.Map{
		"203.0.113.0/24":  full,
		"2001:db8::/32":   equator,
		"198.51.100.0/24": country("AS", "IN"),
		"192.0.2.0/24":    unknown,
	}))
	for name, tt := range map[string]struct {
		headers http.Header
		want    Location
	}{
		"city record": {forwardedFor("203.0.113.7, 10.0.0.1"), fullLoc},
		"IPv6": {forwardedFor("2001:db8::7"), Location{
			PropContinent: "AS", PropCountry: "ID", PropCity: "Lubuk Sikaping", PropLatitude: "0", PropLongitude: "100.4",
		}},
		"country-only record":    {forwardedFor("198.51.100.7"), Location{PropContinent: "AS", PropCountry: "IN"}},
		"unknown country":        {forwardedFor("192.0.2.7"), Location{}},
		"address not in file":    {forwardedFor("10.0.0.1"), Location{}},
		"no address":             {http.Header{}, Location{}},
		"Cloudflare's own geo":   {http.Header{"Cf-Connecting-Ip": {"203.0.113.7"}, "Cf-Ipcountry": {"US"}}, fullLoc},
		"only Cloudflare's geo":  {http.Header{"Cf-Ipcountry": {"US"}}, Location{}},
		"address not an address": {forwardedFor("unknown"), Location{}},
	} {
		if got := p.Locate(tt.headers); !maps.Equal(got, tt.want) {
			t.Errorf("%s: Locate = %v, want %v", name, got, tt.want)
		}
	}
	if got, want := p.Database(), "Test 2023-11-14"; got != want {
		t.Errorf("Database = %q, want %q", got, want)
	}
}

func TestMMDBProvider_LocateIPv6InAnIPv4File(t *testing.T) {
	p := openMMDB(t, writeMMDB(t, 4, map[string]mmdbtype.Map{"203.0.113.0/24": country("EU", "GB")}))
	if got := p.Locate(forwardedFor("2001:db8::7")); len(got) != 0 {
		t.Errorf("Locate = %v, want nothing", got)
	}
}

func TestMMDBProvider_WarnsOnceWithoutAnAddress(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	p := openMMDB(t, writeMMDB(t, 6, map[string]mmdbtype.Map{"203.0.113.0/24": country("EU", "GB")}))
	p.Locate(forwardedFor("203.0.113.7"))
	if logs.Len() != 0 {
		t.Errorf("a request with an address logged %q", logs.String())
	}
	p.Locate(forwardedFor("203.0.113.7:51234"))
	p.Locate(http.Header{})
	if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "level=WARN") || strings.Contains(got, "203.0.113.7") {
		t.Errorf("two requests without a usable address logged %q, want one warning that doesn't name an address", got)
	}
}

func TestMMDBProvider_SurvivesItsFileBeingOverwritten(t *testing.T) {
	path := writeMMDB(t, 6, map[string]mmdbtype.Map{"203.0.113.0/24": country("EU", "GB")})
	p := openMMDB(t, path)
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	if got := p.Locate(forwardedFor("203.0.113.7"))[PropCountry]; got != "GB" {
		t.Errorf("$country = %q after the file was emptied, want GB", got)
	}
}

func TestOpenMMDB_RefusesAFileThatPlacesNobody(t *testing.T) {
	if _, err := OpenMMDB(filepath.Join(t.TempDir(), "missing.mmdb")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: OpenMMDB = %v, want fs.ErrNotExist", err)
	}

	gzipped := filepath.Join(t.TempDir(), "geo.mmdb.gz")
	if err := os.WriteFile(gzipped, []byte("\x1f\x8b\x08\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenMMDB(gzipped); !errors.As(err, new(maxminddb.InvalidDatabaseError)) {
		t.Errorf("gzipped file: OpenMMDB = %v, want an InvalidDatabaseError", err)
	}

	for name, record := range map[string]mmdbtype.Map{
		"ASN database":            {"autonomous_system_number": mmdbtype.Uint32(64496)},
		"countries as plain text": {"country": mmdbtype.String("GB")},
	} {
		if _, err := OpenMMDB(writeMMDB(t, 6, map[string]mmdbtype.Map{"203.0.113.0/24": record})); err == nil {
			t.Errorf("%s: OpenMMDB accepted it", name)
		}
	}
}
