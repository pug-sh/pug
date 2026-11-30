package main

import (
	"encoding/binary"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

func utf16LE(s string) []byte {
	b := []byte{0xff, 0xfe}
	for _, u := range utf16.Encode([]rune(s)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

const googleHeader = "Retail Branding,Marketing Name,Device,Model\r\n"

func TestAndroidNames(t *testing.T) {
	for _, tt := range []struct {
		name string
		rows []string
		want []entry
	}{
		{"quoted field with a comma", []string{`"Samsung","Galaxy Tab A 8.0, 2019","gtowifi","SM-T290"`}, []entry{{"SM-T290", "Galaxy Tab A 8.0, 2019"}}},
		{"spaces and invisible characters", []string{"\"Samsung\",\" Galaxy S23  Ultra\u200b\",\"dm3q\",\"SM-S918B\""}, []entry{{"SM-S918B", "Galaxy S23 Ultra"}}},
		{"empty name", []string{`"Acme","","acme1","ACME1"`}, nil},
		{"backtick", []string{"\"Voto\",\"VOTO V2i`\",\"VOTO_V2i\",\"VOTO V2\""}, nil},
		{"code is its own name", []string{`"Google","Pixel 8","shiba","Pixel 8"`}, nil},
		{"code is its own name but for case", []string{`"Datsun","Datsun_D5500","D5500","DATSUN_D5500"`}, nil},
		{"code is its own name but for an underscore", []string{`"IkuMobile","A7_Plus","A7_Plus","A7 Plus"`}, nil},
		{"a market for a name", []string{`"QMobile","Pakistan","A1_sprout","QMobile A1"`}, nil},
		{"markets for a name", []string{`"Telesystem","EU、UK、AP","martin","TELESYSTEM 2K Android TV"`}, nil},
		{"android's placeholder code", []string{`"Motorola","Defy","umts_jordan","unknown"`}, nil},
		{"names differ by a brand", []string{`"OPPO","A18","OP5A0BL1","CPH2591"`, `"OPPO","OPPO A18","OP5A0BL1","CPH2591"`}, []entry{{"CPH2591", "OPPO A18"}}},
		{"one name under two brands", []string{`"Oppo","realme 5","RMX1911","RMX1911"`, `"Realme","realme 5","RMX1911","RMX1911"`}, []entry{{"RMX1911", "realme 5"}}},
		{"two different names", []string{`"HONOR","HONOR X9d","HNMTN","MTN-NX1"`, `"HONOR","HONOR X9e s","HNMTN","MTN-NX1"`}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := androidNames(utf16LE(googleHeader + strings.Join(tt.rows, "\r\n") + "\r\n"))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAndroidNamesRefusesAnUnknownShape(t *testing.T) {
	for name, list := range map[string][]byte{
		"UTF-8":           []byte(googleHeader),
		"renamed columns": utf16LE("Brand,Name,Device,Model\r\n"),
	} {
		if _, err := androidNames(list); err == nil {
			t.Errorf("%s: got no error", name)
		}
	}
}
