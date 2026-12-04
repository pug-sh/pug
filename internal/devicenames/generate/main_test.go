package main

import (
	"fmt"
	"slices"
	"testing"
)

func TestCheckFloors(t *testing.T) {
	entries := func(format string, n int) []entry {
		out := make([]entry, n)
		for i := range out {
			out[i] = entry{key: fmt.Sprintf(format, i), name: "x"}
		}
		return out
	}
	android := entries("A%d", minAndroid)
	mobile := entries("iPhone%d,1", minMobile)
	macs := entries("Mac%d,1", minMac)
	for _, tt := range []struct {
		name           string
		android, apple []entry
		ok             bool
	}{
		{"every table at its floor", android, slices.Concat(mobile, macs), true},
		{"Android short", android[1:], slices.Concat(mobile, macs), false},
		{"iPhones short, however many Macs", android, slices.Concat(mobile[1:], entries("Mac%d,1", minMobile+minMac)), false},
		{"Macs short", android, slices.Concat(mobile, macs[1:]), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := checkFloors(tt.android, tt.apple); (err == nil) != tt.ok {
				t.Errorf("checkFloors = %v, want ok %v", err, tt.ok)
			}
		})
	}
}
