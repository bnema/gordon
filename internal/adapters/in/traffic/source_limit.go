package traffic

import (
	"net"
	"net/netip"
)

const (
	defaultMaxConnectionsPerSource = 256
	defaultMaxSessionsPerSource    = 1024
)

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
