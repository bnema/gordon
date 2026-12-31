// Package proxy implements the HTTP adapter for the reverse proxy.
package proxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"

	"bnema.dev/zerowrap"

	gordonhttp "github.com/bnema/gordon/internal/adapters/in/http/httphelper"
	"github.com/bnema/gordon/internal/adapters/in/http/middleware"
	"github.com/bnema/gordon/internal/adapters/in/sourcelimit"
	"github.com/bnema/gordon/internal/boundaries/in"
	"github.com/bnema/gordon/internal/domain"
)

// Handler implements http.Handler for the reverse proxy.
// It owns all HTTP-level concerns: concurrency limiting, body size enforcement,
// transport selection, and reverse proxy execution.
// Routing decisions are delegated to the ProxyService usecase.
type Handler struct {
	proxySvc     in.ProxyService
	log          zerowrap.Logger
	trustedNets  []*net.IPNet
	appTransport http.RoundTripper
	h2cTransport http.RoundTripper
	// registryHandler serves the registry domain in-process. It is wired
	// only when registry authentication is on: with auth disabled the
	// registry is a local-only service reached by direct loopback
	// connection, never through public ingress.
	registryHandler http.Handler
	// ciHandler serves the CI host in-process. Nil means no CI router is
	// wired and CI-host matching is skipped.
	ciHandler http.Handler
	// appHandler resolves and forwards app and external-route requests,
	// behind the restriction set with WithAppAccess.
	appHandler  http.Handler
	activeConns atomic.Int64
	// clients and hosts hold the share of each in the concurrent requests.
	clients sourcelimit.Limiter[netip.Prefix]
	hosts   sourcelimit.Limiter[string]
}

// NewHandler creates a new proxy HTTP handler. The registry domain is refused
// until a handler is wired with WithRegistryHandler.
func NewHandler(proxySvc in.ProxyService, trustedNets []*net.IPNet, log zerowrap.Logger) *Handler {
	h := &Handler{
		proxySvc:     proxySvc,
		log:          log,
		trustedNets:  trustedNets,
		appTransport: newAppTransport(),
		h2cTransport: newH2CTransport(),
	}
	h.appHandler = http.HandlerFunc(h.serveTarget)
	return h
}

// WithRegistryHandler serves public registry-domain requests with the
// registry, token and admin handlers, middleware included. Callers wire it
// only when authentication is enabled: a disabled-auth registry must stay
// unreachable through public ingress.
func (h *Handler) WithRegistryHandler(registry http.Handler) *Handler {
	h.registryHandler = registry
	return h
}

// WithCIHandler wires the CI router. Requests whose Host is the configured
// CI domain are served by it in-process and never forwarded to the
// registry listener or an app.
func (h *Handler) WithCIHandler(ci http.Handler) *Handler {
	h.ciHandler = ci
	return h
}

// WithAppAccess restricts every request that is not for the registry or CI
// host: app, external-route and unknown hosts. It runs before the target
// lookup, so a refused client can neither probe hosts nor wake a backend.
// A nil middleware means no restriction.
func (h *Handler) WithAppAccess(mw func(http.Handler) http.Handler) *Handler {
	if mw != nil {
		h.appHandler = mw(http.HandlerFunc(h.serveTarget))
	}
	return h
}

type noRoutesKey struct{}

// WithoutRoutes wraps a handler for an entrypoint that serves no app, external,
// registry or CI host. What the wrapped chain answers before the proxy still
// works there: ACME challenges, HTTPS redirects and CA onboarding.
func WithoutRoutes(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), noRoutesKey{}, true)))
	})
}

// ServeHTTP handles incoming HTTP requests and proxies them to the appropriate backend.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg := h.proxySvc.ProxyConfig()

	host := normalizeRequestHost(r.Host)
	if host == "" {
		proxyError(w, "Bad Request", http.StatusBadRequest)
		return
	}

	// Hosts belong to one entrypoint, whose trusted_cidrs must not be bypassed
	// through another one.
	if r.Context().Value(noRoutesKey{}) != nil {
		h.log.Debug().Str(zerowrap.FieldHost, gordonhttp.LogValue(host)).Msg("request refused: this entrypoint serves no host")
		proxyError(w, "404 page not found", http.StatusNotFound)
		return
	}

	// SECURITY: Limit concurrent requests, per client, per host and in total,
	// to prevent resource exhaustion.
	clientIP := middleware.GetClientIP(r, h.trustedNets)
	release, ok := h.admit(w, r, host, clientIP, cfg)
	if !ok {
		return
	}
	defer release()

	// SECURITY: Limit request body size to prevent resource exhaustion.
	if cfg.MaxBodySize > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxBodySize)
	}

	// Enrich request context with fields for downstream logging
	ctx := zerowrap.CtxWithFields(r.Context(), map[string]any{
		zerowrap.FieldLayer:    "adapter",
		zerowrap.FieldAdapter:  "http",
		zerowrap.FieldMethod:   gordonhttp.LogMethod(r.Method),
		zerowrap.FieldPath:     gordonhttp.LogValue(r.URL.Path),
		zerowrap.FieldHost:     gordonhttp.LogValue(r.Host),
		zerowrap.FieldClientIP: clientIP,
	})
	r = r.WithContext(ctx)
	log := zerowrap.FromCtx(ctx)

	// The CI host is answered by the in-process CI router, before the
	// registry branch, so it can never reach the full registry or admin.
	if h.ciHandler != nil && h.proxySvc.IsCIDomain(host) {
		log.Debug().Msg("routing request to CI router")
		h.ciHandler.ServeHTTP(w, r)
		return
	}

	// Check if this is the registry domain
	if h.proxySvc.IsRegistryDomain(host) {
		if h.registryHandler == nil {
			// Auth is disabled: the registry is local-only and never
			// reachable through public ingress.
			log.Warn().Str(zerowrap.FieldHost, gordonhttp.LogValue(host)).Msg("registry request denied: authentication disabled")
			proxyError(w, "404 page not found", http.StatusNotFound)
			return
		}
		log.Debug().Msg("routing request to registry")
		h.serveRegistry(w, r, host)
		return
	}

	h.appHandler.ServeHTTP(w, r)
}

// serveTarget resolves the backend of an app or external-route host and
// forwards the request to it. ServeHTTP has already validated the host.
func (h *Handler) serveTarget(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	log := zerowrap.FromCtx(ctx)
	host := normalizeRequestHost(r.Host)

	// Get target for this domain
	log.Debug().Str("resolving_target_for", gordonhttp.LogValue(host)).Msg("looking up proxy target")
	target, err := h.proxySvc.GetTarget(ctx, host)
	if err != nil {
		logTargetError(log, err)
		targetError(w, err)
		return
	}

	log.Debug().
		Str("host", target.Host).
		Int("port", target.Port).
		Str("container_id", target.ContainerID).
		Msg("resolved proxy target")

	h.forwardToTarget(w, r, target, h.proxySvc.ProxyConfig().MaxResponseSize)
}

func normalizeRequestHost(host string) string {
	host = strings.TrimSpace(host)
	if h, port, err := net.SplitHostPort(host); err == nil {
		portNum, err := strconv.Atoi(port)
		if err != nil || portNum < 1 || portNum > 65535 {
			return ""
		}
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		inner := strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
		if ip := net.ParseIP(inner); ip == nil || ip.To4() != nil {
			return ""
		}
		host = inner
	} else if strings.Contains(host, ":") {
		return ""
	}
	host = strings.ToLower(host)
	host = strings.TrimSuffix(host, ".")
	// The lookups trim spaces, so a host that kept one would be served like
	// the plain name while counting in a share of its own.
	if strings.ContainsFunc(host, unicode.IsSpace) {
		return ""
	}
	return host
}

// logTargetError logs a failed target resolution by kind: a client that
// gave up is routine, an unavailable app target is not a missing route.
func logTargetError(log zerowrap.Logger, err error) {
	switch {
	case errors.Is(err, domain.ErrTargetUnavailable):
		log.Warn().Err(gordonhttp.LogError(err)).Msg("app target unavailable")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		log.Debug().Err(gordonhttp.LogError(err)).Msg("client canceled while resolving target")
	default:
		log.Warn().Err(gordonhttp.LogError(err)).Msg("no route found for domain")
	}
}

func targetError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrTargetUnavailable):
		w.Header().Set("Retry-After", "5")
		proxyError(w, "Service Unavailable", http.StatusServiceUnavailable)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		clientClosedRequest(w)
	default:
		proxyError(w, "404 page not found", http.StatusNotFound)
	}
}
