package app

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/zerowrap"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTrailingTestCoordinator reports when each apply starts, then runs during.
func newTrailingTestCoordinator(t *testing.T, during func(n int, ctx context.Context) error) (*reloadCoordinator, *[]time.Duration) {
	t.Helper()
	v := viper.New()
	v.Set("server.gordon_domain", "reload.example.com")
	start, applies := time.Now(), &[]time.Duration{}
	apply := func(ctx context.Context, _ Config) error {
		*applies = append(*applies, time.Since(start))
		return during(len(*applies), ctx)
	}
	c := newReloadCoordinator(staticConfig(v), &reloadRecorder{}, &proxyRecorder{}, nil, nil, apply, zerowrap.Default())
	t.Cleanup(c.Stop)
	return c, applies
}

func at(ms int) time.Duration { return time.Duration(ms) * time.Millisecond }

// An immediate reload covers the one scheduled before it, and its waiters.
func TestImmediateReloadCancelsPendingTrailingReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, applies := newTrailingTestCoordinator(t, func(int, context.Context) error { return nil })
		require.NoError(t, c.Trigger(t.Context()))
		time.Sleep(at(400))
		waited := make(chan error, 1)
		go func() {
			_, err := c.TriggerAndWait(t.Context())
			waited <- err
		}()
		time.Sleep(at(200))
		require.NoError(t, c.Trigger(t.Context()))
		synctest.Wait()
		require.Len(t, waited, 1, "answered by the immediate reload")
		require.NoError(t, <-waited)

		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, []time.Duration{0, at(600)}, *applies)
	})
}

// A request made once the reload read the file is not covered by it.
func TestRequestDuringImmediateReloadStillRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, applies := newTrailingTestCoordinator(t, func(n int, _ context.Context) error {
			if n == 2 {
				time.Sleep(at(100))
			}
			return nil
		})
		require.NoError(t, c.Trigger(t.Context()))
		time.Sleep(at(400))
		require.NoError(t, c.Trigger(t.Context()))
		time.Sleep(at(200))
		go func() { _ = c.Trigger(t.Context()) }()
		synctest.Wait()
		require.NoError(t, c.Trigger(t.Context()))

		time.Sleep(time.Second)
		synctest.Wait()
		assert.Len(t, *applies, 3)
	})
}

// A reload abandoned by its caller covered nothing: the pending change runs.
func TestCancelledImmediateReloadKeepsPendingChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c, applies := newTrailingTestCoordinator(t, func(n int, applyCtx context.Context) error {
			if n != 2 {
				return nil
			}
			cancel()
			<-applyCtx.Done()
			return applyCtx.Err()
		})
		require.NoError(t, c.Trigger(t.Context()))
		time.Sleep(at(400))
		require.NoError(t, c.Trigger(t.Context()))
		time.Sleep(at(200))
		require.ErrorIs(t, c.Trigger(ctx), context.Canceled)

		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, []time.Duration{0, at(600), at(1100)}, *applies)
	})
}

// The waiter of the pending reload is not answered with another caller's
// cancellation.
func TestCancelledImmediateReloadKeepsPendingWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c, _ := newTrailingTestCoordinator(t, func(n int, applyCtx context.Context) error {
			if n != 2 {
				return nil
			}
			cancel()
			<-applyCtx.Done()
			return applyCtx.Err()
		})
		require.NoError(t, c.Trigger(t.Context()))
		time.Sleep(at(400))
		waited := make(chan error, 1)
		go func() {
			_, err := c.TriggerAndWait(t.Context())
			waited <- err
		}()
		time.Sleep(at(200))
		require.ErrorIs(t, c.Trigger(ctx), context.Canceled)

		require.NoError(t, <-waited)
	})
}
