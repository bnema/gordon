package app

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	adminhttp "github.com/bnema/gordon/internal/adapters/in/http/admin"
	authhandler "github.com/bnema/gordon/internal/adapters/in/http/auth"
)

// registryEdge wires the real registry listener handler and public edges with
// authentication enabled.
func registryEdge(t *testing.T, mutate func(*Config)) (listener, httpEdge, httpsEdge http.Handler) {
	t.Helper()
	_, cfg := readSetImageConfig(t, setImageTOML)
	cfg.Auth.Enabled = true
	cfg.API.RateLimit.Enabled = true
	cfg.API.RateLimit.GlobalRPS, cfg.API.RateLimit.PerIPRPS, cfg.API.RateLimit.Burst = 500, 50, 100
	cfg.API.RateLimit.TrustedProxies = nil
	mutate(&cfg)
	svc := ciEdgeServices(t, cfg)
	svc.adminHandler = &adminhttp.Handler{}
	svc.internalRegUser, svc.internalRegPass = "gordon-internal", "internal-password"
	svc.authHandler = authhandler.NewHandler(svc.authSvc, authhandler.InternalAuth{Username: svc.internalRegUser, Password: svc.internalRegPass}, zerowrap.Default())
	return createHTTPHandlers(svc, cfg, zerowrap.Default(), nil)
}

func edgeGet(h http.Handler, peer, path string, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "https://gordon.example"+path, nil)
	req.RemoteAddr = net.JoinHostPort(peer, "4242")
	for _, m := range mutate {
		m(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRegistryEdge_AllowlistSeesRealClient(t *testing.T) {
	listener, _, edge := registryEdge(t, func(cfg *Config) {
		cfg.Server.RegistryAllowedIPs = []string{"100.64.0.0/10"}
		cfg.API.RateLimit.TrustedProxies = []string{"10.0.0.5", "127.0.0.1"}
	})
	via := func(ip string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("X-Forwarded-For", ip) }
	}
	for name, h := range map[string]http.Handler{"listener": listener, "edge": edge} {
		for _, path := range []string{"/v2/", "/auth/token"} {
			assert.Equal(t, http.StatusForbidden, edgeGet(h, "203.0.113.10", path).Code, "%s %s: unlisted client", name, path)
			assert.Equal(t, http.StatusForbidden, edgeGet(h, "203.0.113.10", path, via("100.64.0.9")).Code, "%s %s: spoofed header", name, path)
			assert.Equal(t, http.StatusForbidden, edgeGet(h, "10.0.0.5", path, via("203.0.113.10")).Code, "%s %s: unlisted client behind a proxy", name, path)
			assert.Equal(t, http.StatusForbidden, edgeGet(h, "127.0.0.1", path, via("203.0.113.10")).Code, "%s %s: unlisted client behind a local proxy", name, path)
			assert.Equal(t, http.StatusUnauthorized, edgeGet(h, "100.64.0.9", path).Code, "%s %s: listed client", name, path)
			assert.Equal(t, http.StatusUnauthorized, edgeGet(h, "10.0.0.5", path, via("100.64.0.9")).Code, "%s %s: listed client behind a proxy", name, path)
		}
	}
}

// A loopback peer of the public edge is a local proxy or tunnel: it must not
// open the allowlist to the clients it carries.
func TestRegistryEdge_AllowlistLoopbackPeers(t *testing.T) {
	paths := []string{"/v2/", "/auth/token"}
	allow := func(ips ...string) func(*Config) {
		return func(cfg *Config) { cfg.Server.RegistryAllowedIPs = ips }
	}

	listener, httpEdge, edge := registryEdge(t, allow("100.64.0.0/10"))
	for _, path := range paths {
		for _, peer := range []string{"127.0.0.1", "::1"} {
			assert.Equal(t, http.StatusForbidden, edgeGet(edge, peer, path).Code, "%s %s: unlisted loopback peer", peer, path)
			assert.Equal(t, http.StatusUnauthorized, edgeGet(listener, peer, path).Code, "%s %s: direct listener", peer, path)
		}
	}
	plain := func(r *http.Request) { r.TLS = nil }
	assert.Equal(t, http.StatusForbidden, edgeGet(httpEdge, "127.0.0.1", "/v2/", plain).Code, "cleartext edge")

	_, _, edge = registryEdge(t, allow("127.0.0.1"))
	for _, path := range paths {
		assert.Equal(t, http.StatusUnauthorized, edgeGet(edge, "127.0.0.1", path).Code, "%s: listed loopback peer", path)
	}

	listener, _, edge = registryEdge(t, func(cfg *Config) {
		cfg.Server.RegistryAllowedIPs = []string{"100.64.0.0/10"}
		cfg.API.RateLimit.TrustedProxies = []string{"127.0.0.1"}
	})
	via := func(ip string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("X-Forwarded-For", ip) }
	}
	for name, h := range map[string]http.Handler{"listener": listener, "edge": edge} {
		for _, path := range paths {
			assert.Equal(t, http.StatusUnauthorized, edgeGet(h, "127.0.0.1", path, via("100.64.0.9")).Code, "%s %s: listed client", name, path)
			assert.Equal(t, http.StatusForbidden, edgeGet(h, "127.0.0.1", path, via("203.0.113.10")).Code, "%s %s: unlisted client", name, path)
		}
	}
}

func TestRegistryEdge_ClientsHaveSeparateRateLimits(t *testing.T) {
	for _, path := range []string{"/v2/", "/auth/token", "/admin/status"} {
		synctest.Test(t, func(t *testing.T) {
			_, _, edge := registryEdge(t, func(*Config) {})
			for range 100 {
				edgeGet(edge, "203.0.113.10", path)
			}
			// 100 ms refill 50 global requests but only 5 per client.
			time.Sleep(100 * time.Millisecond)
			limited := 0
			for range 10 {
				if edgeGet(edge, "203.0.113.10", path).Code == http.StatusTooManyRequests {
					limited++
				}
			}
			assert.Equal(t, 5, limited, "%s: the busy client is limited", path)
			for range 20 {
				require.NotEqual(t, http.StatusTooManyRequests, edgeGet(edge, "203.0.113.11", path).Code, "%s: another client is not", path)
			}
		})
	}
}

// Clients send long-lived credentials to the announced realm: it must be the
// public endpoint, never a port on the client's own machine.
func TestRegistryEdge_ChallengeNamesPublicTokenEndpoint(t *testing.T) {
	listener, httpEdge, edge := registryEdge(t, func(cfg *Config) { cfg.API.RateLimit.TrustedProxies = []string{"10.0.0.5"} })
	const want = `Bearer realm="https://gordon.example/auth/token",service="gordon-registry"`
	spoof := func(r *http.Request) { r.Header.Set("X-Forwarded-Host", "evil.example") }
	assert.Equal(t, want, edgeGet(edge, "203.0.113.10", "/v2/", spoof).Header().Get("WWW-Authenticate"))
	plain := func(r *http.Request) { r.TLS = nil }
	assert.Equal(t, want, edgeGet(httpEdge, "10.0.0.5", "/v2/", plain).Header().Get("WWW-Authenticate"), "TLS ends at the front proxy")
	port := func(r *http.Request) { r.Host = "GORDON.example.:8443" }
	assert.Equal(t, `Bearer realm="https://gordon.example:8443/auth/token",service="gordon-registry"`,
		edgeGet(edge, "203.0.113.10", "/v2/", port).Header().Get("WWW-Authenticate"))
	direct := func(r *http.Request) { r.TLS, r.Host = nil, "localhost:5000" }
	assert.Equal(t, `Bearer realm="http://localhost:5000/auth/token",service="gordon-registry"`,
		edgeGet(listener, "127.0.0.1", "/v2/", direct).Header().Get("WWW-Authenticate"))
}

// The instance credential is for loopback connections to the registry
// listener. A local proxy or tunnel in front of the edge is not one.
func TestRegistryEdge_RefusesInternalCredential(t *testing.T) {
	_, _, edge := registryEdge(t, func(*Config) {})
	internal := func(r *http.Request) { r.SetBasicAuth("gordon-internal", "internal-password") }
	for _, peer := range []string{"203.0.113.10", "127.0.0.1"} {
		assert.Equal(t, http.StatusUnauthorized, edgeGet(edge, peer, "/v2/", internal).Code, peer)
		assert.Equal(t, http.StatusUnauthorized, edgeGet(edge, peer, "/auth/token", internal).Code, peer)
	}
}

func TestEdge_SpansNeverCarryCredentialsFromQuery(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	listener, httpEdge, edge := registryEdge(t, func(*Config) {})
	for _, h := range []http.Handler{listener, httpEdge, edge} {
		for _, path := range []string{"/v2/", "/auth/token", "/admin/status"} {
			edgeGet(h, "203.0.113.10", path+"?code=SECRET&token=SECRET&X-Amz-Signature=SECRET&keep=1")
		}
	}
	queries := 0
	for _, span := range recorder.Ended() {
		for _, attr := range span.Attributes() {
			assert.NotContains(t, attr.Value.String(), "SECRET", "%s %s", span.Name(), attr.Key)
			if attr.Key == "url.query" {
				queries++
				assert.Contains(t, attr.Value.String(), "keep=1")
			}
		}
	}
	assert.GreaterOrEqual(t, queries, 9)
}
