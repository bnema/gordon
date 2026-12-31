package traffic

import (
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

func TestSourceOf(t *testing.T) {
	exempt := []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("2001:db8:ffff::/48")}
	for addr, want := range map[string]string{
		"203.0.113.7":          "203.0.113.7/32",
		"::ffff:203.0.113.7":   "203.0.113.7/32",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"2001:db8:1:2::1%eth0": "2001:db8:1:2::/64",
		"100.64.1.1":           "100.64.1.1/32",
		"198.51.100.9":         "",
		"2001:db8:ffff:1::1":   "",
		"127.0.0.1":            "",
		"::1":                  "",
		"172.17.0.1":           "",
		"::ffff:192.168.1.1":   "",
	} {
		source, limited := sourceOf(netip.MustParseAddr(addr), exempt)
		require.Equal(t, want != "", limited, addr)
		if limited {
			require.Equal(t, want, source.String(), addr)
		}
	}
	_, limited := sourceOf(netip.Addr{}, nil)
	require.False(t, limited)
}

func TestSourceLimiter(t *testing.T) {
	var limiter sourceLimiter
	a, b := netip.MustParsePrefix("203.0.113.1/32"), netip.MustParsePrefix("203.0.113.2/32")
	first, ok := limiter.acquire(a, 2)
	require.True(t, ok)
	_, ok = limiter.acquire(a, 2)
	require.True(t, ok)
	_, ok = limiter.acquire(a, 2)
	require.False(t, ok)
	releaseB, ok := limiter.acquire(b, 2)
	require.True(t, ok, "another source is still admitted")
	first()
	first()
	require.False(t, limiter.full(a, 2))
	require.True(t, limiter.full(a, 1), "a release counts once")
	releaseB()
	require.Equal(t, 1, limiter.sources.Len(), "a source without slots is forgotten")

	now := time.Now()
	require.True(t, limiter.shouldWarn(now))
	require.False(t, limiter.shouldWarn(now.Add(time.Second)))
}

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

func TestUDPLimitsSessionsPerSource(t *testing.T) {
	backend := startUDPEchoServer(t)
	graph := udpGraph(t, freeUDPAddress(t), backend.address)
	graph.Options.UDP.MaxSessionsPerSource = 1
	manager := NewManager()
	require.NoError(t, manager.Apply(t.Context(), &graph))
	defer shutdownManager(t, manager)
	runtime := manager.udpListeners[graph.EntryPoints[0].Name]
	if runtime == nil {
		for _, candidate := range manager.udpListeners {
			runtime = candidate
		}
	}
	options := domain.UDPOptions{IdleTimeout: time.Minute, MaxSessions: 10, MaxSessionsPerSource: 1}
	first, ok := runtime.session(netip.MustParseAddrPort("203.0.113.1:1000"), options)
	require.True(t, ok)
	_, ok = runtime.session(netip.MustParseAddrPort("203.0.113.1:1001"), options)
	require.False(t, ok)
	_, ok = runtime.session(netip.MustParseAddrPort("203.0.113.2:1000"), options)
	require.True(t, ok)
	runtime.removeSession(first)
	_, ok = runtime.session(netip.MustParseAddrPort("203.0.113.1:1001"), options)
	require.True(t, ok, "a closed session returns its slot")
}
