package deployment_test

import (
	"context"
	"testing"
	"testing/synctest"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/deployment"
)

func gatedService(t *testing.T, state *outmocks.MockAppState, traffic *outmocks.MockAppTrafficRefresher) *deployment.Service {
	t.Helper()
	return deployment.NewService(deployment.Deps{
		State: state, Traffic: traffic, GateOnBootPreparation: true,
		Registry:  deployment.RegistryConfig{Domain: promoRegistry},
		Manifests: outmocks.NewMockManifestStorage(t),
	}, zerowrap.Default())
}

func mutations(svc *deployment.Service) map[string]func(context.Context) error {
	claim := deployment.DeployClaim{App: "blog", Op: "op"}
	return map[string]func(context.Context) error{
		"deploy": func(ctx context.Context) error {
			_, err := svc.Deploy(ctx, deployment.DeployInput{App: "blog", Op: "op"})
			return err
		},
		"execute": func(ctx context.Context) error { _, err := svc.ExecuteDeploy(ctx, claim); return err },
		"abandon": func(ctx context.Context) error { return svc.AbandonDeploy(ctx, claim) },
		"set-image": func(ctx context.Context) error {
			_, err := svc.StartSetImage(ctx, deployment.SetImageInput{
				App: "blog", Service: "web", Image: promoImage("web", "a"), Op: "op", LocalOwner: true,
				Validate: func(domain.AppSpec) error { return nil },
			})
			return err
		},
		"start":   func(ctx context.Context) error { _, err := svc.Start(ctx, "blog", "op"); return err },
		"stop":    func(ctx context.Context) error { _, err := svc.Stop(ctx, "blog", "op"); return err },
		"restart": func(ctx context.Context) error { _, err := svc.Restart(ctx, "blog", "", "op"); return err },
		"remove":  func(ctx context.Context) error { _, err := svc.Remove(ctx, "blog", "op"); return err },
	}
}

// The strict state mock proves that a refused mutation touches nothing.
func TestMutationsRefusedUntilPrepared(t *testing.T) {
	svc := gatedService(t, outmocks.NewMockAppState(t), outmocks.NewMockAppTrafficRefresher(t))
	require.False(t, svc.Prepared())
	for name, mutate := range mutations(svc) {
		assert.ErrorIs(t, mutate(t.Context()), domain.ErrAppsNotPrepared, name)
	}
}

func TestReconcileRunningRetriesPreparation(t *testing.T) {
	state := outmocks.NewMockAppState(t)
	traffic := outmocks.NewMockAppTrafficRefresher(t)
	svc := gatedService(t, state, traffic)

	// A failed attempt runs no pass and publishes nothing.
	state.EXPECT().Recover(mock.Anything).Return(assert.AnError).Once()
	require.ErrorIs(t, svc.ReconcileRunning(t.Context()), assert.AnError)
	require.False(t, svc.Prepared())

	state.EXPECT().Recover(mock.Anything).Return(nil).Once()
	state.EXPECT().ListApps(mock.Anything).Return(nil, nil)
	state.EXPECT().ReplaceBackendBinds(mock.Anything, mock.Anything).Return(nil).Once()
	traffic.EXPECT().RebuildTraffic(mock.Anything).RunAndReturn(func(context.Context) error {
		assert.True(t, svc.Prepared())
		return nil
	}).Twice() // before and after the boot recovery
	require.NoError(t, svc.ReconcileRunning(t.Context()))

	// Neither prepared nor published again.
	require.NoError(t, svc.ReconcileRunning(t.Context()))
	require.NoError(t, svc.PrepareBoot(t.Context()))
}

func TestNoMutationRunsDuringPreparation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := outmocks.NewMockAppState(t)
		svc := gatedService(t, state, outmocks.NewMockAppTrafficRefresher(t))
		release := make(chan struct{})
		state.EXPECT().Recover(mock.Anything).Return(nil).Once()
		state.EXPECT().ListApps(mock.Anything).Return(nil, nil).Once()
		state.EXPECT().ReplaceBackendBinds(mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, []domain.AppBackendBinds) error {
				<-release
				return nil
			}).Once()

		done := make(chan error, 2)
		for range 2 {
			go func() { done <- svc.PrepareBoot(context.Background()) }()
		}
		synctest.Wait()
		for name, mutate := range mutations(svc) {
			assert.ErrorIs(t, mutate(context.Background()), domain.ErrAppsNotPrepared, name)
		}
		close(release)
		require.NoError(t, <-done)
		require.NoError(t, <-done)
		require.True(t, svc.Prepared())
	})
}

func TestReconcileBootPreparesItself(t *testing.T) {
	state := outmocks.NewMockAppState(t)
	svc := gatedService(t, state, outmocks.NewMockAppTrafficRefresher(t))
	state.EXPECT().Recover(mock.Anything).Return(nil).Once()
	state.EXPECT().ListApps(mock.Anything).Return(nil, nil)
	state.EXPECT().ReplaceBackendBinds(mock.Anything, mock.Anything).Return(nil).Once()
	require.NoError(t, svc.ReconcileBoot(t.Context()))
	require.True(t, svc.Prepared())
}
