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
	"Africa", "America", "AP", "APAC", "Argentina", "Asia", "Asia Pacific", "Australia",
	"Bangladesh", "Benin", "Bolivia", "Brazil", "Canada", "Central America", "Chile", "China",
	"Colombia", "Columbia", "Czech", "Dominica", "Ecuador", "Egypt", "EMEA", "EU", "Europe",
	"France", "German", "Germany", "Global", "Greece", "Hungary", "India", "Israel", "Italy",
	"Japan", "Kenya", "Korea", "KR", "Kuwait", "LATAM", "Lithuania", "Malaysia", "Mexico",
	"Middle East", "MiddleEast", "Morocco", "NA", "Nigeria", "North America", "PA", "Pakistan",
	"Paraguay", "Peru", "Philippines", "Poland", "Portugal", "Romania", "Russia", "SA",
	"Saudi Arabia", "Senegal", "South Africa", "South America", "South Korea",
	"South of America", "Spain", "Taiwan", "Tanzania", "Thailand", "Turkey", "UK", "Ukraine",
	"United Arab Emirates", "Uruguay", "US", "USA", "Venezuela", "Vietnam",
}

// Some rows give a kind of device where its name belongs.
var placeholders = []string{
	"Android TV", "Google Monitor", "Google TV", "Smart box", "Smart Monitor", "Smart TV", "Smartphone",
	"Tab", "Tablet", "Tablet PC", "TV",
}

// isPlaceholder reports whether a name tells nothing of which device it is: it is
// only a kind of device (Smart TV) or one of the model's brands (AOC for A731).
func isPlaceholder(name string, ls []listing) bool {
	same := func(s string) bool { return squash(s) == squash(name) }
	return slices.ContainsFunc(placeholders, same) || slices.ContainsFunc(ls, func(l listing) bool { return same(l.brand) })
}

// squash keeps a string's letters and digits, lowercased: tabletpc for TABLET_PC.
func squash(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

// isMarket reports whether a name holds only markets, such as Europe, EU、UK、AP or
// LATAM and America.
func isMarket(name string) bool {
	name = strings.ReplaceAll(strings.ToLower(name), " and ", ",")
	for part := range strings.FieldsFuncSeq(name, func(r rune) bool { return strings.ContainsRune(",、，/&", r) }) {
		if !slices.ContainsFunc(markets, func(m string) bool { return strings.EqualFold(m, strings.TrimSpace(part)) }) {
			return false
		}
	}
	return true
}

type listing struct{ brand, name string }

// androidNames returns the name of each model code in Google's list that names one
// device and isn't readable already, with the brands its rows give.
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
		// unknown is Build.MODEL on a device whose maker set none, and TBD a name not given yet.
		if model != "" && model != "unknown" && l.name != "" && !strings.EqualFold(l.name, "TBD") {
			byModel[model] = append(byModel[model], l)
		}
	}
	var out []entry
	for model, ls := range byModel {
		if name, ok := oneName(model, ls); ok && !isMarket(name) && !isPlaceholder(name, ls) {
			out = append(out, entry{model, name, brands(ls)})
		}
	}
	slices.SortFunc(out, compareKeys)
	return out, nil
}

// brands returns the brands a model's rows give, each once, separated by tabs.
func brands(ls []listing) string {
	var out []string
	for _, l := range ls {
		if l.brand != "" && !slices.ContainsFunc(out, func(b string) bool { return squash(b) == squash(l.brand) }) {
			out = append(out, l.brand)
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\t")
}

// oneName returns the name all of a model's listings agree on, unless the code
// already holds one of its names whole, ignoring case and reading underscores and
// hyphens as spaces (A7_Plus for A7 Plus, B770S for Coolpad B770S). Names agree
// when they differ only by case or by a leading brand of one of the listings, as
// A18 and OPPO A18 do. It keeps the longest.
func oneName(model string, ls []listing) (string, bool) {
	words := func(s string) string {
		return " " + strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return strings.ContainsRune(" _-", r) }), " ") + " "
	}
	code := words(model)
	var brands []string
	for _, l := range ls {
		if strings.Contains(code, words(l.name)) {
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

// Google's list puts a backslash before a quote or a backslash: G\'zOne.
var unescape = strings.NewReplacer(`\\`, `\`, `\'`, `'`)

// clean unescapes a field, trims it and collapses its runs of spaces, counting
// invisible characters as spaces. A field holding a backtick, which would end the
// generated raw string, comes back empty.
func clean(s string) string {
	if strings.Contains(s, "`") {
		return ""
	}
	return strings.Join(strings.FieldsFunc(unescape.Replace(s), func(r rune) bool {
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
