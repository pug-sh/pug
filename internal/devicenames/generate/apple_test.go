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
