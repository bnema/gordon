package app

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/out/appstate"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/deployment"
)

// blockingReplaceStore holds the boot preparation in its bind replacement.
type blockingReplaceStore struct {
	*appstate.Store
	release chan struct{}
}

func (s *blockingReplaceStore) ReplaceBackendBinds(ctx context.Context, live []domain.AppBackendBinds) error {
	<-s.release
	return s.Store.ReplaceBackendBinds(context.WithoutCancel(ctx), live)
}

// A pass that has not reached its boot recovery yet must not start it once the
// recovery is stopped.
func TestStopAppRecoveryBeforeLateRecoveryStarts(t *testing.T) {
	real, err := appstate.NewStore(t.TempDir(), zerowrap.Default())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, real.Close()) })
	require.NoError(t, real.SaveIntent(t.Context(), domain.AppStopIntent{App: "a"}))
	require.NoError(t, real.SaveActive(t.Context(), domain.AppActive{App: "a", Services: map[string]domain.AppEffectiveService{
		"web": {Container: "c-a", EffectiveRevision: "rev-1", Spec: httpAppSpec()},
	}}))
	synctest.Test(t, func(t *testing.T) {
		store := &blockingReplaceStore{Store: real, release: make(chan struct{})}
		// The inventory reads the runtime; a recovery would start c-a.
		runtime := outmocks.NewMockContainerRuntime(t)
		runtime.EXPECT().IsContainerRunning(mock.Anything, "c-a").Return(false, nil).Once()
		svc := &services{appDeploySvc: deployment.NewService(deployment.Deps{
			State: store, Runtime: runtime, GateOnBootPreparation: true,
		}, zerowrap.Default())}
		ticks := make(chan time.Time, 1)
		svc.appMonitor = newAppMonitor(svc.appDeploySvc, zerowrap.Default())
		svc.appMonitor.ticks = func() <-chan time.Time { return ticks }
		svc.appMonitor.Start(context.Background())
		ticks <- time.Time{}
		synctest.Wait()

		stopped := make(chan struct{})
		go func() {
			stopAppRecovery(svc)
			close(stopped)
		}()
		synctest.Wait()
		close(store.release)
		<-stopped
		synctest.Wait()
		svc.appMonitor.Stop()
	})
}

// A late boot recovery stuck in an engine call that ignores cancellation holds
// shutdown for the StopBoot bound only, and starts nothing afterwards.
func TestStopAppRecoveryDuringLateRecovery(t *testing.T) {
	store, err := appstate.NewStore(t.TempDir(), zerowrap.Default())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	for _, app := range []string{"a", "b"} {
		require.NoError(t, store.SaveIntent(t.Context(), domain.AppStopIntent{App: app}))
		require.NoError(t, store.SaveActive(t.Context(), domain.AppActive{App: app, Services: map[string]domain.AppEffectiveService{
			"web": {Container: "c-" + app, EffectiveRevision: "rev-1", Spec: httpAppSpec()},
		}}))
	}
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		runtime := outmocks.NewMockContainerRuntime(t)
		// Only app a is expected: a recovery of b would fail the test.
		runtime.EXPECT().IsContainerRunning(mock.Anything, mock.Anything).Return(false, nil)
		runtime.EXPECT().StartContainer(mock.Anything, "c-a").RunAndReturn(func(context.Context, string) error {
			<-release
			return assert.AnError
		}).Once()
		runtime.EXPECT().InspectContainer(mock.Anything, mock.Anything).Return(nil, assert.AnError).Maybe()
		svc := &services{appDeploySvc: deployment.NewService(deployment.Deps{
			State: store, Runtime: runtime, GateOnBootPreparation: true,
		}, zerowrap.Default())}
		ticks := make(chan time.Time, 1)
		svc.appMonitor = newAppMonitor(svc.appDeploySvc, zerowrap.Default())
		svc.appMonitor.ticks = func() <-chan time.Time { return ticks }
		svc.appMonitor.Start(context.Background())
		ticks <- time.Time{}
		synctest.Wait()

		start := time.Now()
		stopAppRecovery(svc)
		assert.Equal(t, 10*time.Second, time.Since(start))

		// Let the abandoned engine call return so the bubble can end.
		close(release)
		synctest.Wait()
	})
}
