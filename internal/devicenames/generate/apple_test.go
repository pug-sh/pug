package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"
)

func deviceFile(json string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(json)} }

func TestAppleNames(t *testing.T) {
	got, err := appleNames(fstest.MapFS{
		"iPhone/iPhone17,1.json":         deviceFile(`{"name": "iPhone 16 Pro", "identifier": "iPhone17,1"}`),
		"iPad/iPad16,3.json":             deviceFile(`{"name": "iPad Pro 11-inch (M4) Wi-Fi", "identifier": ["iPad16,3"]}`),
		"iPad/iPad17,2.json":             deviceFile(`{"name": "iPad Pro 11-inch Wi-Fi + Cellular (M5)", "identifier": "iPad17,2"}`),
		"iPad/iPad2,2.json":              deviceFile(`{"name": "iPad 2 Wi-Fi + 3G (GSM)", "identifier": "iPad2,2"}`),
		"iPad/iPad13,11.json":            deviceFile(`{"name": "iPad Pro 12.9-inch (5th generation) Wi-Fi + Cellular (1 or 2 TB)", "identifier": "iPad13,11"}`),
		"iPad/iPad13,20.json":            deviceFile(`{"name": "Unreleased iPad", "identifier": "iPad13,20", "internal": true}`),
		"HomePod/AudioAccessory5,1.json": deviceFile(`{"name": "HomePod mini", "identifier": ["AudioAccessory5,1", "AudioAccessorySingle5,1"]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []entry{
		{key: "iPad13,11", name: "iPad Pro 12.9-inch (5th generation)"},
		{key: "iPad16,3", name: "iPad Pro 11-inch (M4)"},
		{key: "iPad17,2", name: "iPad Pro 11-inch (M5)"},
		{key: "iPad2,2", name: "iPad 2"},
		{key: "iPhone17,1", name: "iPhone 16 Pro"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAppleNamesRefusesTwoNamesForOneIdentifier(t *testing.T) {
	_, err := appleNames(fstest.MapFS{
		"a.json": deviceFile(`{"name": "iPhone 18 Pro Max (US)", "identifier": "iPhone19,3"}`),
		"b.json": deviceFile(`{"name": "iPhone 18 Pro", "identifier": "iPhone19,3"}`),
	})
	if err == nil {
		t.Error("got no error")
	}
}

func TestAppleNamesNamesMacs(t *testing.T) {
	got, err := appleNames(fstest.MapFS{
		"Macbook Air/Mac14,2.json":        deviceFile(`{"name": "MacBook Air (M2, 2022)", "identifier": "Mac14,2"}`),
		"Macbook Pro/MacBookPro18,3.json": deviceFile(`{"name": "MacBook Pro (14-inch, M1 Pro, 2021)", "identifier": "MacBookPro18,3"}`),
		"iMac/iMac21,1.json":              deviceFile(`{"name": "iMac (24-inch, M1, 2021, Four Ports)", "identifier": ["iMac21,1"]}`),
		"VirtualMac/VirtualMac2,1.json":   deviceFile(`{"name": "Apple Virtual Machine 1", "identifier": "VirtualMac2,1"}`),
		"Macbook Air/Mac15,1.json":        deviceFile(`{"name": "Unreleased MacBook Air", "identifier": "Mac15,1", "internal": true}`),
		"PowerMac/PowerMac7,2.json":       deviceFile(`{"name": "Power Mac G5", "identifier": "PowerMac7,2"}`),
		"Xserve/Xserve3,1.json":           deviceFile(`{"name": "Xserve (Early 2009)", "identifier": "Xserve3,1"}`),
		"iPhone/iPhone17,1.json":          deviceFile(`{"name": "iPhone 16 Pro", "identifier": "iPhone17,1"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []entry{
		{key: "Mac14,2", name: "MacBook Air (M2, 2022)"},
		{key: "MacBookPro18,3", name: "MacBook Pro (14-inch, M1 Pro, 2021)"},
		{key: "VirtualMac2,1", name: "Apple Virtual Machine 1"},
		{key: "iMac21,1", name: "iMac (24-inch, M1, 2021, Four Ports)"},
		{key: "iPhone17,1", name: "iPhone 16 Pro"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Apple gave some Macs' identifiers to a later model, so the identifier can't tell
// which Mac sent it.
func TestAppleNamesLeavesOutReusedMacIdentifiers(t *testing.T) {
	got, err := appleNames(fstest.MapFS{
		"Macbook Air/MacBookAir7,2-2015.json": deviceFile(`{"name": "MacBook Air (13-inch, Early 2015)", "identifier": "MacBookAir7,2"}`),
		"Macbook Air/MacBookAir7,2-2017.json": deviceFile(`{"name": "MacBook Air (13-inch, 2017)", "identifier": "MacBookAir7,2"}`),
		// Walked as A, B, A: the third file repeats the first name.
		"Mac mini/Macmini3,1-Early-2009.json": deviceFile(`{"name": "Mac mini (Early 2009)", "identifier": "Macmini3,1"}`),
		"Mac mini/Macmini3,1-Late-2009.json":  deviceFile(`{"name": "Mac mini (Late 2009)", "identifier": "Macmini3,1"}`),
		"Mac mini/Macmini3,1-Server.json":     deviceFile(`{"name": "Mac mini (Early 2009)", "identifier": "Macmini3,1"}`),
		// One name in two files is one name.
		"iMac/iMac16,1-a.json": deviceFile(`{"name": "iMac (21.5-inch, Late 2015)", "identifier": "iMac16,1"}`),
		"iMac/iMac16,1-b.json": deviceFile(`{"name": "iMac (21.5-inch, Late 2015)", "identifier": "iMac16,1"}`),
		// An internal file's name doesn't count.
		"Mac Studio/Mac13,1.json":       deviceFile(`{"name": "Mac Studio (M1 Max)", "identifier": "Mac13,1"}`),
		"Mac Studio/Mac13,1-proto.json": deviceFile(`{"name": "Unreleased Mac Studio", "identifier": "Mac13,1", "internal": true}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []entry{
		{key: "Mac13,1", name: "Mac Studio (M1 Max)"},
		{key: "iMac16,1", name: "iMac (21.5-inch, Late 2015)"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestWriteAppleKeepsTheCommitWhenNoNameChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "apple_gen.go")
	names := []entry{{key: "iPhone17,1", name: "iPhone 16 Pro"}}
	for _, step := range []struct {
		commit string
		names  []entry
		want   string
	}{
		{"aaa", names, "aaa"},
		{"bbb", names, "aaa"},
		{"bbb", append(names, entry{key: "iPhone17,2", name: "iPhone 16 Pro Max"}), "bbb"},
	} {
		commit, err := writeApple(path, step.commit, "MIT License", step.names)
		if err != nil {
			t.Fatal(err)
		}
		if src, _ := os.ReadFile(path); !bytes.Contains(src, []byte("at commit "+step.want+".")) || commit != step.want {
			t.Errorf("after commit %s with %d names, writeApple returned %s and the file is:\n%s", step.commit, len(step.names), commit, src)
		}
	}
}
