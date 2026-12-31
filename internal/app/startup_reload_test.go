package app

import (
	"context"
	"os"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serve registers the handlers and applies the first traffic graph: a change
// made meanwhile waits until it is done, then runs once.
func TestBootSequenceHoldsConfigChangeWhileServersStart(t *testing.T) {
	recorder := &bootRecorder{}
	reload := make(chan os.Signal, 1)
	sequence := recorder.sequence(reload)
	sequence.serve = func() error {
		recorder.onChange()
		recorder.onChange()
		assert.Equal(t, []string{"watch", "prepare"}, recorder.steps, "no reload ran during startup")
		return nil
	}
	require.NoError(t, sequence.run(t.Context(), t.Context()))
	assert.Len(t, reload, 1, "the held change is not lost when startup ends")
}

func TestHeldReloadsReleaseQueuesOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		changed, pending bool
		queued           int
	}{
		"nothing held":   {},
		"watcher change": {changed: true, queued: 1},
		"admin request":  {pending: true, queued: 1},
		"both":           {changed: true, pending: true, queued: 1},
	} {
		t.Run(name, func(t *testing.T) {
			held := &heldReloads{holding: true}
			if tc.changed {
				require.NoError(t, held.ApplyLoadedConfig(t.Context()))
			}
			reload := make(chan os.Signal, 1)
			held.release(reload, tc.pending)
			held.release(reload, false)
			assert.Len(t, reload, tc.queued)
		})
	}
}

// The admin API is served before the startup ends.
func TestHeldCoordinatorRunsNoReload(t *testing.T) {
	applies := 0
	c := newHeldTestCoordinator(t, &applies)
	c.hold()
	require.ErrorIs(t, c.Trigger(t.Context()), errReloadHeld)
	require.Zero(t, applies)

	assert.True(t, c.release(), "the refused request is pending")
	require.NoError(t, c.Trigger(t.Context()))
	assert.Equal(t, 1, applies)
}

func newHeldTestCoordinator(t *testing.T, applies *int) *reloadCoordinator {
	t.Helper()
	v := viper.New()
	v.Set("server.gordon_domain", "reload.example.com")
	apply := func(context.Context, Config) error {
		*applies++
		return nil
	}
	c := newReloadCoordinator(staticConfig(v), &reloadRecorder{}, &proxyRecorder{}, nil, nil, nil, apply, zerowrap.Default())
	t.Cleanup(c.Stop)
	return c
}
