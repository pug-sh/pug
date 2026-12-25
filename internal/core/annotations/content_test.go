package annotations

import "testing"

func TestReadableID(t *testing.T) {
	for id, want := range map[string]bool{
		"10452":                                true,
		"harbour-lights-season-2-episode-4":    true,
		"tt10452337":                           true,
		"123456789012345":                      true, // a number, however long
		"abcdefghijklmnop":                     true, // a word, however long
		"a1b2c3d4e5f":                          true, // 11 in a row
		"a1b2c3d4e5f6":                         false,
		"film-a1b2c3d4e5f6":                    false,
		"7f9c24e5-2f31-4b07-9d3e-5a1c8b6f0e42": false,
		"7F9C24E5-2F31-4B07-9D3E-512345678942": false,
	} {
		if got := ReadableID(id); got != want {
			t.Errorf("ReadableID(%q) = %t, want %t", id, got, want)
		}
	}
}
