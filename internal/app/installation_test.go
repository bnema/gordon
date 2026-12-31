package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	proxyadapter "github.com/bnema/gordon/internal/adapters/in/http/proxy"
	"github.com/bnema/gordon/internal/boundaries/in"
	inmocks "github.com/bnema/gordon/internal/boundaries/in/mocks"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	proxyusecase "github.com/bnema/gordon/internal/usecase/proxy"
	"github.com/bnema/gordon/internal/usecase/traffic"
)

func TestInstallationInterfacesFromConfig(t *testing.T) {
	var cfg Config
	cfg.Server.GordonDomain = "gordon.example.com"
	cfg.Server.RegistryDomain = "registry.example.com:5000"
	cfg.Server.LegacyRegistryDomains = []string{"old.example.com"}
	cfg.Server.CIDomain = "ci.example.com"
	cfg.EntryPoints = map[string]traffic.EntryPointConfig{
		"edge": {Address: ":443", Protocol: domain.EntryPointProtocolSmartTCP},
		"alt":  {Address: ":8443", Protocol: domain.EntryPointProtocolTLSMux},
		"db":   {Address: ":5432", Protocol: domain.EntryPointProtocolTCP},
	}
	cfg.Traffic.TLS.Routers = []traffic.RouterConfig{
		{Name: "raw", EntryPoint: "edge", SNI: "*.raw.example.com"},
		{Name: "other", EntryPoint: "alt", SNI: "alt.example.com"},
	}
	cfg.Traffic.TCP.Routers = []traffic.RouterConfig{{Name: "pg", EntryPoint: "db"}}
	owned := installationInterfaces(cfg, map[string]string{"ext.example.com": "upstream.example.net:80"})
	for _, host := range []string{"gordon.example.com", "registry.example.com", "old.example.com", "ci.example.com", "ext.example.com", "a.raw.example.com"} {
		require.ErrorIs(t, owned.CheckHost(host), domain.ErrAppReservationConflict, host)
	}
	require.NoError(t, owned.CheckHost("alt.example.com"), "a passthrough name on another entrypoint does not conflict")
	require.ErrorIs(t, owned.CheckPublish("db", ":5432", domain.NetworkProtocolTCP), domain.ErrAppReservationConflict)
}

// State saved before a config change, or by an older version, may collide with
// the installation or with another app. Only the colliding interface may lose
// its route: other apps, reload and startup must keep working.
func TestRebuildExcludesOnlyCollidingApps(t *testing.T) {
	ctx := context.Background()
	state := outmocks.NewMockAppState(t)
	svc, index := newPublisherServices(state)
	app := func(name, host string, port int, tcp ...domain.AppTCPInterface) domain.AppActive {
		return domain.AppActive{App: name, Services: map[string]domain.AppEffectiveService{"web": {
			Container: "c-" + name, BackendBinds: map[int]int{8080: port, 9000: port + 100},
			Spec: domain.AppService{HTTP: []domain.AppHTTPInterface{{Host: host, Port: 8080, TLS: "auto"}}, TCP: tcp},
		}}}
	}
	game := domain.AppTCPInterface{Entrypoint: "game", Port: 9000, Publish: ":25565"}
	actives := map[string]domain.AppActive{
		"ci":     app("ci", "ci.example.com", 1001),
		"first":  app("first", "first.example.com", 1002, game),
		"second": app("second", "second.example.com", 1003, game),
		"stale":  app("stale", "stale.example.com", 1004, domain.AppTCPInterface{Entrypoint: "gone", Port: 9000, Publish: ":1"}),
		"victim": app("victim", "victim.example.com", 1005),
	}
	state.EXPECT().ListApps(mock.Anything).Return([]string{"ci", "first", "second", "stale", "victim"}, nil)
	state.EXPECT().LoadIntent(mock.Anything, mock.Anything).Return(domain.AppStopIntent{}, nil)
	state.EXPECT().LoadActive(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, name string) (domain.AppActive, bool, error) {
		return actives[name], true, nil
	})
	var cfg Config
	cfg.Server.CIDomain = "ci.example.com"
	cfg.EntryPoints = map[string]traffic.EntryPointConfig{
		"edge": {Address: ":443", Protocol: domain.EntryPointProtocolSmartTCP},
		"game": {Address: ":25565", Protocol: domain.EntryPointProtocolTCP},
	}
	publisher := newAppTrafficPublisher(svc, cfg)
	require.NoError(t, publisher.RebuildTraffic(ctx))

	routed := func(host string) bool {
		_, _, ok := index.LookupRoute(host)
		return ok
	}
	require.False(t, routed("ci.example.com"))
	// Only the interface on the removed entrypoint is left out, not its app.
	for _, host := range []string{"first.example.com", "second.example.com", "stale.example.com", "victim.example.com"} {
		require.True(t, routed(host), host)
	}
	require.Len(t, index.L4Entries(), 1)
	require.Equal(t, "first", index.L4Entries()[0].App)
}

func TestSecondaryEntryPointServesNoHost(t *testing.T) {
	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().ProxyConfig().Return(in.ProxyServiceConfig{}).Maybe()
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).Return(true).Maybe()
	proxySvc.EXPECT().IsRegistryDomain(mock.Anything).Return(true).Maybe()
	proxySvc.EXPECT().TrackRegistryRequest().Return().Maybe()
	proxySvc.EXPECT().ReleaseRegistryRequest().Return().Maybe()
	handler := proxyadapter.NewHandler(proxySvc, nil, zerowrap.Default()).
		WithRegistryHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }))

	var cfg Config
	cfg.EntryPoints = map[string]traffic.EntryPointConfig{
		"edge":   {Address: ":443", Protocol: domain.EntryPointProtocolSmartTCP},
		"public": {Address: ":80", Protocol: domain.EntryPointProtocolSmartTCP},
		"extra":  {Address: ":81", Protocol: domain.EntryPointProtocolSmartTCP, HTTPRoutes: true},
	}
	for name, want := range map[string]int{"edge": http.StatusAccepted, "extra": http.StatusAccepted, "public": http.StatusNotFound} {
		rec := httptest.NewRecorder()
		entryPointHandler(cfg, name, handler).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://gordon.example.com/", nil))
		require.Equal(t, want, rec.Code, name)
	}
	delete(cfg.EntryPoints, "edge")
	delete(cfg.EntryPoints, "extra")
	rec := httptest.NewRecorder()
	entryPointHandler(cfg, "public", handler).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://gordon.example.com/", nil))
	require.Equal(t, http.StatusAccepted, rec.Code, "a single entrypoint serves every host whatever its name")
}

// An entrypoint that serves no host still answers what comes before the proxy.
func TestSecondaryEntryPointKeepsChallengeOnboardingAndRedirect(t *testing.T) {
	cfg := newOnboardingConfig()
	cfg.EntryPoints["public"] = traffic.EntryPointConfig{Address: ":80", Protocol: domain.EntryPointProtocolSmartTCP}
	serve := func(svc *services, path string) *httptest.ResponseRecorder {
		_, httpOut, _ := createHTTPHandlers(svc, cfg, zerowrap.Default(), nil)
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr, req.Host = directAddr, "app.example.com"
		rec := httptest.NewRecorder()
		entryPointHandler(cfg, "public", httpOut).ServeHTTP(rec, req)
		return rec
	}

	publicTLS := inmocks.NewMockPublicTLSService(t)
	publicTLS.EXPECT().GetHTTP01Challenge(mock.Anything, "token").Return("key-auth", true)
	rec := serve(&services{publicTLSSvc: publicTLS}, "/.well-known/acme-challenge/token")
	require.Equal(t, "key-auth", rec.Body.String())

	rec = serve(&services{caAdapter: newTestCA(t)}, "/.well-known/gordon/ca.crt")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "BEGIN CERTIFICATE")

	configSvc := inmocks.NewMockConfigService(t)
	configSvc.EXPECT().GetExternalRoutes().Return(map[string]string{"app.example.com": "upstream.example.net:80"})
	rec = serve(&services{proxySvc: proxyusecase.NewService(configSvc, proxyusecase.Config{})}, "/page")
	require.Equal(t, http.StatusPermanentRedirect, rec.Code)
}
