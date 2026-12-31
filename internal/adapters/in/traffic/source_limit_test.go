package traffic

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// addrConn is a connection from a chosen address.
type addrConn struct {
	net.Conn
	remote net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.remote }

// The connections stay open in the smart TCP sniffer, which waits for their
// first bytes: no listener or backend is needed, so the test runs in a bubble.
func TestEntryPointLimitsConnectionsPerSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		graph := tcpGraph(t, "127.0.0.1:443", "127.0.0.1:8080")
		graph.EntryPoints[0].Protocol = domain.EntryPointProtocolSmartTCP
		graph.Options.TCP.MaxConnectionsPerSource = 2
		graph.Options.SourceLimitExempt = []netip.Prefix{netip.MustParsePrefix("198.51.100.1/32")}
		manager := NewManager()
		manager.snapshot.Store(&graph)
		runtime := newEntryPointRuntime(t.Context(), manager, graph.EntryPoints[0], nil, nil, nil)
		manager.listeners[graph.EntryPoints[0].Name] = runtime

		connect := func(ip string) net.Conn {
			client, server := net.Pipe()
			t.Cleanup(func() { _ = client.Close() })
			runtime.activeWG.Add(1)
			go runtime.handleTCPConn(addrConn{Conn: server, remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: 1234}})
			return client
		}
		active := func(want int64) {
			t.Helper()
			synctest.Wait()
			require.Equal(t, want, manager.Status().Counters.ActiveTCPConnections)
		}
		first := connect("203.0.113.1")
		active(1)
		connect("203.0.113.1")
		active(2)
		connect("203.0.113.1")
		active(2)
		require.EqualValues(t, 1, manager.Status().Counters.TotalRefused)
		connect("203.0.113.2")
		active(3)
		for range 3 {
			connect("198.51.100.1")
		}
		active(6)
		require.NoError(t, first.Close())
		active(5)
		connect("203.0.113.1")
		active(6)
		require.EqualValues(t, 1, manager.Status().Counters.TotalRefused)
	})
}

// The limit comes from the applied graph, as for a datagram read from the
// socket. The backend never answers, so no session ends on its own.
func TestUDPLimitsSessionsPerSource(t *testing.T) {
	backend := newLiveUDPConn(t).RemoteAddr().String()
	graph := udpGraph(t, freeUDPAddress(t), backend)
	graph.Options.UDP.MaxSessionsPerSource = 1
	manager := NewManager()
	require.NoError(t, manager.Apply(t.Context(), &graph))
	defer shutdownManager(t, manager)
	manager.mu.Lock()
	runtime := manager.udpListeners["udp"]
	manager.mu.Unlock()
	require.NotNil(t, runtime)
	send := func(client string) *udpSession {
		t.Helper()
		addr := netip.MustParseAddrPort(client)
		runtime.handleDatagram(addr, []byte("hello"))
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		return runtime.sessions[addr]
	}

	first := send("203.0.113.1:1000")
	require.NotNil(t, first)
	require.Nil(t, send("203.0.113.1:1001"))
	require.NotNil(t, send("203.0.113.2:1000"))
	runtime.removeSession(first)
	require.NotNil(t, send("203.0.113.1:1001"), "a closed session returns its slot")
}

// Both datagrams pass the check made before the dial, so only the one made at
// publication can hold the limit.
func TestUDPLimitsSessionsPerSourceAtPublication(t *testing.T) {
	const wait = 5 * time.Second
	runtime, manager := newTestUDPRuntime(t, "127.0.0.1:15353")
	graph := *manager.snapshot.Load()
	graph.Options.UDP.MaxSessionsPerSource = 1
	manager.snapshot.Store(&graph)

	backends := []net.Conn{newLiveUDPConn(t), newLiveUDPConn(t)}
	dials := make(chan net.Conn, len(backends))
	for _, backend := range backends {
		dials <- backend
	}
	entered := make(chan struct{}, len(backends))
	release := make(chan struct{})
	runtime.dialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return <-dials, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	done := make(chan struct{}, len(backends))
	for _, client := range []string{"203.0.113.1:1000", "203.0.113.1:1001"} {
		go func() {
			runtime.handleDatagram(netip.MustParseAddrPort(client), []byte("hello"))
			done <- struct{}{}
		}()
	}
	receive := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(wait):
			require.Fail(t, what)
		}
	}
	for range backends {
		receive(entered, "a datagram did not reach the dial")
	}
	close(release)
	for range backends {
		receive(done, "a datagram was not handled")
	}

	runtime.mu.Lock()
	sessions := len(runtime.sessions)
	runtime.mu.Unlock()
	require.Equal(t, 1, sessions)
	require.EqualValues(t, 1, runtime.counters.totalRefused.Load())
}
