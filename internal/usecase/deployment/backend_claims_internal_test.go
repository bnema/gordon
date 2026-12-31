package deployment

import (
	"context"
	"errors"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/out/appstate"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
)

func oldClaim() domain.AppListenerReservation {
	return backendClaims("old", "web", "c-old", []domain.ContainerBackendBind{{ContainerPort: 80, HostPort: 32000, Protocol: domain.NetworkProtocolTCP}})[0]
}

func oldActive(hostPort int) domain.AppActive {
	return domain.AppActive{App: "old", Services: map[string]domain.AppEffectiveService{"web": {
		Container: "c-old", BackendBinds: map[int]int{80: hostPort},
		Spec: domain.AppService{HTTP: []domain.AppHTTPInterface{{Host: "old.example.com", Port: 80}}},
	}}}
}

func TestClaimIsStaleByContainerState(t *testing.T) {
	moved := []domain.ContainerBackendBind{{ContainerPort: 80, HostPort: 32001, Protocol: domain.NetworkProtocolTCP}}
	kept := []domain.ContainerBackendBind{{ContainerPort: 80, HostPort: 32000, Protocol: domain.NetworkProtocolTCP}}
	cases := map[string]struct {
		status   domain.ContainerStatus
		err      error
		binds    []domain.ContainerBackendBind // read for running and paused
		bindsErr error
		want     bool
	}{
		"not found":            {err: domain.ErrContainerNotFound, want: true},
		"engine error":         {err: errors.New("engine down")},
		"created":              {status: domain.ContainerStatusCreated, want: true},
		"exited":               {status: domain.ContainerStatusExited, want: true},
		"stopped":              {status: domain.ContainerStatusStopped, want: true},
		"restarting":           {status: domain.ContainerStatusRestarting, want: true},
		"dead":                 {status: domain.ContainerStatusDead, want: true},
		"removing":             {status: domain.ContainerStatusRemoving, want: true},
		"unknown":              {status: domain.ContainerStatusUnknown},
		"unlisted":             {status: "starting"},
		"empty":                {},
		"running, same port":   {status: domain.ContainerStatusRunning, binds: kept},
		"running, moved":       {status: domain.ContainerStatusRunning, binds: moved, want: true},
		"running, no binds":    {status: domain.ContainerStatusRunning, bindsErr: errors.New("no ports")},
		"paused, same port":    {status: domain.ContainerStatusPaused, binds: kept},
		"paused, moved":        {status: domain.ContainerStatusPaused, binds: moved, want: true},
		"paused, not reported": {status: domain.ContainerStatusPaused, bindsErr: errors.New("no ports")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runtime := outmocks.NewMockContainerRuntime(t)
			state := outmocks.NewMockAppState(t)
			var container *domain.Container
			if tc.err == nil {
				container = &domain.Container{Status: string(tc.status)}
			}
			runtime.EXPECT().InspectContainer(mock.Anything, "c-old").Return(container, tc.err)
			if tc.binds != nil || tc.bindsErr != nil {
				state.EXPECT().LoadActive(mock.Anything, "old").Return(oldActive(32000), true, nil)
				runtime.EXPECT().GetContainerBackendBinds(mock.Anything, "c-old", mock.Anything).Return(tc.binds, tc.bindsErr)
			}
			svc := NewService(Deps{State: state, Runtime: runtime}, zerowrap.Default())

			assert.Equal(t, tc.want, svc.claimIsStale(context.Background(), oldClaim()))
		})
	}
}

// claimFixture records the old app's claim on port 32000 in a real store.
func claimFixture(t *testing.T) (*Service, *appstate.Store, *outmocks.MockContainerRuntime) {
	t.Helper()
	store, err := appstate.NewStore(t.TempDir(), zerowrap.Default())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	require.NoError(t, store.SaveActive(context.Background(), oldActive(32000)))
	require.NoError(t, store.RegisterBackendBinds(context.Background(), []domain.AppListenerReservation{oldClaim()}))
	runtime := outmocks.NewMockContainerRuntime(t)
	runtime.EXPECT().GetContainerBackendBinds(mock.Anything, "c-new", mock.Anything).
		Return([]domain.ContainerBackendBind{{ContainerPort: 80, HostPort: 32000, Protocol: domain.NetworkProtocolTCP}}, nil)
	return NewService(Deps{State: store, Runtime: runtime}, zerowrap.Default()), store, runtime
}

func claimOwners(t *testing.T, store *appstate.Store) map[int]string {
	t.Helper()
	checkpoint, err := store.LoadCheckpoint(context.Background())
	require.NoError(t, err)
	owners := map[int]string{}
	for _, res := range checkpoint.Reservations {
		if res.Owner == domain.OwnerGordonBackend {
			owners[res.Port] = res.App
		}
	}
	return owners
}

func TestCrashLoopingAppDoesNotBlockHealthyApp(t *testing.T) {
	ctx := context.Background()
	svc, store, runtime := claimFixture(t)
	runtime.EXPECT().InspectContainer(mock.Anything, "c-old").
		Return(&domain.Container{Status: string(domain.ContainerStatusRestarting)}, nil)

	binds, _, err := svc.inspectBackendBinds(ctx, "new", "web", "c-new", []domain.ContainerBackendPort{{ContainerPort: 80, Protocol: domain.NetworkProtocolTCP}})

	require.NoError(t, err)
	assert.Equal(t, map[int]int{80: 32000}, binds)
	assert.Equal(t, map[int]string{32000: "new"}, claimOwners(t, store))
	active, _, err := store.LoadActive(ctx, "old")
	require.NoError(t, err)
	assert.Empty(t, active.Services["web"].BackendBinds)
}

// The other app restarts the same container between the check and the release:
// its new claim and bind must survive.
func TestReleaseKeepsClaimsOfConcurrentRestart(t *testing.T) {
	ctx := context.Background()
	svc, store, runtime := claimFixture(t)
	runtime.EXPECT().InspectContainer(mock.Anything, "c-old").RunAndReturn(func(context.Context, string) (*domain.Container, error) {
		claim := oldClaim()
		claim.Port = 32001
		require.NoError(t, store.RegisterBackendBinds(ctx, []domain.AppListenerReservation{claim}))
		require.NoError(t, store.SaveActive(ctx, oldActive(32001)))
		return &domain.Container{Status: string(domain.ContainerStatusExited)}, nil
	})

	_, _, err := svc.inspectBackendBinds(ctx, "new", "web", "c-new", []domain.ContainerBackendPort{{ContainerPort: 80, Protocol: domain.NetworkProtocolTCP}})

	require.NoError(t, err)
	assert.Equal(t, map[int]string{32000: "new", 32001: "old"}, claimOwners(t, store))
	active, _, err := store.LoadActive(ctx, "old")
	require.NoError(t, err)
	assert.Equal(t, map[int]int{80: 32001}, active.Services["web"].BackendBinds)
}
