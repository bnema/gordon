package traffic

import (
	"net"
	"net/netip"
	"time"

	"github.com/bnema/gordon/internal/adapters/in/sourcelimit"
)

const (
	defaultMaxConnectionsPerSource = 256
	defaultMaxSessionsPerSource    = 1024
)

// sourceLimiter counts what each client address holds on one entrypoint, so a
// single source cannot use up the entrypoint total.
type sourceLimiter struct {
	sources sourcelimit.Limiter[netip.Prefix]
}

// sourceOf returns the counting key of a peer. See sourcelimit.SourceOf.
func sourceOf(addr netip.Addr, exempt []netip.Prefix) (netip.Prefix, bool) {
	return sourcelimit.SourceOf(addr, exempt)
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
	return l.sources.Acquire(source, limit)
}

// full reports whether source already holds limit slots.
func (l *sourceLimiter) full(source netip.Prefix, limit int) bool {
	return l.sources.Full(source, limit)
}

// shouldWarn reports whether a refusal may be logged now.
func (l *sourceLimiter) shouldWarn(now time.Time) bool {
	return l.sources.ShouldWarn(now)
}
