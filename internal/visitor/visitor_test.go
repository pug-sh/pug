package visitor_test

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/botdetect"
	"github.com/pug-sh/pug/internal/geo"
	"github.com/pug-sh/pug/internal/visitor"
)

func header(values ...string) http.Header {
	h := http.Header{}
	for _, v := range values {
		h.Add(visitor.Header, v)
	}
	return h
}

func TestFromHeader(t *testing.T) {
	const ip = "203.0.113.7"
	place := func(prop, value string) visitor.Visitor {
		return visitor.Visitor{IP: ip, Place: geo.Location{prop: value}}
	}
	alone := visitor.Visitor{IP: ip, Place: geo.Location{}}
	for _, tc := range []struct {
		name   string
		header http.Header
		want   visitor.Visitor
	}{
		{"everything", header("ip=203.0.113.7&asn=3320&continent=EU&country=DE&region=Berlin&city=Berlin&postalCode=10115&metroCode=807" +
			"&latitude=52.52&longitude=-13.4&timezone=Europe/Berlin&by=cloudflare/1&at=www.example.com/data"), visitor.Visitor{
			IP: ip, ASN: "3320", Proxy: "cloudflare/1", At: "www.example.com/data",
			Place: geo.Location{
				geo.PropContinent: "EU", geo.PropCountry: "DE", geo.PropRegion: "Berlin", geo.PropCity: "Berlin", geo.PropPostalCode: "10115",
				geo.PropMetroCode: "807", geo.PropLatitude: "52.52", geo.PropLongitude: "-13.4", geo.PropTimezone: "Europe/Berlin",
			},
		}},
		{"only the address, as a line of nginx sends it", header("ip=203.0.113.7"), alone},
		{"an IPv6 address", header("ip=2001:0DB8::0001"), visitor.Visitor{IP: "2001:db8::1", Place: geo.Location{}}},
		{"an IPv6 address, encoded", header("ip=2001%3Adb8%3A%3A1"), visitor.Visitor{IP: "2001:db8::1", Place: geo.Location{}}},
		{"IPv4 in IPv6", header("ip=::ffff:203.0.113.7"), alone},
		{"a private address, as in an intranet", header("ip=10.1.2.3"), visitor.Visitor{IP: "10.1.2.3", Place: geo.Location{}}},
		{"two headers", header("ip=203.0.113.7", "ip=198.51.100.9"), alone},
		{"a name twice", header("ip=203.0.113.7&ip=198.51.100.9"), alone},
		{"names nobody knows yet", header("key=abc&ip=203.0.113.7&later=1&flag"), alone},
		{"a broken value spoils itself alone", header("ip=203.0.113.7&city=%zz&country=DE"), place(geo.PropCountry, "DE")},
		{"a semicolon", header("ip=203.0.113.7&city=A;B"), place(geo.PropCity, "A;B")},
		{"a space as a plus", header("ip=203.0.113.7&city=New+York"), place(geo.PropCity, "New York")},
		{"a space, encoded", header("ip=203.0.113.7&city=New%20York"), place(geo.PropCity, "New York")},
		{"an accent, encoded", header("ip=203.0.113.7&city=M%C3%BCnchen"), place(geo.PropCity, "München")},
		{"the place of the proxy, whose host has no capitals", header("ip=203.0.113.7&at=WWW.Example.com/Data"), visitor.Visitor{IP: ip, Place: geo.Location{}, At: "www.example.com/Data"}},
		{"1,024 bytes", header("ip=203.0.113.7&later=" + strings.Repeat("x", 1024-len("ip=203.0.113.7&later="))), alone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := visitor.FromHeader(tc.header)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("FromHeader = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

// What an event can't hold would fail its whole batch.
func TestFromHeaderDropsWhatItCannotUse(t *testing.T) {
	for _, pair := range []string{
		"city=", "city=a%00b", "city=a%0Ab", "city=%FF", "city=" + strings.Repeat("x", 101), "region=" + strings.Repeat("%C3%BC", 101),
		"country=de", "country=DEU", "country=XX", "country=T1",
		"latitude=90.1", "latitude=-90.1", "latitude=NaN", "latitude=north", "longitude=180.1", "longitude=-180.1", "longitude=Inf",
		"asn=4294967296", "asn=-1", "asn=AS3320", "asn=0",
		"by=Cloudflare/1", "by=cloudflare", "by=cloudflare/12345", "by=cloudflare/", "by=/1", "by=" + strings.Repeat("x", 33) + "/1",
		"at=", "at=a%00b", "at=%FF",
	} {
		got, err := visitor.FromHeader(header("ip=203.0.113.7&" + pair))
		if want := (visitor.Visitor{IP: "203.0.113.7", Place: geo.Location{}}); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%.40s: FromHeader = %+v, %v; want nothing but the address", pair, got, err)
		}
	}
	for pair, want := range map[string]geo.Location{
		"city=" + strings.Repeat("x", 100):        {geo.PropCity: strings.Repeat("x", 100)},
		"city=" + strings.Repeat("%C3%BC", 100):   {geo.PropCity: strings.Repeat("ü", 100)},
		"latitude=-90&longitude=180":              {geo.PropLatitude: "-90", geo.PropLongitude: "180"},
		"country=GB&region=Unknown&city=Unknown":  {geo.PropCountry: "GB"},
		"country=XX&timezone=America/Los_Angeles": {geo.PropTimezone: "America/Los_Angeles"},
	} {
		got, err := visitor.FromHeader(header("ip=203.0.113.7&" + pair))
		if err != nil || !reflect.DeepEqual(got.Place, want) {
			t.Errorf("%.40s: place = %v, %v; want %v", pair, got.Place, err, want)
		}
	}
}

func TestFromHeaderWithoutAnAddress(t *testing.T) {
	for _, h := range []http.Header{{}, header(""), {"X-Forwarded-For": {"203.0.113.7"}}} {
		if _, err := visitor.FromHeader(h); !errors.Is(err, visitor.ErrAbsent) {
			t.Errorf("%v: %v, want ErrAbsent", h, err)
		}
	}
	for _, value := range []string{
		"country=DE", "ip=", "ip=unknown", "ip=203.0.113.7.8", "ip=203.0.113.7:443", "ip=203.0.113.7,198.51.100.9", "ip=%zz", "IP=203.0.113.7",
		"203.0.113.7", "&", "ip=203.0.113.7&later=" + strings.Repeat("x", 1025-len("ip=203.0.113.7&later=")),
	} {
		_, err := visitor.FromHeader(header(value))
		if !errors.Is(err, visitor.ErrInvalid) {
			t.Errorf("%.40s: %v, want ErrInvalid", value, err)
		} else if strings.Contains(err.Error(), "203.0.113") {
			t.Errorf("%.40s: the error holds the visitor's address", value)
		}
	}
}

// Everything that says who sent a request, as Cloudflare writes it for the proxy's own connection.
func proxys() http.Header {
	h := http.Header{}
	for name, value := range map[string]string{
		geo.HeaderCFConnectingIP: "2a06:98c0:3600::103", geo.HeaderTrueClientIP: "2a06:98c0:3600::103", geo.HeaderXForwardedFor: "2a06:98c0:3600::103, 10.0.0.1",
		"CF-IPContinent": "NA", "CF-IPCountry": "US", "CF-Region": "Virginia", "CF-IPCity": "Ashburn", "CF-Postal-Code": "20147", "CF-Metro-Code": "511",
		"CF-IPLatitude": "39.04", "CF-IPLongitude": "-77.49", "CF-Timezone": "America/New_York",
		botdetect.HeaderASN: "16509", botdetect.HeaderBotScore: "1", botdetect.HeaderVerifiedBot: "true",
		"User-Agent": "Mozilla/5.0", visitor.Header: "ip=203.0.113.7",
	} {
		h.Set(name, value)
	}
	return h
}

func TestDescribe(t *testing.T) {
	want := visitor.Visitor{IP: "203.0.113.7", ASN: "3320", Place: geo.Location{geo.PropCountry: "DE", geo.PropCity: "München"}}
	h := proxys()
	want.Describe(h)
	if ip, source := geo.ClientIPWithSource(h); ip != want.IP || source != geo.SourceCFConnectingIP {
		t.Errorf("address = %s from %s, want %s", ip, source, want.IP)
	}
	if got := (geo.CloudflareProvider{}).Locate(h); !reflect.DeepEqual(got, want.Place) {
		t.Errorf("place = %v, want %v: what the proxy didn't say stays empty", got, want.Place)
	}
	if asn, ok, err := botdetect.ASNFromHeader(h); asn != 3320 || !ok || err != nil {
		t.Errorf("network = %d, %t, %v; want 3320", asn, ok, err)
	}
	if h.Get("User-Agent") != "Mozilla/5.0" {
		t.Error("the browser's own header is gone")
	}
	left := map[string][]string{"User-Agent": {"Mozilla/5.0"}, "Cf-Connecting-Ip": {"203.0.113.7"}, "Cf-Ipcountry": {"DE"}, "Cf-Ipcity": {"München"}, "X-Pug-Asn": {"3320"}}
	if !reflect.DeepEqual(map[string][]string(h), left) {
		t.Errorf("headers = %v, want %v", h, left)
	}

	h = proxys()
	visitor.Visitor{IP: "203.0.113.7"}.Describe(h)
	if want := (http.Header{"User-Agent": {"Mozilla/5.0"}, "Cf-Connecting-Ip": {"203.0.113.7"}}); !reflect.DeepEqual(h, want) {
		t.Errorf("with the address alone, headers = %v, want %v", h, want)
	}
}
