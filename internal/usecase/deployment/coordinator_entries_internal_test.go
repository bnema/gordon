package deployment

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (c *appCoordinator) entries() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.locks)
}

// App names come from callers, so a lock nobody holds or waits for is dropped.
func TestAppCoordinator_DropsIdleEntries(t *testing.T) {
	coord := newAppCoordinator()
	release, err := coord.acquire(context.Background(), "blog")
	require.NoError(t, err)

	_, ok := coord.tryAcquire("blog")
	require.False(t, ok)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = coord.acquire(canceled, "blog")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, coord.entries(), "a held lock stays")

	release()
	assert.Zero(t, coord.entries())
	other, ok := coord.tryAcquire("unknown")
	require.True(t, ok)
	other()
	assert.Zero(t, coord.entries())
}

// Dropping an entry must never give one app two locks at once.
func TestAppCoordinator_ExcludesWhileEntriesAreDropped(t *testing.T) {
	coord := newAppCoordinator()
	held := 0 // unguarded on purpose: -race reports a second holder
	var workers sync.WaitGroup
	for i := range 16 {
		workers.Go(func() {
			for j := range 500 {
				ctx, cancel := context.WithCancel(context.Background())
				if (i+j)%3 == 0 {
					cancel()
				}
				release, ok := func() (func(), bool) {
					if (i+j)%2 == 0 {
						return coord.tryAcquire("blog")
					}
					release, err := coord.acquire(ctx, "blog")
					return release, err == nil
				}()
				if ok {
					held++
					held--
					release()
				}
				cancel()
			}
		})
	}
	workers.Wait()
	assert.Zero(t, held)
	assert.Zero(t, coord.entries())
}
