package proxy

import (
	"math"
	"net/http"
	"net/netip"
	"time"

	"bnema.dev/zerowrap"

	"github.com/bnema/gordon/internal/adapters/in/http/httphelper"
	"github.com/bnema/gordon/internal/adapters/in/sourcelimit"
	"github.com/bnema/gordon/internal/boundaries/in"
)

const (
	// unknownHostKey is the share of every host Gordon does not serve, so that
	// invented names cannot grow the host map. A routed host is never empty.
	unknownHostKey = ""
	// shareRetryAfter is the Retry-After of a refusal by a share, in seconds.
	shareRetryAfter = "5"
)

// admit takes the client share, the host share and the global slot of a
// request, in this order. It answers the request when one of them is full,
// and holds nothing then. release must be called when ok is true.
//
// Requests are counted even while unlimited, so that a reload which sets a
// limit sees the requests already in progress.
func (h *Handler) admit(w http.ResponseWriter, r *http.Request, host, clientIP string, cfg in.ProxyServiceConfig) (release func(), ok bool) {
	releaseClient, ok := h.admitClient(w, clientIP, cfg.MaxRequestsPerClient)
	if !ok {
		return nil, false
	}
	releaseHost, ok := h.admitHost(w, r, host, cfg.MaxRequestsPerHost)
	if !ok {
		releaseClient()
		return nil, false
	}
	releaseGlobal, ok := h.admitGlobal(w, cfg.MaxConcurrentConns)
	if !ok {
		releaseHost()
		releaseClient()
		return nil, false
	}
	return func() {
		releaseGlobal()
		releaseHost()
		releaseClient()
	}, true
}

// admitClient limits one client address. Trusted proxies are not limited: the
// address of one means that it sent no client address.
func (h *Handler) admitClient(w http.ResponseWriter, clientIP string, limit int) (func(), bool) {
	addr, err := netip.ParseAddr(clientIP)
	if err != nil || httphelper.IsTrustedProxy(clientIP, h.trustedNets) {
		return func() {}, true
	}
	source, limited := sourcelimit.SourceOf(addr, nil)
	if !limited {
		return func() {}, true
	}
	release, ok := h.clients.Acquire(source, shareLimit(limit))
	if ok {
		return release, true
	}
	if h.clients.ShouldWarn(time.Now()) {
		h.log.Warn().
			Str(zerowrap.FieldClientIP, httphelper.LogValue(source.String())).
			Int("limit", limit).
			Msg("client reached server.max_concurrent_requests_per_client")
	}
	w.Header().Set("Retry-After", shareRetryAfter)
	proxyError(w, "Too Many Requests", http.StatusTooManyRequests)
	return nil, false
}

func (h *Handler) admitHost(w http.ResponseWriter, r *http.Request, host string, limit int) (func(), bool) {
	key := unknownHostKey
	if h.proxySvc.IsKnownHost(r.Context(), host) {
		key = host
	}
	release, ok := h.hosts.Acquire(key, shareLimit(limit))
	if ok {
		return release, true
	}
	if h.hosts.ShouldWarn(time.Now()) {
		logged := key
		if key == unknownHostKey {
			logged = "unknown"
		}
		h.log.Warn().
			Str(zerowrap.FieldHost, httphelper.LogValue(logged)).
			Int("limit", limit).
			Msg("host reached server.max_concurrent_requests_per_host")
	}
	w.Header().Set("Retry-After", shareRetryAfter)
	proxyError(w, "Service Unavailable", http.StatusServiceUnavailable)
	return nil, false
}

// admitGlobal limits the requests of all clients and hosts together.
func (h *Handler) admitGlobal(w http.ResponseWriter, limit int) (func(), bool) {
	if active := h.activeConns.Add(1); limit > 0 && active > int64(limit) {
		h.activeConns.Add(-1)
		proxyError(w, "Service Unavailable", http.StatusServiceUnavailable)
		return nil, false
	}
	return func() { h.activeConns.Add(-1) }, true
}

// shareLimit maps the configured "0 = no limit" to the limiter.
func shareLimit(limit int) int {
	if limit <= 0 {
		return math.MaxInt
	}
	return limit
}
