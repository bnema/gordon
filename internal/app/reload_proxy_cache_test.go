package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configusecase "github.com/bnema/gordon/internal/usecase/config"
	"github.com/bnema/gordon/internal/usecase/proxy"
)

// No event is delivered here: the reload itself must drop the cached targets.
func TestReloadDropsCachedExternalTargets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gordon.toml")
	write := func(content string) {
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	write("[external_routes]\n\"a.example.com\" = \"93.184.216.34:80\"\n")
	v, _, err := initConfig(path)
	require.NoError(t, err)
	configSvc := configusecase.NewService(v, nil)
	require.NoError(t, configSvc.Load(t.Context()))
	proxySvc := proxy.NewService(configSvc, proxy.Config{})
	var atPublication func()
	apply := func(_ context.Context, cfg Config) error {
		cfg.publishCandidate()
		if atPublication != nil {
			atPublication()
		}
		return nil
	}
	c := newReloadCoordinator(configFileReader(v), configSvc, proxySvc, nil, nil, apply, zerowrap.Default())
	c.debounce = 0
	t.Cleanup(c.Stop)
	port := func() int {
		target, err := proxySvc.GetTarget(t.Context(), "a.example.com")
		require.NoError(t, err)
		return target.Port
	}
	require.Equal(t, 80, port())

	write("[external_routes]\n\"a.example.com\" = \"93.184.216.34:81\"\n")
	atPublication = func() { assert.Equal(t, 81, port(), "cleared with the publication") }
	require.NoError(t, c.Trigger(t.Context()))
	atPublication = nil
	assert.Equal(t, 81, port(), "replaced backend")

	write("")
	require.NoError(t, c.Trigger(t.Context()))
	_, err = proxySvc.GetTarget(t.Context(), "a.example.com")
	assert.Error(t, err, "removed backend")
}
