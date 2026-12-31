package deployment_test

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/out/appstate"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/deployment"
)

func seedRunningApp(t *testing.T, store *appstate.Store, app string, port int) {
	t.Helper()
	container := "c-" + app
	spec := webService()
	spec.HTTP[0].Host = app + ".example.com"
	require.NoError(t, store.SaveIntent(t.Context(), domain.AppStopIntent{App: app}))
	require.NoError(t, store.SaveActive(t.Context(), domain.AppActive{App: app, Services: map[string]domain.AppEffectiveService{
		"web": {Container: container, EffectiveRevision: "rev-1", Spec: spec, BackendBinds: map[int]int{8080: port}},
	}}))
	require.NoError(t, store.RegisterBackendBinds(t.Context(), []domain.AppListenerReservation{{
		Proto: "tcp", IP: "127.0.0.1", Port: port, Service: "web", App: app, Owner: domain.OwnerGordonBackend, ContainerID: container,
	}}))
}

func expectLivePort(runtime *outmocks.MockContainerRuntime, app string, port int) {
	container := "c-" + app
	runtime.EXPECT().IsContainerRunning(mock.Anything, container).Return(true, nil).Maybe()
	runtime.EXPECT().InspectContainer(mock.Anything, container).
		Return(&domain.Container{ID: container, Status: "running", StartedAt: executionStartedAt}, nil).Maybe()
	runtime.EXPECT().GetContainerHealthStatus(mock.Anything, container).Return("", false, nil).Maybe()
	runtime.EXPECT().GetContainerBackendBinds(mock.Anything, container, mock.Anything).
		Return([]domain.ContainerBackendBind{{ContainerPort: 8080, HostPort: port, Protocol: domain.NetworkProtocolTCP}}, nil).Maybe()
}

func activePort(t *testing.T, store *appstate.Store, app string) int {
	t.Helper()
	active, ok, err := store.LoadActive(context.Background(), app)
	require.NoError(t, err)
	require.True(t, ok)
	return active.Services["web"].BackendBinds[8080]
}

func bootService(store *appstate.Store, runtime *outmocks.MockContainerRuntime, probe func(url string) int) *deployment.Service {
	return deployment.NewService(deployment.Deps{State: store, Runtime: runtime}, zerowrap.Default()).
		WithProbeDeps(deployment.NewTestProbeDeps(runtime,
			func(_ context.Context, url, _ string) (int, error) { return probe(url), nil },
			func(context.Context, string) error { return nil }))
}

// After an engine restart, ports may be exchanged between apps. Nothing
// recorded before the restart may be routed, and no old claim may block an app.
func TestReconcileBoot_ReplacesPermutedPorts(t *testing.T) {
	store := newTestStore(t)
	runtime := outmocks.NewMockContainerRuntime(t)
	apps := []string{"a", "b", "c"}
	for i, app := range apps {
		seedRunningApp(t, store, app, 42000+i)
		expectLivePort(runtime, app, 42000+(i+1)%len(apps))
	}
	checked := false
	svc := bootService(store, runtime, func(string) int {
		// The first readiness probe runs before any other app was verified.
		if !checked {
			checked = true
			for i, app := range apps {
				if port := activePort(t, store, app); port != 0 && port != 42000+(i+1)%len(apps) {
					t.Errorf("app %s is recorded on the port of another container: %d", app, port)
				}
			}
		}
		return 200
	})
	require.NoError(t, svc.ReconcileBoot(t.Context()))
	require.True(t, checked)
	for i, app := range apps {
		require.Equal(t, 42000+(i+1)%len(apps), activePort(t, store, app), app)
	}
}

// A claim left by a stopped container must not keep a healthy app offline.
func TestReconcileRunning_ReleasesClaimOfStoppedContainer(t *testing.T) {
	store := newTestStore(t)
	runtime := outmocks.NewMockContainerRuntime(t)
	seedRunningApp(t, store, "stopped", 42000)
	require.NoError(t, store.SaveIntent(t.Context(), domain.AppStopIntent{App: "stopped", Stopped: true}))
	runtime.EXPECT().InspectContainer(mock.Anything, "c-stopped").Return(&domain.Container{ID: "c-stopped", Status: "exited"}, nil)
	seedRunningApp(t, store, "web", 42001)
	expectLivePort(runtime, "web", 42000)

	svc := bootService(store, runtime, func(string) int { return 200 })
	require.NoError(t, svc.ReconcileRunning(t.Context()))
	require.Equal(t, 42000, activePort(t, store, "web"))
	require.Zero(t, activePort(t, store, "stopped"), "the released port is no longer recorded")
}

// Two containers that both hold the port, as far as the engine tells, keep the
// conflict.
func TestReconcileRunning_KeepsClaimOfLiveContainer(t *testing.T) {
	store := newTestStore(t)
	runtime := outmocks.NewMockContainerRuntime(t)
	seedRunningApp(t, store, "aaa", 42000)
	expectLivePort(runtime, "aaa", 42000)
	seedRunningApp(t, store, "web", 42001)
	expectLivePort(runtime, "web", 42000)

	svc := bootService(store, runtime, func(string) int { return 200 })
	require.ErrorIs(t, svc.ReconcileRunning(t.Context()), domain.ErrAppReservationConflict)
	require.Equal(t, 42000, activePort(t, store, "aaa"))
}

// An app that never becomes ready, or an engine call that never returns, must
// not delay the apps that follow it.
func TestReconcileBoot_SlowAppDoesNotBlockOthers(t *testing.T) {
	store := newTestStore(t)
	for i, app := range []string{"aaa", "zzz"} {
		seedRunningApp(t, store, app, 42000+i)
	}
	synctest.Test(t, func(t *testing.T) {
		runtime := outmocks.NewMockContainerRuntime(t)
		runtime.EXPECT().IsContainerRunning(mock.Anything, "c-aaa").Return(false, nil)
		runtime.EXPECT().StartContainer(mock.Anything, "c-aaa").RunAndReturn(func(ctx context.Context, _ string) error {
			<-ctx.Done()
			return fmt.Errorf("engine: %w", ctx.Err())
		})
		expectLivePort(runtime, "zzz", 42001)
		svc := bootService(store, runtime, func(string) int { return 200 })

		start := time.Now()
		require.NoError(t, svc.ReconcileBoot(context.Background()))
		require.LessOrEqual(t, time.Since(start), time.Minute)
		require.Equal(t, 42001, activePort(t, store, "zzz"))
		require.Zero(t, activePort(t, store, "aaa"))

		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		svc.StopBoot(stopCtx)
		require.NoError(t, stopCtx.Err(), "shutdown ends the background recovery")
	})
}
