package profiles

import (
	"encoding/base64"
	"fmt"
	"testing"

	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
)

// tokenOf encodes a literal cursor body the way encode does, so a test can
// hand-write the JSON a token carries.
func tokenOf(body string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(body))
}

// TestProfileListCursorRoundTrip pins that a token carries its whole order and
// key exactly, since the next page seeks on them: a key text that is not valid
// UTF-8, and a float one ulp off a short decimal, come back as they went out.
func TestProfileListCursorRoundTrip(t *testing.T) {
	for _, c := range []profileListCursor{
		{
			Order: coreprofiles.ListOrder{Sort: coreprofiles.ListSortCreateTime},
			Key:   coreprofiles.ListKey{ID: "abc123def456ghi789jk", HasValue: true, Int: 1749983400000},
		},
		{
			Order: coreprofiles.ListOrder{Sort: coreprofiles.ListSortFirstSeen, Ascending: true},
			Key:   coreprofiles.ListKey{ID: "u-3"},
		},
		{
			Order: coreprofiles.ListOrder{
				Sort:     coreprofiles.ListSortProperty,
				Property: coreprofiles.ListProperty{Name: "plan.tier", Source: coreprofiles.PropertySourceProfile},
			},
			Key: coreprofiles.ListKey{ID: "p-1", HasValue: true, IsText: true, Text: "O'Brien\xff"},
		},
		{
			Order: coreprofiles.ListOrder{
				Sort:      coreprofiles.ListSortProperty,
				Ascending: true,
				Property:  coreprofiles.ListProperty{Name: "$osVersion", Source: coreprofiles.PropertySourceAuto},
			},
			Key: coreprofiles.ListKey{ID: "anon-1", HasValue: true, Number: 0.30000000000000004, Text: "0.30000000000000004"},
		},
		{
			Order:     coreprofiles.ListOrder{Sort: coreprofiles.ListSortEventValue},
			Condition: "q83vASNFZ4mrze8B",
			Key:       coreprofiles.ListKey{ID: "p-1", HasValue: true, Number: 59.97},
		},
	} {
		token, err := c.encode()
		if err != nil {
			t.Fatalf("encode %+v: %v", c, err)
		}
		got, err := decodeProfileListCursor(token)
		if err != nil {
			t.Fatalf("decode %+v: %v", c, err)
		}
		if got != c {
			t.Errorf("round trip: got %+v, want %+v", got, c)
		}
	}
}

// TestDecodeProfileListCursor_LegacyToken pins the tokens minted before the
// list took a direction or a property: the key is a time and the order is
// descending, so a client paging across the deploy resumes where it was. A
// token with no sort was minted when every page was in create time order.
// Under an activity sort a person with no activity sorted on the epoch, so a
// token at the epoch resumes among the people with no value, while the epoch
// is an ordinary create time.
func TestDecodeProfileListCursor_LegacyToken(t *testing.T) {
	for _, tc := range []struct {
		body string
		want profileListCursor
	}{
		{`{"t":"2025-06-15T10:30:00Z","i":"abc"}`, profileListCursor{
			Order: coreprofiles.ListOrder{Sort: coreprofiles.ListSortCreateTime},
			Key:   coreprofiles.ListKey{ID: "abc", HasValue: true, Int: 1749983400000},
		}},
		{`{"s":"last_seen","t":"1970-01-01T00:00:00Z","i":"u-3"}`, profileListCursor{
			Order: coreprofiles.ListOrder{Sort: coreprofiles.ListSortLastSeen},
			Key:   coreprofiles.ListKey{ID: "u-3"},
		}},
		{`{"s":"create_time","t":"1970-01-01T00:00:00Z","i":"u"}`, profileListCursor{
			Order: coreprofiles.ListOrder{Sort: coreprofiles.ListSortCreateTime},
			Key:   coreprofiles.ListKey{ID: "u", HasValue: true},
		}},
	} {
		got, err := decodeProfileListCursor(tokenOf(tc.body))
		if err != nil {
			t.Fatalf("%s: decode: %v", tc.body, err)
		}
		if got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.body, got, tc.want)
		}
	}
}

func TestDecodeProfileListCursor_Invalid(t *testing.T) {
	overBound := base64.StdEncoding.EncodeToString(make([]byte, coreprofiles.MaxListKeyTextBytes+1))
	tests := []struct {
		name  string
		token string
	}{
		{"empty", ""},
		{"not base64", "!!!invalid!!!"},
		{"not json", "bm90LWpzb24"},
		{"missing time", "eyJpIjoiYWJjMTIzIn0"},
		{"missing id", "eyJ0IjoiMjAyNS0wNi0xNVQxMDozMDowMFoifQ"},
		{"zero time with id", "eyJ0IjoiMDAwMS0wMS0wMVQwMDowMDowMFoiLCJpIjoiYWJjIn0"},
		{"valid time empty id", "eyJ0IjoiMjAyNS0wNi0xNVQxMDozMDowMFoiLCJpIjoiIn0"},
		{"unknown sort", tokenOf(`{"s":"bogus","t":"2025-06-15T10:30:00Z","i":"abc"}`)},
		{"unknown version", tokenOf(`{"v":3,"s":"create_time","h":true,"k":1,"i":"abc"}`)},
		{"version 2 without an id", tokenOf(`{"v":2,"s":"create_time","h":true,"k":1,"i":""}`)},
		{"version 2 text over the bound", tokenOf(fmt.Sprintf(
			`{"v":2,"s":"property","p":"plan","ps":"profile","h":true,"x":true,"b":%q,"i":"abc"}`, overBound))},
		{"version 1 with a sort it never had", tokenOf(`{"s":"pageviews","t":"2025-06-15T10:30:00Z","i":"abc"}`)},
		{"version 1 by last passive event", tokenOf(`{"s":"last_passive_event","t":"2025-06-15T10:30:00Z","i":"abc"}`)},
		{"version 1 by last event", tokenOf(`{"s":"last_event","t":"2025-06-15T10:30:00Z","i":"abc"}`)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := decodeProfileListCursor(tt.token); err == nil {
				t.Error("expected error, got nil")
			}
		})
	}
}
