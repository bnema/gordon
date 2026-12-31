package sourcelimit

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
		source, limited := SourceOf(netip.MustParseAddr(addr), exempt)
		require.Equal(t, want != "", limited, addr)
		if limited {
			require.Equal(t, want, source.String(), addr)
		}
	}
	_, limited := SourceOf(netip.Addr{}, nil)
	require.False(t, limited)
}

func TestLimiter(t *testing.T) {
	var limiter Limiter[netip.Prefix]
	a, b := netip.MustParsePrefix("203.0.113.1/32"), netip.MustParsePrefix("203.0.113.2/32")
	first, ok := limiter.Acquire(a, 2)
	require.True(t, ok)
	_, ok = limiter.Acquire(a, 2)
	require.True(t, ok)
	_, ok = limiter.Acquire(a, 2)
	require.False(t, ok)
	releaseB, ok := limiter.Acquire(b, 2)
	require.True(t, ok, "another source is still admitted")
	first()
	first()
	require.False(t, limiter.Full(a, 2))
	require.True(t, limiter.Full(a, 1), "a release counts once")
	releaseB()
	require.Equal(t, 1, limiter.Len(), "a source without slots is forgotten")

	now := time.Now()
	require.True(t, limiter.ShouldWarn(now))
	require.False(t, limiter.ShouldWarn(now.Add(time.Second)))
}
