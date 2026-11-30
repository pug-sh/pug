package main

import (
	"bytes"
	"encoding/binary"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
)

var googleColumns = []string{"Retail Branding", "Marketing Name", "Device", "Model"}

// Some rows give the markets a device was sold in where its name belongs. A refresh
// that brings a new one shows in its diff as a device named after a place.
var markets = []string{
	"Africa", "AP", "APAC", "Argentina", "Asia", "Asia Pacific", "Australia", "Bangladesh",
	"Benin", "Bolivia", "Brazil", "Canada", "Chile", "China", "Colombia", "Columbia",
	"Czech", "Dominica", "Ecuador", "Egypt", "EMEA", "EU", "Europe", "France", "German",
	"Germany", "Global", "Greece", "Hungary", "India", "Israel", "Italy", "Japan", "Kenya",
	"Korea", "Kuwait", "Lithuania", "Malaysia", "Mexico", "Middle East", "MiddleEast",
	"Morocco", "NA", "Nigeria", "North America", "Pakistan", "Paraguay", "Peru",
	"Philippines", "Poland", "Portugal", "Romania", "Russia", "SA", "Saudi Arabia",
	"Senegal", "South Africa", "South Korea", "Spain", "Taiwan", "Tanzania", "Thailand",
	"Turkey", "UK", "Ukraine", "United Arab Emirates", "Uruguay", "US", "USA", "Venezuela",
	"Vietnam",
}

// isMarket reports whether a name holds only markets, such as Europe or EU、UK、AP.
func isMarket(name string) bool {
	for part := range strings.FieldsFuncSeq(name, func(r rune) bool { return strings.ContainsRune(",、，/&", r) }) {
		if !slices.ContainsFunc(markets, func(m string) bool { return strings.EqualFold(m, strings.TrimSpace(part)) }) {
			return false
		}
	}
	return true
}

type listing struct{ brand, name string }

// androidNames returns the name of each model code in Google's list that names one
// device and isn't readable already.
func androidNames(list []byte) ([]entry, error) {
	text, err := decodeUTF16LE(list)
	if err != nil {
		return nil, err
	}
	r := csv.NewReader(strings.NewReader(text))
	r.FieldsPerRecord = len(googleColumns)
	header, err := r.Read()
	if err != nil {
		return nil, err
	}
	if !slices.Equal(header, googleColumns) {
		return nil, fmt.Errorf("columns are %q, want %q", header, googleColumns)
	}
	byModel := map[string][]listing{}
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		model, l := clean(rec[3]), listing{brand: clean(rec[0]), name: clean(rec[1])}
		// unknown is Build.MODEL on a device whose maker set none.
		if model != "" && model != "unknown" && l.name != "" {
			byModel[model] = append(byModel[model], l)
		}
	}
	var out []entry
	for model, ls := range byModel {
		if name, ok := oneName(model, ls); ok && !isMarket(name) {
			out = append(out, entry{model, name})
		}
	}
	slices.SortFunc(out, compareKeys)
	return out, nil
}

// oneName returns the name all of a model's listings agree on, unless the code is
// already one of its names but for case or underscores (A7_Plus for A7 Plus). Names
// agree when they differ only by case or by a leading brand of one of the listings,
// as A18 and OPPO A18 do. It keeps the longest.
func oneName(model string, ls []listing) (string, bool) {
	loose := func(s string) string { return strings.ToLower(strings.ReplaceAll(s, "_", " ")) }
	var brands []string
	for _, l := range ls {
		if loose(l.name) == loose(model) {
			return "", false
		}
		if l.brand != "" {
			brands = append(brands, strings.ToLower(l.brand)+" ")
		}
	}
	fold := func(name string) string {
		name = strings.ToLower(name)
		for _, brand := range brands {
			if rest, ok := strings.CutPrefix(name, brand); ok {
				return rest
			}
		}
		return name
	}
	name, want := ls[0].name, fold(ls[0].name)
	for _, l := range ls[1:] {
		if fold(l.name) != want {
			return "", false
		}
		if len(l.name) > len(name) || len(l.name) == len(name) && l.name < name {
			name = l.name
		}
	}
	return name, true
}

// clean trims a field and collapses its runs of spaces, counting invisible
// characters as spaces. A field holding a backtick, which would end the generated
// raw string, comes back empty.
func clean(s string) string {
	if strings.Contains(s, "`") {
		return ""
	}
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}), " ")
}

func decodeUTF16LE(b []byte) (string, error) {
	if !bytes.HasPrefix(b, []byte{0xff, 0xfe}) || len(b)%2 != 0 {
		return "", errors.New("not UTF-16LE with a byte order mark")
	}
	units := make([]uint16, len(b)/2-1)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(b[2+2*i:])
	}
	return string(utf16.Decode(units)), nil
}
