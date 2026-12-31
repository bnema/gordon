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
	"github.com/bnema/gordon/internal/usecase/apps"
	"github.com/bnema/gordon/internal/usecase/container"
	"github.com/bnema/gordon/internal/usecase/deployment"
)

// Shutdown, also the abort before serving, must not close the state under a
// boot recovery that did not stop.
func TestShutdownServicesKeepsStateOfRunningBootRecovery(t *testing.T) {
	store, err := appstate.NewStore(t.TempDir(), zerowrap.Default())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SaveIntent(t.Context(), domain.AppStopIntent{App: "a"}))
	require.NoError(t, store.SaveActive(t.Context(), domain.AppActive{App: "a", Services: map[string]domain.AppEffectiveService{
		"web": {Container: "c-a", EffectiveRevision: "rev-1", Spec: httpAppSpec()},
	}}))
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		runtime := outmocks.NewMockContainerRuntime(t)
		runtime.EXPECT().IsContainerRunning(mock.Anything, "c-a").Return(false, nil)
		runtime.EXPECT().StartContainer(mock.Anything, "c-a").RunAndReturn(func(context.Context, string) error {
			<-release
			return assert.AnError
		}).Once()
		runtime.EXPECT().InspectContainer(mock.Anything, mock.Anything).Return(nil, assert.AnError).Maybe()
		deploy := deployment.NewService(deployment.Deps{State: store, Runtime: runtime}, zerowrap.Default())
		svc := &services{
			appDeploySvc: deploy,
			appSvcImpl:   apps.NewAppServiceImpl(store, nil, nil, zerowrap.Default()),
			containerSvc: container.NewService(nil, nil, nil, container.Config{}),
			appState:     store,
		}
		require.NoError(t, deploy.ReconcileBoot(context.Background()))

		err := shutdownServices(svc, nil, nil, nil, zerowrap.Default(), time.Second)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		_, err = store.ListApps(context.Background())
		require.NoError(t, err, "the state is still open")

		close(release)
		synctest.Wait()
	})
}
