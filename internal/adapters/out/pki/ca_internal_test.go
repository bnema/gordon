package pki

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pkiFiles returns the content of every entry of dataDir/pki except the lock
// file. Directories, including backups, map to "dir".
func pkiFiles(t *testing.T, dataDir string) map[string]string {
	t.Helper()
	dir := filepath.Join(dataDir, pkiDir)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	files := map[string]string{}
	for _, entry := range entries {
		switch {
		case entry.Name() == lockFile:
		case entry.IsDir():
			files[entry.Name()] = "dir"
		default:
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			require.NoError(t, err)
			files[entry.Name()] = string(data)
		}
	}
	return files
}

func newTestCA(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	_, err := NewCA(dir, zerowrap.Default())
	require.NoError(t, err)
	return dir
}

// assertRestored checks that the root is unchanged, a backup exists and no
// staged file is left.
func assertRestored(t *testing.T, dataDir string, before map[string]string) {
	t.Helper()
	after := pkiFiles(t, dataDir)
	assert.Equal(t, before["root.crt"], after["root.crt"])
	assert.Equal(t, before["root.key"], after["root.key"])
	backups := 0
	for name := range after {
		assert.NotContains(t, name, ".tmp-")
		if _, existed := before[name]; !existed && after[name] == "dir" {
			backups++
		}
	}
	assert.Equal(t, 1, backups)
}

func TestCAInstall_FailureMidwayCanRestorePreviousRoot(t *testing.T) {
	dir := t.TempDir()
	previous := pemPair{cert: []byte("old cert\n"), key: []byte("old key\n")}
	pkiPath := filepath.Join(dir, pkiDir)
	require.NoError(t, os.Mkdir(pkiPath, 0700))
	require.NoError(t, writePair(pkiPath, "root", previous))

	install, err := stageInstall(pkiPath,
		pemPair{cert: []byte("new cert"), key: []byte("new key")},
		pemPair{cert: []byte("inter cert"), key: []byte("inter key")},
		previous)
	require.NoError(t, err)
	// Staging leaves the live files alone.
	got, err := readRootPair(pkiPath)
	require.NoError(t, err)
	assert.Equal(t, previous, got)

	// A directory in place of the file fails the install after the new root is renamed.
	require.NoError(t, os.Mkdir(filepath.Join(pkiPath, "intermediate.crt"), 0700))
	_, err = install.apply(dir, zerowrap.Default(), NewCA)
	require.ErrorContains(t, err, "install new CA")
	require.NoError(t, commitFiles(install.previous))
	install.discard()

	got, err = readRootPair(pkiPath)
	require.NoError(t, err)
	assert.Equal(t, previous, got)
}

func TestRotateRoot_LoadFailureRestoresPreviousRoot(t *testing.T) {
	dir := newTestCA(t)
	before := pkiFiles(t, dir)

	_, _, err := rotateRoot(dir, zerowrap.Default(), os.Geteuid(), func(string, zerowrap.Logger) (*CA, error) {
		return nil, errors.New("boom")
	})
	require.ErrorContains(t, err, "load new CA: boom")
	require.ErrorContains(t, err, "previous root CA restored")
	assertRestored(t, dir, before)
}

func TestRotateRoot_RestoreFailureIsReported(t *testing.T) {
	dir := newTestCA(t)

	_, _, err := rotateRoot(dir, zerowrap.Default(), os.Geteuid(), func(string, zerowrap.Logger) (*CA, error) {
		keyPath := filepath.Join(dir, pkiDir, "root.key")
		require.NoError(t, os.Remove(keyPath))
		require.NoError(t, os.Mkdir(keyPath, 0700))
		return nil, errors.New("boom")
	})
	require.ErrorContains(t, err, "restoring the previous root CA failed")
	require.ErrorContains(t, err, "backup-")
}

func TestRotateRoot_LeavesNoStagedFiles(t *testing.T) {
	dir := newTestCA(t)

	_, _, err := RotateRoot(dir, zerowrap.Default())
	require.NoError(t, err)

	// A copy of the old root key is staged for restoring; it must not remain.
	for name := range pkiFiles(t, dir) {
		assert.NotContains(t, name, ".tmp-")
	}
}

func TestRotateRoot_RefusesOtherUser(t *testing.T) {
	dir := newTestCA(t)
	before := pkiFiles(t, dir)

	_, _, err := rotateRoot(dir, zerowrap.Default(), os.Geteuid()+1, NewCA)
	require.ErrorContains(t, err, "is owned by uid")
	assert.Equal(t, before, pkiFiles(t, dir))
	assert.NoFileExists(t, filepath.Join(dir, pkiDir, lockFile))
}

func TestRotateRoot_RefusesWhileLocked(t *testing.T) {
	dir := newTestCA(t)
	before := pkiFiles(t, dir)

	unlock, err := lockRotation(filepath.Join(dir, pkiDir))
	require.NoError(t, err)

	_, _, err = RotateRoot(dir, zerowrap.Default())
	require.ErrorContains(t, err, "another CA rotation is in progress")
	assert.Equal(t, before, pkiFiles(t, dir))

	unlock()
	_, _, err = RotateRoot(dir, zerowrap.Default())
	require.NoError(t, err)
}

func TestGenerateKey_RejectsUnknownAlgorithm(t *testing.T) {
	_, err := generateKey("RSA")
	require.ErrorContains(t, err, "unsupported key algorithm")
}
