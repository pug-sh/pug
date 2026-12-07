package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAppsOperatorCommands(t *testing.T) {
	cmd := newAppsCmd()
	for _, verb := range []string{"assign", "bind-apple-key", "verify", "revoke"} {
		sub, args, err := cmd.Find([]string{verb})
		if err != nil {
			t.Fatalf("Find(%q): %v", verb, err)
		}
		if sub.Name() != verb || len(args) != 0 {
			t.Errorf("Find(%q) = %q with args %q, want %q with no args", verb, sub.Name(), args, verb)
		}
		if sub.Flag("actor") == nil {
			t.Errorf("%s has no --actor flag", verb)
		}
	}
}

func TestReadAppCredential(t *testing.T) {
	want := []byte("operator credential")
	got, err := readAppCredential(t.Context(), bytes.NewReader(want), "-")
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("readAppCredential(stdin) = %q, %v; want %q", got, err, want)
	}

	path := filepath.Join(t.TempDir(), "verifier key")
	if err := os.WriteFile(path, want, 0600); err != nil {
		t.Fatal(err)
	}
	got, err = readAppCredential(t.Context(), nil, path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("readAppCredential(%q) = %q, %v; want %q", path, got, err, want)
	}

	for _, input := range []string{"", strings.Repeat("a", maxAppCredentialSize+1)} {
		if _, err := readAppCredential(t.Context(), strings.NewReader(input), "-"); err == nil {
			t.Errorf("readAppCredential of %d bytes succeeded, want an error", len(input))
		}
	}
}

func TestReadAppCredentialStopsOnCancel(t *testing.T) {
	stdin, typed := io.Pipe()
	t.Cleanup(func() { _ = typed.Close() }) // ends the read the canceled call left behind
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		_, err := readAppCredential(ctx, stdin, "-")
		result <- err
	}()
	// The write returns once the read has taken it, so the read is waiting for more.
	if _, err := typed.Write([]byte("{")); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("readAppCredential after cancel: err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readAppCredential kept waiting on stdin after cancel")
	}
}
