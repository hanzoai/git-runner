// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package custody

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenReadsAFileThatIsThisUsersAlone(t *testing.T) {
	file := filepath.Join(t.TempDir(), "credential")
	require.NoError(t, os.WriteFile(file, []byte("secret"), 0o600))
	f, err := Open(file)
	require.NoError(t, err)
	defer f.Close()
	raw, err := io.ReadAll(f)
	require.NoError(t, err)
	assert.Equal(t, "secret", string(raw))
}

func TestOpenRefusesWhatAnotherUserCouldReadOrWrite(t *testing.T) {
	dir := t.TempDir()
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o660, 0o606, 0o666} {
		file := filepath.Join(dir, mode.String())
		require.NoError(t, os.WriteFile(file, []byte("secret"), 0o600))
		require.NoError(t, os.Chmod(file, mode))
		_, err := Open(file)
		assert.Error(t, err, "%o", mode)
	}
	_, err := Open(dir)
	assert.Error(t, err, "a directory")

	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(target, []byte("secret"), 0o600))
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(target, link))
	_, err = Open(link)
	assert.Error(t, err, "a link, though what it leads to is private")
}

// What this user does not own is refused whatever its mode. The root directory is root's: a test run as root has no
// file it does not own to name.
func TestOwnedIsTrueOfOnesOwnFilesAlone(t *testing.T) {
	own, err := os.Stat(t.TempDir())
	require.NoError(t, err)
	assert.True(t, Owned(own))

	if os.Geteuid() == 0 {
		t.Skip("every file is owned by the user the test runs as when it is root")
	}
	root, err := os.Stat("/")
	require.NoError(t, err)
	assert.False(t, Owned(root))
}
