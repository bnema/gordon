package app

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/require"
)

// A link or a loose file left in the runtime directory must not receive the
// credentials or keep its mode.
func TestRuntimeFilesReplaceExistingPaths(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	dir := filepath.Join(runtimeDir, "gordon")
	require.NoError(t, os.Mkdir(dir, 0o777))
	require.NoError(t, os.Chmod(dir, 0o777))
	outside := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.WriteFile(outside, []byte("untouched"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, internalCredentialsFile)))
	loosePid := filepath.Join(dir, "gordon.pid")
	require.NoError(t, os.WriteFile(loosePid, nil, 0o600))
	require.NoError(t, os.Chmod(loosePid, 0o666))
	loose, err := os.Stat(loosePid)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o666), loose.Mode().Perm())

	require.NoError(t, persistInternalCredentials("user", "password"))
	pidFile := createPidFile(zerowrap.Default())
	require.Equal(t, filepath.Join(dir, "gordon.pid"), pidFile)

	data, err := os.ReadFile(outside)
	require.NoError(t, err)
	require.Equal(t, "untouched", string(data))
	for _, path := range []string{dir, filepath.Join(dir, internalCredentialsFile), pidFile} {
		info, err := os.Lstat(path)
		require.NoError(t, err)
		require.Zero(t, info.Mode().Perm()&0o077, path)
		require.Zero(t, info.Mode()&os.ModeSymlink, path)
	}
	creds, err := GetInternalCredentials()
	require.NoError(t, err)
	require.Equal(t, "password", creds.Password)
	pid, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	require.Equal(t, strconv.Itoa(os.Getpid()), string(pid))

	removePidFile(pidFile, zerowrap.Default())
	cleanupInternalCredentials()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}
