package geo

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
)

// MMDBProvider resolves geo data by looking the visitor's IP up in an .mmdb file laid out
// like MaxMind's GeoIP2 city and country databases, which DB-IP's are too.
type MMDBProvider struct {
	db        *maxminddb.Reader
	noAddress sync.Once
}

type mmdbRecord struct {
	Continent struct {
		Code string `maxminddb:"code"`
	} `maxminddb:"continent"`
	Country struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"country"`
	Subdivisions []struct {
		Names mmdbNames `maxminddb:"names"`
	} `maxminddb:"subdivisions"`
	City struct {
		Names mmdbNames `maxminddb:"names"`
	} `maxminddb:"city"`
	Postal struct {
		Code string `maxminddb:"code"`
	} `maxminddb:"postal"`
	Location struct {
		Latitude  float64 `maxminddb:"latitude"`
		Longitude float64 `maxminddb:"longitude"`
		TimeZone  string  `maxminddb:"time_zone"`
	} `maxminddb:"location"`
}

type mmdbNames struct {
	English string `maxminddb:"en"`
}

// OpenMMDB refuses a file without countries, such as an ASN database, which would place nobody.
func OpenMMDB(path string) (*MMDBProvider, error) {
	// Not memory-mapped: a refresh that overwrites a mapped file in place crashes the server.
	data, err := os.ReadFile(path) //nolint:gosec // The operator names the file in PUG_GEOIP_FILE.
	if err != nil {
		return nil, err
	}
	db, err := maxminddb.OpenBytes(data)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	for network := range db.Networks() {
		var rec mmdbRecord
		if err := network.Decode(&rec); err == nil && IsCountryCode(rec.Country.ISOCode) {
			return &MMDBProvider{db: db}, nil
		}
	}
	return nil, fmt.Errorf("open %s: the %s database has no countries in MaxMind's layout", path, db.Metadata.DatabaseType)
}

// Database names the file's edition and the day it was built.
func (p *MMDBProvider) Database() string {
	return p.db.Metadata.DatabaseType + " " + p.db.Metadata.BuildTime().UTC().Format(time.DateOnly)
}

func (p *MMDBProvider) Locate(h http.Header) Location {
	ip, err := netip.ParseAddr(ClientIP(h))
	if err != nil {
		p.noAddress.Do(func() {
			slog.WarnContext(context.Background(), "a request had no usable visitor address, so PUG_GEOIP_FILE can't place it; "+
				"if no visitor gets a location, have the proxy send X-Forwarded-For")
		})
		return Location{}
	}
	var rec mmdbRecord
	// An IPv6 address in an IPv4-only file is an error. DB-IP writes an unknown country as "ZZ".
	if err := p.db.Lookup(ip).Decode(&rec); err != nil || !IsCountryCode(rec.Country.ISOCode) {
		return Location{}
	}

	// DB-IP adds the neighborhood, as in "Mumbai (Andheri East)", which would split a city into hundreds.
	city, _, _ := strings.Cut(rec.City.Names.English, " (")
	loc := Location{
		PropContinent:  rec.Continent.Code,
		PropCountry:    rec.Country.ISOCode,
		PropCity:       city,
		PropPostalCode: rec.Postal.Code,
		PropTimezone:   rec.Location.TimeZone,
	}
	if len(rec.Subdivisions) > 0 {
		loc[PropRegion] = rec.Subdivisions[0].Names.English
	}
	// A record without a position, as in a country file, reads as 0,0.
	if lat, long := rec.Location.Latitude, rec.Location.Longitude; lat != 0 || long != 0 {
		loc[PropLatitude] = strconv.FormatFloat(lat, 'f', -1, 64)
		loc[PropLongitude] = strconv.FormatFloat(long, 'f', -1, 64)
	}
	maps.DeleteFunc(loc, func(_, value string) bool { return value == "" })
	return loc
}
