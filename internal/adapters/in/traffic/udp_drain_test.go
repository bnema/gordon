package traffic

import (
	"context"
	"net"
	"net/netip"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

const udpTestDrain = time.Second

// udpDrainFixture drives the drains of a retained entrypoint as Apply does.
// Backends are pipes, so that the whole runtime lives in a synctest bubble.
type udpDrainFixture struct {
	t       *testing.T
	manager *Manager
	runtime *udpEntryPointRuntime
	graph   domain.TrafficGraph
}

func newUDPDrainFixture(t *testing.T, graph domain.TrafficGraph) *udpDrainFixture {
	manager := NewManager()
	manager.snapshot.Store(&graph)
	entry := newUDPEntryPointRuntime(t.Context(), manager, graph.EntryPoints[0], newScriptedPacketConn(), nil)
	entry.dialContext = func(context.Context, string, string) (net.Conn, error) {
		backend, peer := net.Pipe()
		t.Cleanup(func() { _ = peer.Close() })
		return backend, nil
	}
	return &udpDrainFixture{t: t, manager: manager, runtime: entry, graph: graph}
}

// apply publishes the backend on port, or withdraws the route when port is 0.
func (f *udpDrainFixture) apply(port int) {
	next := cloneTrafficGraph(f.graph)
	if port == 0 {
		next.Routers = nil
	} else {
		next.Services[0].Backends[0].Port = port
	}
	f.manager.snapshot.Store(&next)
	listeners := map[string]*udpEntryPointRuntime{"udp": f.runtime}
	drainRetainedUDPSessions(listeners, listeners, udpTestDrain)
}

func (f *udpDrainFixture) open(clientPort uint16) *udpSession {
	f.t.Helper()
	client := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), clientPort)
	session, ok := f.runtime.session(client, effectiveUDPOptions(domain.UDPOptions{}))
	require.True(f.t, ok)
	return session
}

func (f *udpDrainFixture) published(session *udpSession) bool {
	f.runtime.mu.Lock()
	defer f.runtime.mu.Unlock()
	return f.runtime.sessions[session.clientAddr] == session
}

func (f *udpDrainFixture) stop() {
	f.runtime.cancel()
	f.runtime.closeSessions()
	f.runtime.runWG.Wait()
}

func sleepAndSettle(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func TestUDPDrainClosesOnlySessionsStaleWhenScheduled(t *testing.T) {
	graph := udpGraph(t, "127.0.0.1:5000", "127.0.0.1:6001")

	t.Run("backend changes twice before the timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newUDPDrainFixture(t, graph)
			defer f.stop()
			onA := f.open(1000)
			f.apply(6002)
			onB := f.open(1001)
			sleepAndSettle(udpTestDrain / 2)
			f.apply(6003)
			onC := f.open(1002)

			sleepAndSettle(udpTestDrain / 2)
			assert.False(t, f.published(onA), "A drains after its timeout")
			assert.True(t, f.published(onB), "B keeps its own drain budget")
			assert.True(t, f.published(onC))
			sleepAndSettle(udpTestDrain)
			assert.False(t, f.published(onB))
			assert.True(t, f.published(onC), "the current backend is never drained")
		})
	})

	t.Run("route withdrawn then restored", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newUDPDrainFixture(t, graph)
			defer f.stop()
			before := f.open(1000)
			f.apply(0)
			sleepAndSettle(udpTestDrain / 2)
			f.apply(6001)
			after := f.open(1001)

			sleepAndSettle(udpTestDrain)
			assert.False(t, f.published(before))
			assert.True(t, f.published(after), "a session opened after the route returned stays")
		})
	})

	t.Run("unchanged backend schedules nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newUDPDrainFixture(t, graph)
			defer f.stop()
			session := f.open(1000)
			synctest.Wait()
			goroutines := runtime.NumGoroutine()
			for range 20 {
				f.apply(6001)
			}
			assert.LessOrEqual(t, runtime.NumGoroutine(), goroutines)
			sleepAndSettle(2 * udpTestDrain)
			assert.True(t, f.published(session))
		})
	})
}

// A dial that started before the reload publishes after the drain was
// scheduled, and must still not outlive the drain budget.
func TestUDPDrainCoversDialInFlightAtReload(t *testing.T) {
	graph := udpGraph(t, "127.0.0.1:5000", "127.0.0.1:6001")
	graph.Options.UDP.DrainTimeout = udpTestDrain
	synctest.Test(t, func(t *testing.T) {
		f := newUDPDrainFixture(t, graph)
		defer f.stop()
		dial := f.runtime.dialContext
		release := make(chan struct{})
		f.runtime.dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			<-release
			return dial(ctx, network, address)
		}
		opened := make(chan *udpSession, 1)
		go func() {
			session, _ := f.runtime.session(netip.MustParseAddrPort("127.0.0.1:1000"), effectiveUDPOptions(domain.UDPOptions{}))
			opened <- session
		}()
		synctest.Wait()
		f.apply(6002)
		close(release)
		session := <-opened
		require.NotNil(t, session)

		sleepAndSettle(2 * udpTestDrain)
		assert.False(t, f.published(session))
	})
}
