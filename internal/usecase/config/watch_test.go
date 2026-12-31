package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/boundaries/out/mocks"
)

// A file change is only reported: reading and publishing it is the caller's
// decision, so a refused file leaves every reader at the previous version.
func TestWatchOnlyNotifies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gordon.toml")
	content := func(host string) []byte {
		return []byte("[external_routes]\n\"" + host + "\" = \"192.0.2.1:80\"\n")
	}
	require.NoError(t, os.WriteFile(path, content("old.example.com"), 0o600))
	v := viper.New()
	v.SetConfigFile(path)
	require.NoError(t, v.ReadInConfig())
	svc := NewService(v, mocks.NewMockEventPublisher(t))
	require.NoError(t, svc.Load(testContext()))

	changed := make(chan struct{}, 16)
	require.NoError(t, svc.Watch(testContext(), func() { changed <- struct{}{} }))
	// The watcher starts asynchronously: write until it reports a change.
	require.Eventually(t, func() bool {
		require.NoError(t, os.WriteFile(path, content("new.example.com"), 0o600))
		select {
		case <-changed:
			return true
		default:
			return false
		}
	}, 5*time.Second, 50*time.Millisecond)

	_, published := svc.LookupExternalRoute("old.example.com")
	assert.True(t, published)
	assert.Contains(t, v.GetStringMap("external_routes"), "old.example.com", "the shared instance was read again")
}
