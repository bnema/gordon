package app

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"

	"bnema.dev/zerowrap"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	inmocks "github.com/bnema/gordon/internal/boundaries/in/mocks"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
)

func newReconcileTestCoordinator(t *testing.T, publicTLS publicTLSReconciler, published *int, log zerowrap.Logger) *reloadCoordinator {
	t.Helper()
	v := viper.New()
	v.Set("server.gordon_domain", "reload.example.com")
	publisher := outmocks.NewMockEventPublisher(t)
	publisher.EXPECT().Publish(domain.EventConfigReload, nil).RunAndReturn(func(domain.EventType, any) error {
		*published++
		return nil
	})
	c := newReloadCoordinator(staticConfig(v), &reloadRecorder{}, &proxyRecorder{}, nil, publisher, publicTLS, nil, log)
	c.debounce = 0
	return c
}

func isClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func TestReloadCoordinator_DoesNotWaitForBlockedReconcile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		publicTLS := inmocks.NewMockPublicTLSService(t)
		publicTLS.EXPECT().Reconcile(mock.Anything).RunAndReturn(func(context.Context) error {
			<-release
			return nil
		})
		published := 0
		c := newReconcileTestCoordinator(t, publicTLS, &published, zerowrap.Default())
		defer func() {
			close(release)
			synctest.Wait()
		}()

		for reload := 1; reload <= 2; reload++ {
			done := make(chan struct{})
			go func() {
				defer close(done)
				assert.NoError(t, c.ApplyLoadedConfig(context.Background()))
			}()
			synctest.Wait()
			require.Equal(t, reload, published, "reload %d did not publish", reload)
			require.True(t, isClosed(done), "reload %d waits for reconcile", reload)
		}
	})
}

func TestReloadCoordinator_CoalescesReconciles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		calls, running, published := 0, 0, 0
		publicTLS := inmocks.NewMockPublicTLSService(t)
		publicTLS.EXPECT().Reconcile(mock.Anything).RunAndReturn(func(ctx context.Context) error {
			calls++
			running++
			assert.Equal(t, 1, running)
			<-release
			assert.NoError(t, ctx.Err())
			running--
			return nil
		})
		c := newReconcileTestCoordinator(t, publicTLS, &published, zerowrap.Default())
		// A caller's cancellation must not reach the background run.
		ctx, cancel := context.WithCancel(context.Background())
		require.NoError(t, c.ApplyLoadedConfig(ctx))
		cancel()
		synctest.Wait()
		for range 3 {
			require.NoError(t, c.ApplyLoadedConfig(context.Background()))
		}
		synctest.Wait()
		require.Equal(t, 1, calls)

		release <- struct{}{}
		synctest.Wait()
		require.Equal(t, 2, calls)
		release <- struct{}{}
		synctest.Wait()
		require.Equal(t, 2, calls)
		require.NoError(t, c.Shutdown(context.Background()))
	})
}

func TestReloadCoordinator_ShutdownCancelsAndJoinsReconcile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var output bytes.Buffer
		log := zerowrap.New(zerowrap.Config{Level: "warn", Format: "json", Output: &output})
		unwind := make(chan struct{})
		var runCtx context.Context
		published := 0
		publicTLS := inmocks.NewMockPublicTLSService(t)
		publicTLS.EXPECT().Reconcile(mock.Anything).RunAndReturn(func(ctx context.Context) error {
			runCtx = ctx
			<-ctx.Done()
			<-unwind
			return ctx.Err()
		}).Once()
		c := newReconcileTestCoordinator(t, publicTLS, &published, log)
		require.NoError(t, c.ApplyLoadedConfig(context.Background()))
		synctest.Wait()
		require.NoError(t, c.ApplyLoadedConfig(context.Background())) // pending run

		// A run that ignores cancellation is abandoned at the deadline.
		expired, cancel := context.WithCancel(context.Background())
		cancel()
		require.ErrorIs(t, c.Shutdown(expired), context.Canceled)
		require.ErrorIs(t, runCtx.Err(), context.Canceled)

		done := make(chan struct{})
		go func() {
			defer close(done)
			assert.NoError(t, c.Shutdown(context.Background()))
		}()
		synctest.Wait()
		require.False(t, isClosed(done), "Shutdown did not join the run")
		close(unwind)
		synctest.Wait()
		require.True(t, isClosed(done))

		require.ErrorIs(t, c.ApplyLoadedConfig(context.Background()), context.Canceled)
		c.requestReconcile(context.Background())
		synctest.Wait()
		assert.Empty(t, output.String())
	})
}

func TestReloadCoordinator_WarnsOnReconcileError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var output bytes.Buffer
		log := zerowrap.New(zerowrap.Config{Level: "warn", Format: "json", Output: &output})
		published := 0
		publicTLS := inmocks.NewMockPublicTLSService(t)
		publicTLS.EXPECT().Reconcile(mock.Anything).Return(assert.AnError).Once()
		c := newReconcileTestCoordinator(t, publicTLS, &published, log)
		require.NoError(t, c.ApplyLoadedConfig(context.Background()))
		synctest.Wait()
		assert.Contains(t, output.String(), "failed to reconcile public TLS certificates after reload")
	})
}
