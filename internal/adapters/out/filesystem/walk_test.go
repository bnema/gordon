package filesystem

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVanished(t *testing.T) {
	assert.True(t, vanished("/r", "/r/a", &fs.PathError{Op: "lstat", Path: "/r/a", Err: fs.ErrNotExist}))
	assert.False(t, vanished("/r", "/r", fs.ErrNotExist), "a missing root fails")
	assert.False(t, vanished("/r", "/r/a", fs.ErrPermission))
	assert.False(t, vanished("/r", "/r/a", nil))
}

func TestListRepositoriesFailsOnPermissionError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	root := t.TempDir()
	storage, err := NewManifestStorage(root, zerowrap.Default())
	require.NoError(t, err)
	locked := filepath.Join(root, "repositories", "a")
	require.NoError(t, os.MkdirAll(filepath.Join(locked, "manifests"), 0o750))
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(locked, 0o750)) })

	_, err = storage.ListRepositories()

	require.ErrorIs(t, err, fs.ErrPermission)
}

// An entry renamed after its directory was read, as an atomic write does, must
// not fail the listing.
func TestRepositoryCollectorIgnoresVanishedEntry(t *testing.T) {
	root := t.TempDir()
	for _, repo := range []string{"a", "b"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, repo, "manifests"), 0o750))
	}
	temporary := filepath.Join(root, "a", "manifests", ".tmp-1")
	require.NoError(t, os.WriteFile(temporary, nil, 0o600))

	var repositories []string
	collect := repositoryCollector(root, &repositories)
	sawVanished := false
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		// The directory names are read before this first entry is visited.
		if path == filepath.Join(root, "a", "manifests") {
			defer func() { require.NoError(t, os.Remove(temporary)) }()
		}
		if path == temporary {
			sawVanished = err != nil
		}
		return collect(path, info, err)
	})

	require.NoError(t, err)
	assert.True(t, sawVanished)
	assert.Equal(t, []string{"a", "b"}, repositories)
}
