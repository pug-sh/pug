package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAppsOperatorCommands(t *testing.T) {
	cmd := newAppsCmd()
	for _, verb := range []string{"assign", "bind-apple-key", "verify", "revoke"} {
		sub, args, err := cmd.Find([]string{verb})
		require.NoError(t, err)
		require.Empty(t, args)
		require.Equal(t, verb, sub.Name())
		require.NotNil(t, sub.Flag("actor"))
	}
}

func TestReadAppCredential(t *testing.T) {
	want := []byte("operator credential")
	got, err := readAppCredential(bytes.NewReader(want), "-")
	require.NoError(t, err)
	require.Equal(t, want, got)

	path := filepath.Join(t.TempDir(), "verifier key")
	require.NoError(t, os.WriteFile(path, want, 0600))
	got, err = readAppCredential(nil, path)
	require.NoError(t, err)
	require.Equal(t, want, got)

	for _, input := range []string{"", strings.Repeat("a", maxAppCredentialSize+1)} {
		_, err := readAppCredential(strings.NewReader(input), "-")
		require.Error(t, err)
	}
}
