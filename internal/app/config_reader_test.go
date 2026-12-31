package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A reload sees the file as it is now, and fails when it is gone rather than
// falling back to the defaults.
func TestConfigFileReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gordon.toml")
	require.NoError(t, os.WriteFile(path, []byte("[server]\nregistry_port = 5001\n"), 0o600))
	v, _, err := initConfig(path)
	require.NoError(t, err)
	read := configFileReader(v)

	require.NoError(t, os.WriteFile(path, []byte("[server]\nregistry_port = 5002\n"), 0o600))
	next, err := read()
	require.NoError(t, err)
	assert.Equal(t, 5002, next.GetInt("server.registry_port"))
	assert.Equal(t, 5001, v.GetInt("server.registry_port"))

	require.NoError(t, os.WriteFile(path, []byte("[server\n"), 0o600))
	_, err = read()
	require.Error(t, err)

	require.NoError(t, os.Remove(path))
	_, err = read()
	require.ErrorIs(t, err, os.ErrNotExist)
}
