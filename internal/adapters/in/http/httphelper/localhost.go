package httphelper

import (
	"context"
	"net"
	"net/http"
	"net/netip"
)

type publicEdgeHostKey struct{}

// WithPublicEdgeHost marks a request the public edge serves in-process and
// records the configured host it was matched to.
func WithPublicEdgeHost(ctx context.Context, host string) context.Context {
	return context.WithValue(ctx, publicEdgeHostKey{}, host)
}

// PublicEdgeHost returns the host recorded by WithPublicEdgeHost.
func PublicEdgeHost(r *http.Request) (string, bool) {
	host, ok := r.Context().Value(publicEdgeHostKey{}).(string)
	return host, ok
}

// IsLocalhostRequest reports whether the request originates from localhost.
// SECURITY: Uses RemoteAddr (server-set) instead of Host header (client-spoofable).
// Requests marked by the public edge never qualify: a loopback peer there is a
// local proxy or tunnel carrying someone else's traffic.
func IsLocalhostRequest(r *http.Request) bool {
	if _, public := PublicEdgeHost(r); public {
		return false
	}
	addr, ok := remoteAddr(r)
	return ok && addr.IsLoopback()
}

func remoteAddr(r *http.Request) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	return addr, err == nil
}
