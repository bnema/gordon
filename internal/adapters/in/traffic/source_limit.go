package traffic

import (
	"net"
	"net/netip"
	"sync"
	"time"
)

const (
	defaultMaxConnectionsPerSource = 256
	defaultMaxSessionsPerSource    = 1024
	// sourceIPv6Bits groups IPv6 clients: one customer usually holds a /64.
	sourceIPv6Bits = 64
	// sourceWarnInterval bounds the log lines about refused sources.
	sourceWarnInterval = time.Minute
)

// sourceLimiter counts what each client address holds on one entrypoint, so a
// single source cannot use up the entrypoint total.
type sourceLimiter struct {
	mu     sync.Mutex
	held   map[netip.Prefix]int
	warned time.Time
}

// sourceOf returns the counting key of a peer. ok is false for peers that are
// never limited: exempt networks, unparsable addresses, loopback and private
// addresses. A private peer is often a container gateway or a reverse proxy
// that carries the connections of every client.
func sourceOf(addr netip.Addr, exempt []netip.Prefix) (netip.Prefix, bool) {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() {
		return netip.Prefix{}, false
	}
	for _, network := range exempt {
		if network.Contains(addr) {
			return netip.Prefix{}, false
		}
	}
	bits := addr.BitLen()
	if addr.Is6() {
		bits = sourceIPv6Bits
	}
	return netip.PrefixFrom(addr, bits).Masked(), true
}

func peerAddr(addr net.Addr) netip.Addr {
	if addr == nil {
		return netip.Addr{}
	}
	parsed, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return netip.Addr{}
	}
	return parsed.Addr()
}

// acquire takes one slot for source and returns its release function, which may
// be called more than once. ok is false when source already holds limit slots.
func (l *sourceLimiter) acquire(source netip.Prefix, limit int) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[source] >= limit {
		return nil, false
	}
	if l.held == nil {
		l.held = map[netip.Prefix]int{}
	}
	l.held[source]++
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.held[source]--; l.held[source] <= 0 {
			delete(l.held, source)
		}
	}), true
}

// full reports whether source already holds limit slots.
func (l *sourceLimiter) full(source netip.Prefix, limit int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held[source] >= limit
}

// shouldWarn reports whether a refusal may be logged now.
func (l *sourceLimiter) shouldWarn(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.warned) < sourceWarnInterval {
		return false
	}
	l.warned = now
	return true
}
