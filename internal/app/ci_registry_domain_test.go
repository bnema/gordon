package app

import (
	"os"
	"path/filepath"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/require"
)

// ci_domain must not be the host of the registry, however it is written.
func TestCIDomainCollidesWithRegistryDomain(t *testing.T) {
	for _, registry := range []string{"ci.example.com", "CI.Example.com.", " ci.example.com ", "ci.example.com:5000"} {
		var cfg Config
		cfg.Auth.Enabled = true
		cfg.Server.GordonDomain = "gordon.example.com"
		cfg.Server.RegistryDomain = registry
		cfg.Server.CIDomain = "ci.example.com"
		require.ErrorContains(t, validateCIDomain(cfg), "collides", registry)
	}
}

func TestCIDomainRegistryCollisionFailsStartupAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gordon.toml")
	write := func(registry string) {
		content := "[server]\ngordon_domain = \"gordon.example.com\"\nci_domain = \"ci.example.com\"\nregistry_domain = \"" + registry + "\"\n"
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	write("registry.example.com")
	v, _, err := initConfig(path)
	require.NoError(t, err)

	write("ci.example.com:5000")
	_, _, err = initConfig(path)
	require.ErrorContains(t, err, "collides")

	next, err := configFileReader(v)()
	require.NoError(t, err)
	_, err = (&reloadCoordinator{log: zerowrap.Default()}).loadedConfig(next)
	require.ErrorContains(t, err, "collides")
}
