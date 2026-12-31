package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	gordonhttp "github.com/bnema/gordon/internal/adapters/in/http/httphelper"
	"github.com/bnema/gordon/internal/boundaries/in"
	inmocks "github.com/bnema/gordon/internal/boundaries/in/mocks"
	"github.com/bnema/gordon/internal/domain"
)

func testLogger() zerowrap.Logger {
	return zerowrap.Default()
}

func TestHandler_ConcurrentConnectionLimit_503WhenFull(t *testing.T) {
	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()

	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{
		MaxConcurrentConns: 1,
	})

	handler := NewHandler(proxySvc, nil, testLogger())

	// Simulate an in-flight connection.
	handler.activeConns.Add(1)
	defer handler.activeConns.Add(-1)

	req := httptest.NewRequest(http.MethodGet, "http://example.com/test", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// The registry domain is answered in-process, so its handlers see the real
// peer and TLS state instead of a loopback connection from Gordon itself.
func TestHandler_ServesRegistryDomainInProcess(t *testing.T) {
	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()
	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{})
	proxySvc.EXPECT().IsRegistryDomain("registry.example.com").Return(true)
	proxySvc.EXPECT().TrackRegistryRequest().Return()
	proxySvc.EXPECT().ReleaseRegistryRequest().Return()

	registry := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "203.0.113.10:4242", r.RemoteAddr)
		host, public := gordonhttp.PublicEdgeHost(r)
		assert.True(t, public)
		assert.Equal(t, "registry.example.com", host)
		w.WriteHeader(http.StatusTeapot)
	})
	handler := NewHandler(proxySvc, nil, testLogger()).WithRegistryHandler(registry)

	req := httptest.NewRequest(http.MethodGet, "http://registry.example.com/v2/", nil)
	req.RemoteAddr = "203.0.113.10:4242"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusTeapot, w.Code)
}

// TestHandler_DeniesRegistryDomainWhenAuthDisabled proves a public
// registry-domain request cannot reach the internal registry unless
// a registry handler was wired (auth on).
func TestHandler_DeniesRegistryDomainWhenAuthDisabled(t *testing.T) {
	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()
	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{})
	proxySvc.EXPECT().IsRegistryDomain("registry.example.com").Return(true)

	handler := NewHandler(proxySvc, nil, testLogger())

	req := httptest.NewRequest(http.MethodGet, "http://registry.example.com/v2/", nil)
	req.Host = "registry.example.com"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
	proxySvc.AssertNotCalled(t, "TrackRegistryRequest")
}

// TestHandler_CIHostServedInProcess proves the CI host is answered by the
// CI router before the registry branch: it is never forwarded to the
// registry listener nor resolved as an app.
func TestHandler_CIHostServedInProcess(t *testing.T) {
	for _, host := range []string{"ci.example.com", "CI.example.com:443", "ci.example.com."} {
		t.Run(host, func(t *testing.T) {
			proxySvc := inmocks.NewMockProxyService(t)
			proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()
			proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{})
			proxySvc.EXPECT().IsCIDomain("ci.example.com").Return(true)

			var gotHost string
			ci := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHost = r.Host
				w.WriteHeader(http.StatusTeapot)
			})
			handler := NewHandler(proxySvc, nil, testLogger()).WithRegistryHandler(http.NotFoundHandler()).WithCIHandler(ci)

			req := httptest.NewRequest(http.MethodGet, "http://ci.example.com/v2/", nil)
			req.Host = host
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			assert.Equal(t, http.StatusTeapot, w.Code)
			assert.Equal(t, host, gotHost, "the CI router receives the original request")
			proxySvc.AssertNotCalled(t, "IsRegistryDomain", mock.Anything)
			proxySvc.AssertNotCalled(t, "TrackRegistryRequest")
			proxySvc.AssertNotCalled(t, "GetTarget", mock.Anything, mock.Anything)
		})
	}
}

// TestHandler_NonCIHostsNeverReachCIRouter proves registry and app hosts
// keep their routes when a CI router is wired.
func TestHandler_NonCIHostsNeverReachCIRouter(t *testing.T) {
	ci := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("non-CI host reached the CI router")
	})

	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()
	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{})
	proxySvc.EXPECT().IsCIDomain("registry.example.com").Return(false)
	proxySvc.EXPECT().IsRegistryDomain("registry.example.com").Return(true)
	proxySvc.EXPECT().IsCIDomain("app.example.com").Return(false)
	proxySvc.EXPECT().IsRegistryDomain("app.example.com").Return(false)
	proxySvc.EXPECT().GetTarget(mock.Anything, "app.example.com").Return(nil, domain.ErrNoTargetAvailable)
	handler := NewHandler(proxySvc, nil, testLogger()).WithCIHandler(ci)

	for _, host := range []string{"registry.example.com", "app.example.com"} {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+"/v2/", nil)
		req.Host = host
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusNotFound, w.Code, host)
	}
}

func TestHandler_NormalizesRequestHostForLookup(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		wantHost string
	}{
		{name: "mixed case", host: "App.Example.com", wantHost: "app.example.com"},
		{name: "explicit port", host: "App.Example.com:8080", wantHost: "app.example.com"},
		{name: "trailing dot", host: "App.Example.com.", wantHost: "app.example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proxySvc := inmocks.NewMockProxyService(t)
			proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()
			proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{})
			proxySvc.EXPECT().IsRegistryDomain(tt.wantHost).Return(false)
			proxySvc.EXPECT().GetTarget(mock.Anything, tt.wantHost).Return(nil, domain.ErrNoTargetAvailable)

			handler := NewHandler(proxySvc, nil, testLogger())
			srv := httptest.NewServer(handler)
			defer srv.Close()
			req, err := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
			require.NoError(t, err)
			req.Host = tt.host
			resp, err := srv.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		})
	}
}

func TestHandler_RejectsInvalidRequestHost(t *testing.T) {
	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()
	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{})

	handler := NewHandler(proxySvc, nil, testLogger())
	srv := httptest.NewServer(handler)
	defer srv.Close()
	for _, host := range []string{"app.example.com:bad", "app.example.com:0", "app.example.com:99999"} {
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
		require.NoError(t, err)
		req.Host = host
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	}
}

func TestHandler_Returns404WhenNoTarget(t *testing.T) {
	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()

	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{})
	proxySvc.EXPECT().IsRegistryDomain("unknown.example.com").Return(false)
	proxySvc.EXPECT().GetTarget(mock.Anything, "unknown.example.com").Return(nil, domain.ErrNoTargetAvailable)

	handler := NewHandler(proxySvc, nil, testLogger())

	req := httptest.NewRequest(http.MethodGet, "http://unknown.example.com/", nil)
	req.Host = "unknown.example.com"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestHandler_ProxiesToTarget(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()

	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{})
	proxySvc.EXPECT().IsRegistryDomain("app.example.com").Return(false)

	backendPort := backend.Listener.Addr().(*net.TCPAddr).Port

	target := &domain.ProxyTarget{
		Host:        "127.0.0.1",
		Port:        backendPort,
		ContainerID: "c-1",
		Scheme:      "http",
	}
	proxySvc.EXPECT().GetTarget(mock.Anything, "app.example.com").Return(target, nil)
	proxySvc.EXPECT().TrackInFlight("c-1").Return(func() {})

	handler := NewHandler(proxySvc, nil, testLogger())

	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	req.Host = "app.example.com"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "ok", w.Body.String())
}

func TestHandler_ReadsMaxBodySizeConfig(t *testing.T) {
	// Backend that reads the full request body, triggering MaxBytesReader.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()
	backendPort := backend.Listener.Addr().(*net.TCPAddr).Port

	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{
		MaxBodySize: 1024,
	})
	proxySvc.EXPECT().IsRegistryDomain("app.example.com").Return(false)
	proxySvc.EXPECT().GetTarget(mock.Anything, "app.example.com").Return(&domain.ProxyTarget{
		Host:        "127.0.0.1",
		Port:        backendPort,
		ContainerID: "c-1",
		Scheme:      "http",
	}, nil)
	proxySvc.EXPECT().TrackInFlight("c-1").Return(func() {})

	handler := NewHandler(proxySvc, nil, testLogger())

	// Send a body larger than the 1024-byte limit.
	largeBody := bytes.NewReader(make([]byte, 2048))
	req := httptest.NewRequest(http.MethodPost, "http://app.example.com/test", largeBody)
	req.Host = "app.example.com"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
}

func TestHandler_UpdatedConfigReflected(t *testing.T) {
	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()

	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{
		MaxConcurrentConns: 0,
	}).Once()
	proxySvc.EXPECT().IsRegistryDomain("app.example.com").Return(false).Once()
	proxySvc.EXPECT().GetTarget(mock.Anything, "app.example.com").Return(nil, domain.ErrNoTargetAvailable).Once()

	handler := NewHandler(proxySvc, nil, testLogger())

	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	req.Host = "app.example.com"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{
		MaxConcurrentConns: 1,
	}).Once()

	handler.activeConns.Add(1)
	defer handler.activeConns.Add(-1)

	req2 := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	req2.Host = "app.example.com"
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	assert.Equal(t, http.StatusServiceUnavailable, rec2.Code)
}

func TestHandler_NoConcurrencyLimitWhenZero(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()
	backendPort := backend.Listener.Addr().(*net.TCPAddr).Port

	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{
		MaxConcurrentConns: 0,
	})
	proxySvc.EXPECT().IsRegistryDomain("app.example.com").Return(false)
	proxySvc.EXPECT().GetTarget(mock.Anything, "app.example.com").Return(&domain.ProxyTarget{
		Host:        "127.0.0.1",
		Port:        backendPort,
		ContainerID: "c-1",
		Scheme:      "http",
	}, nil)
	proxySvc.EXPECT().TrackInFlight("c-1").Return(func() {})

	handler := NewHandler(proxySvc, nil, testLogger())

	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/", nil)
	req.Host = "app.example.com"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandler_TargetErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		retry  string
	}{
		{"unavailable", domain.ErrTargetUnavailable, 503, "5"},
		{"unknown", domain.ErrNoTargetAvailable, 404, ""},
		{"canceled", context.Canceled, 499, ""},
		{"deadline", context.DeadlineExceeded, 499, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := inmocks.NewMockProxyService(t)
			svc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()
			svc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{})
			svc.EXPECT().IsRegistryDomain("example.com").Return(false)
			svc.EXPECT().GetTarget(mock.Anything, "example.com").Return(nil, fmt.Errorf("wrapped: %w", tc.err))
			h := NewHandler(svc, nil, testLogger())
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://example.com/", nil))
			require.Equal(t, tc.status, w.Code)
			require.Equal(t, tc.retry, w.Header().Get("Retry-After"))
		})
	}
}
