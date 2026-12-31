package deployment_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
)

// A recovery stuck in an engine call that ignores cancellation still uses the
// state and the runtime: the caller must learn it.
func TestStopBootReportsRecoveryStillRunning(t *testing.T) {
	store := newTestStore(t)
	seedRunningApp(t, store, "aaa", 42000)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		runtime := outmocks.NewMockContainerRuntime(t)
		runtime.EXPECT().IsContainerRunning(mock.Anything, "c-aaa").Return(false, nil)
		runtime.EXPECT().StartContainer(mock.Anything, "c-aaa").RunAndReturn(func(context.Context, string) error {
			<-release
			return assert.AnError
		}).Once()
		runtime.EXPECT().InspectContainer(mock.Anything, mock.Anything).Return(nil, assert.AnError).Maybe()
		svc := bootService(store, runtime, func(string) int { return 200 })
		require.NoError(t, svc.ReconcileBoot(context.Background()))

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.ErrorIs(t, svc.StopBoot(ctx), context.DeadlineExceeded)

		close(release)
		synctest.Wait()
		require.NoError(t, svc.StopBoot(context.Background()))
	})
}
