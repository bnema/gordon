package deployment_test

import (
	"bytes"
	"context"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/out/appstate"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/deployment"
)

// failingOnceStore is the real store with a bind replacement that fails once,
// so that the first boot preparation fails.
type failingOnceStore struct {
	*appstate.Store
	failed bool
}

func (s *failingOnceStore) ReplaceBackendBinds(ctx context.Context, live []domain.AppBackendBinds) error {
	if !s.failed {
		s.failed = true
		return assert.AnError
	}
	return s.Store.ReplaceBackendBinds(ctx, live)
}

func gatedBootService(store *failingOnceStore, runtime *outmocks.MockContainerRuntime, images *outmocks.MockImageResolver) *deployment.Service {
	return deployment.NewService(deployment.Deps{
		State: store, Runtime: runtime, Images: images, GateOnBootPreparation: true,
	}, zerowrap.Default()).WithProbeDeps(deployment.NewTestProbeDeps(runtime,
		func(context.Context, string, string) (int, error) { return 200, nil },
		func(context.Context, string) error { return nil },
	))
}

func expectServing(runtime *outmocks.MockContainerRuntime, container string, port int) {
	runtime.EXPECT().InspectContainer(mock.Anything, container).
		Return(&domain.Container{ID: container, Status: "running", StartedAt: executionStartedAt}, nil).Maybe()
	runtime.EXPECT().GetContainerHealthStatus(mock.Anything, container).Return("", false, nil).Maybe()
	runtime.EXPECT().GetContainerBackendBinds(mock.Anything, container, mock.Anything).
		Return([]domain.ContainerBackendBind{{ContainerPort: 8080, HostPort: port, Protocol: domain.NetworkProtocolTCP}}, nil).Maybe()
}

func latestOperation(t *testing.T, store *failingOnceStore) domain.AppOperation {
	t.Helper()
	op, ok, err := store.LoadLatestOperation(context.Background(), "blog")
	require.NoError(t, err)
	require.True(t, ok)
	return op
}

func TestCanceledPreparationIsNotAFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	state := outmocks.NewMockAppState(t)
	state.EXPECT().Recover(mock.Anything).RunAndReturn(func(context.Context) error {
		cancel()
		return context.Canceled
	})
	var output bytes.Buffer
	svc := deployment.NewService(deployment.Deps{State: state, GateOnBootPreparation: true},
		zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: &output}))

	require.ErrorIs(t, svc.PrepareBoot(ctx), context.Canceled)
	assert.Empty(t, output.String())
}

func TestLatePreparationRebuildsMissingContainer(t *testing.T) {
	ctx := context.Background()
	store := &failingOnceStore{Store: newTestStore(t)}
	seedReplaceableApp(t, ctx, store.Store)
	runtime := outmocks.NewMockContainerRuntime(t)
	runtime.EXPECT().IsContainerRunning(mock.Anything, "c-old").Return(false, nil)
	runtime.EXPECT().IsContainerRunning(mock.Anything, "c-new").Return(true, nil).Maybe()
	runtime.EXPECT().StartContainer(mock.Anything, "c-old").Return(domain.ErrContainerNotFound).Once()
	expectNetworkProvision(runtime, "app-blog", 1)
	runtime.EXPECT().StopContainer(mock.Anything, "c-old", mock.Anything).Return(domain.ErrContainerNotFound).Maybe()
	runtime.EXPECT().RemoveContainer(mock.Anything, "c-old", false).Return(domain.ErrContainerNotFound).Maybe()
	runtime.EXPECT().CreateContainer(mock.Anything, mock.Anything).Return(&domain.Container{ID: "c-new", Name: "web"}, nil).Once()
	runtime.EXPECT().UpdateRestartPolicy(mock.Anything, mock.Anything, domain.RestartPolicyAlways).Return(nil).Maybe()
	runtime.EXPECT().StartContainer(mock.Anything, "c-new").Return(nil).Once()
	expectServing(runtime, "c-new", 18081)
	svc := gatedBootService(store, runtime, outmocks.NewMockImageResolver(t))

	require.ErrorIs(t, svc.PrepareBoot(ctx), assert.AnError)
	require.NoError(t, svc.ReconcileRunning(ctx))

	active, _, err := store.LoadActive(ctx, "blog")
	require.NoError(t, err)
	assert.Equal(t, "c-new", active.Services["web"].Container)

	// The boot recovery runs once: a later pass journals no other start.
	recovery := latestOperation(t, store)
	require.NoError(t, svc.ReconcileRunning(ctx))
	assert.Equal(t, recovery.Op, latestOperation(t, store).Op)
}

func TestLatePreparationReconcilesInterruptedDeploy(t *testing.T) {
	ctx := context.Background()
	store := &failingOnceStore{Store: newTestStore(t)}
	seedReplaceableApp(t, ctx, store.Store)
	crashDuringReplacement(t, store.Store, "op-crash")
	runtime := outmocks.NewMockContainerRuntime(t)
	runtime.EXPECT().RemoveContainer(mock.Anything, "c-orphan", true).Return(nil).Once()
	runtime.EXPECT().IsContainerRunning(mock.Anything, "c-old").Return(true, nil)
	expectServing(runtime, "c-old", 18080)
	svc := gatedBootService(store, runtime, outmocks.NewMockImageResolver(t))

	require.ErrorIs(t, svc.PrepareBoot(ctx), assert.AnError)
	require.NoError(t, svc.ReconcileRunning(ctx))

	op, err := store.LoadOperation(ctx, "blog", "op-crash")
	require.NoError(t, err)
	assert.True(t, op.Terminal())
}

func TestBootRecoveryIsNotRepeatedByThePeriodicPass(t *testing.T) {
	ctx := context.Background()
	store := &failingOnceStore{Store: newTestStore(t), failed: true}
	seedReplaceableApp(t, ctx, store.Store)
	runtime := outmocks.NewMockContainerRuntime(t)
	runtime.EXPECT().IsContainerRunning(mock.Anything, "c-old").Return(true, nil)
	expectServing(runtime, "c-old", 18080)
	svc := gatedBootService(store, runtime, outmocks.NewMockImageResolver(t))

	require.NoError(t, svc.ReconcileBoot(ctx))
	recovery := latestOperation(t, store)
	require.NoError(t, svc.ReconcileRunning(ctx))

	assert.Equal(t, recovery.Op, latestOperation(t, store).Op)
}
