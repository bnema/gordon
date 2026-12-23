package pki

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallHierarchy_FailureRestoresPreviousRoot(t *testing.T) {
	dir := t.TempDir()
	previous := pemPair{cert: []byte("old cert\n"), key: []byte("old key\n")}
	require.NoError(t, writePair(dir, "root", previous))
	// A directory in place of the file fails the install after the new root is written.
	require.NoError(t, os.Mkdir(filepath.Join(dir, "intermediate.crt"), 0700))

	err := installHierarchy(dir,
		pemPair{cert: []byte("new cert"), key: []byte("new key")},
		pemPair{cert: []byte("inter cert"), key: []byte("inter key")},
		previous)
	require.Error(t, err)

	got, err := readRootPair(dir)
	require.NoError(t, err)
	assert.Equal(t, previous, got)
}

func TestCheckKeyOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "root.key")
	require.NoError(t, os.WriteFile(path, []byte("key"), 0600))

	require.NoError(t, checkKeyOwner(path, os.Geteuid()))
	err := checkKeyOwner(path, os.Geteuid()+1)
	require.ErrorContains(t, err, "is owned by uid")
}
