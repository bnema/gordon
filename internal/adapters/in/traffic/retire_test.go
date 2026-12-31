package traffic

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// gatedListener holds the first Close, which pauses Apply between the swap of
// the listeners and the start of the drains.
type gatedListener struct {
	net.Listener
	closes  atomic.Int32
	closing chan struct{}
	release chan struct{}
}

func (l *gatedListener) Close() error {
	if l.closes.Add(1) == 1 {
		close(l.closing)
		<-l.release
	}
	return nil
}

func TestShutdownRightAfterSwapWaitsForRemovedRuntime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := &gatedListener{closing: make(chan struct{}), release: make(chan struct{})}
		manager := NewManager()
		runtime := newEntryPointRuntime(t.Context(), manager,
			domain.EntryPoint{Name: "old", Address: "127.0.0.1:1", Protocol: domain.EntryPointProtocolTCP}, listener, nil, nil)
		runtime.activeWG.Add(1) // a client still being served
		manager.listeners["old"] = runtime

		applied := make(chan error, 1)
		go func() { applied <- manager.Apply(t.Context(), &domain.TrafficGraph{}) }()
		<-listener.closing

		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- manager.Shutdown(ctx) }()
		synctest.Wait()
		early := len(stopped) > 0

		runtime.activeWG.Done()
		require.NoError(t, <-stopped)
		close(listener.release)
		require.NoError(t, <-applied)
		require.False(t, early, "Shutdown returned while the removed entrypoint still served")
	})
}
