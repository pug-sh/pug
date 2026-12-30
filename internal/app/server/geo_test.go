package server

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"

	"github.com/pug-sh/pug/internal/geo"
)

func TestNewGeoProvider(t *testing.T) {
	t.Setenv("PUG_GEOIP_FILE", "")
	if p, err := newGeoProvider(t.Context()); err != nil || p != (geo.CloudflareProvider{}) {
		t.Errorf("no file: newGeoProvider = %T, %v, want Cloudflare's headers", p, err)
	}

	path := filepath.Join(t.TempDir(), "geo.mmdb")
	t.Setenv("PUG_GEOIP_FILE", path)
	if _, err := newGeoProvider(t.Context()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: newGeoProvider = %v, want fs.ErrNotExist", err)
	}

	tree, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: "Test", IncludeReservedNetworks: true})
	if err != nil {
		t.Fatal(err)
	}
	_, network, err := net.ParseCIDR("203.0.113.0/24")
	if err != nil {
		t.Fatal(err)
	}
	if err := tree.Insert(network, mmdbtype.Map{"country": mmdbtype.Map{"iso_code": mmdbtype.String("GB")}}); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := tree.WriteTo(f); err != nil {
		t.Fatal(err)
	}
	p, err := newGeoProvider(t.Context())
	if _, ok := p.(*geo.MMDBProvider); err != nil || !ok {
		t.Errorf("a file: newGeoProvider = %T, %v, want the file's provider", p, err)
	}
}
