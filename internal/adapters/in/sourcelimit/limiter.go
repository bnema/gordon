// Package sourcelimit counts what each key, such as a client address or a
// host, holds of a shared total, so that one key cannot use it up.
package sourcelimit

import (
	"net/netip"
	"sync"
	"time"
)

const (
	// ipv6Bits groups IPv6 clients: one customer usually holds a /64.
	ipv6Bits = 64
	// warnInterval bounds the log lines about refusals.
	warnInterval = time.Minute
)

// SourceOf returns the counting key of a client address. ok is false for
// addresses that are never limited: exempt networks, invalid addresses,
// loopback and private addresses. A private address is often a container
// gateway or a reverse proxy that carries the traffic of every client.
func SourceOf(addr netip.Addr, exempt []netip.Prefix) (netip.Prefix, bool) {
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
		bits = ipv6Bits
	}
	return netip.PrefixFrom(addr, bits).Masked(), true
}

// Limiter counts the slots held per key. The zero value is ready to use.
type Limiter[K comparable] struct {
	mu     sync.Mutex
	held   map[K]int
	warned time.Time
}

// Acquire takes one slot for key and returns its release function, which may
// be called more than once. ok is false when key already holds limit slots.
func (l *Limiter[K]) Acquire(key K, limit int) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[key] >= limit {
		return nil, false
	}
	if l.held == nil {
		l.held = map[K]int{}
	}
	l.held[key]++
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.held[key]--; l.held[key] <= 0 {
			delete(l.held, key)
		}
	}), true
}

// Full reports whether key already holds limit slots.
func (l *Limiter[K]) Full(key K, limit int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held[key] >= limit
}

// Len returns the number of keys that hold a slot.
func (l *Limiter[K]) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.held)
}

// ShouldWarn reports whether a refusal may be logged now.
func (l *Limiter[K]) ShouldWarn(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.warned) < warnInterval {
		return false
	}
	l.warned = now
	return true
}
