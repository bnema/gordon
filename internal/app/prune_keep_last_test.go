package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configusecase "github.com/bnema/gordon/internal/usecase/config"
)

func TestNegativeKeepLastIsRefusedAtStartupAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gordon.toml")
	write := func(keepLast int) {
		content := fmt.Sprintf("[images.prune]\nkeep_last = %d\n", keepLast)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	write(2)
	v, _, err := initConfig(path)
	require.NoError(t, err)
	applied := 0
	c := newReloadCoordinator(configFileReader(v), configusecase.NewService(v, nil), &proxyRecorder{}, nil, nil, nil,
		func(context.Context, Config) error { applied++; return nil }, zerowrap.Default())
	t.Cleanup(c.Stop)

	write(-1)
	_, _, err = initConfig(path)
	require.ErrorContains(t, err, "images.prune.keep_last")
	require.ErrorContains(t, c.Trigger(t.Context()), "images.prune.keep_last")
	assert.Zero(t, applied)
}

func TestImagePruneRestartRequiredKeys(t *testing.T) {
	var startup Config
	next := startup
	next.Images.Prune.KeepLast = 7
	assert.Empty(t, restartRequiredChanges(startup, next), "applies at the next scheduled prune")

	next.Images.Prune.Enabled = true
	next.Images.Prune.Schedule = "hourly"
	assert.Equal(t, []string{"images.prune.enabled", "images.prune.schedule"}, restartRequiredChanges(startup, next))
}
